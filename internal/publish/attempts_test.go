package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/database"
	"github.com/RMYPG/edity-server/internal/fields"
	"github.com/RMYPG/edity-server/internal/github"
	"github.com/RMYPG/edity-server/internal/postgrestest"
	"github.com/RMYPG/edity-server/internal/site"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// recorded is a Site with a real database behind it, and two People of
// different Organizations who publish on it.
type recorded struct {
	t         *testing.T
	repo      *fakeRepo
	access    *access.Access
	sql       *pgx.Conn
	ana, luis Author
	logs      *bytes.Buffer
}

func newRecorded(t *testing.T) *recorded {
	t.Helper()
	db := postgrestest.Migrated(t)
	pool, err := pgxpool.New(t.Context(), db.URL(database.Runtime))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	r := &recorded{t: t, repo: newRepo(t, sandboxFiles(t)), access: access.New(pool), sql: db.Connect(t, postgrestest.Superuser), logs: &bytes.Buffer{}}
	r.ana = r.person("ana", "edity-sandbox")
	r.luis = r.person("luis", "bakery")
	r.luis.Site = r.ana.Site
	return r
}

func (r *recorded) person(name, slug string) Author {
	r.t.Helper()
	made, err := r.access.SetUp(r.t.Context(), access.Setup{
		Developer:     access.Account{Issuer: "https://issuer.example", Subject: "dev", Name: "Dev"},
		Administrator: access.Account{Issuer: "https://issuer.example", Subject: name, Name: name},
		Organization:  "Of " + name, Site: slug, Reason: "a test",
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return Author{Site: made.SiteID, Actor: access.Actor{ID: made.AdministratorID}, Organization: made.OrganizationID, Member: made.MemberID}
}

// server is a new server over the same database and repository. It remembers
// nothing of the one before it.
func (r *recorded) server(repo Repository) *Publisher {
	p := recordedIn(repo, r.access)
	p.logger = slog.New(slog.NewJSONHandler(r.logs, nil))
	return p
}

// settle is what a server does in its first two rounds, a while after what
// happened so far.
func (r *recorded) settle() {
	r.t.Helper()
	r.later("3 minutes")
	s := newSettler(r.server(r.repo))
	for range 2 {
		s.settle(r.t.Context(), []site.Site{sandbox})
	}
}

func newSettler(p *Publisher) *settler { return &settler{Publisher: p, absent: map[uuid.UUID]bool{}} }

func (r *recorded) later(interval string) {
	r.t.Helper()
	if _, err := r.sql.Exec(r.t.Context(), "UPDATE publication SET started_at = started_at - $1::text::interval", interval); err != nil {
		r.t.Fatal(err)
	}
}

func as(a Author) Authorize {
	return func(context.Context, []fields.Kind) (Author, error) { return a, nil }
}

// attempts lists every attempt's end and commit, in the order they started.
func (r *recorded) attempts() (all []access.Attempt) {
	r.t.Helper()
	rows, _ := r.sql.Query(r.t.Context(), "SELECT id FROM publication ORDER BY start_event")
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		r.t.Fatal(err)
	}
	for _, id := range ids {
		a, err := r.access.FindAttempt(r.t.Context(), id)
		if err != nil {
			r.t.Fatal(err)
		}
		all = append(all, a)
	}
	return all
}

func (r *recorded) wantStates(when string, want ...access.AttemptState) []access.Attempt {
	r.t.Helper()
	all := r.attempts()
	var got []access.AttemptState
	for _, a := range all {
		got = append(got, a.State)
	}
	if !slices.Equal(got, want) {
		r.t.Fatalf("%s the attempts are %v, want %v", when, got, want)
	}
	return all
}

// wantPublisher checks who made the commit sha, and for whom.
func (r *recorded) wantPublisher(sha string, want Author) {
	r.t.Helper()
	got, err := r.access.AttemptOf(r.t.Context(), sha)
	if err != nil || got.Person != want.Actor.ID || got.Organization != want.Organization || got.State != access.Landed {
		r.t.Errorf("%s was made by %+v, %v, want %+v", sha, got, err, want)
	}
}

// open are the reasons logged for attempts that stay open, each once however
// many rounds found it.
func (r *recorded) open() (reasons []string) {
	r.t.Helper()
	for line := range strings.Lines(r.logs.String()) {
		var entry struct {
			Level, Msg, Site, Publication, Started, Reason string
			Minutes                                        *int `json:"open_minutes"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			r.t.Fatal(err)
		}
		if entry.Msg != "publish attempt open" {
			continue
		}
		if entry.Level != "WARN" || entry.Site != "edity-sandbox" || entry.Publication == "" || entry.Started == "" || entry.Minutes == nil || *entry.Minutes < 1 {
			r.t.Errorf("the line lacks something the alert reads: %s", line)
		}
		reasons = append(reasons, entry.Reason)
	}
	r.logs.Reset()
	return slices.Compact(reasons)
}

func price(t *testing.T) Draft {
	return Draft{Page: "home", Changes: []Change{change(t, "visit.price", `35`, `40`)}}
}

// lost is a server that stops as soon as GitHub's answer is lost.
func (r *recorded) lost(repo Repository) *Publisher {
	p := r.server(repo)
	p.wait = func(context.Context, int) error { return errors.New("the server stopped") }
	return p
}

func TestACommitIsLinkedToWhoPublishedItAndForWhom(t *testing.T) {
	r := newRecorded(t)
	r.repo.beforeCommit = func(*fakeRepo) {
		// GitHub is asked only once both rows are there.
		var events int
		if err := r.sql.QueryRow(t.Context(), `SELECT count(*) FROM access_event e JOIN publication p ON e.seq = p.start_event AND e.object_id = p.id
			WHERE action = 'publish_started' AND NOT developer AND (e.actor_id, e.acting_org, e.member_id, e.site_id) = ($1, $2, $3, $4)
			AND (p.actor_id, p.acting_org, p.member_id, p.site_id) = ($1, $2, $3, $4) AND after_state->>'version' = p.version`,
			r.luis.Actor.ID, r.luis.Organization, r.luis.Member, r.luis.Site).Scan(&events); err != nil || events != 1 {
			t.Errorf("before the commit there are %d records, %v, want 1", events, err)
		}
	}
	published, err := r.server(r.repo).Publish(t.Context(), sandbox, price(t), as(r.luis))
	if err != nil {
		t.Fatal(err)
	}
	a := r.wantStates("after it", access.Landed)[0]
	r.wantPublisher(published.SHA, r.luis)
	if a.Version != "1.0.1" || a.Site != "edity-sandbox" || a.Commit == nil || *a.Commit != published.SHA {
		t.Errorf("the record is %+v", a)
	}
	if got := r.repo.commits[published.SHA].message; got != "content: publish home\n\nChanged:\n- visit.price\n\nEdity-Publication: "+a.ID.String() {
		t.Errorf("the commit says more, or less, than its identifier:\n%s", got)
	}
}

func TestALostAnswerIsFoundUnderOtherCommitsAfterARestart(t *testing.T) {
	r := newRecorded(t)
	r.repo.answers = []answer{{landed: true, err: github.ErrUncertain}}
	if _, err := r.lost(r.repo).Publish(t.Context(), sandbox, price(t), as(r.luis)); err == nil {
		t.Fatal("the Publish ended well, though its server stopped")
	}
	landed := r.repo.head
	for i := range 300 {
		r.repo.push(map[string]string{"README.md": fmt.Sprint(i)})
	}
	r.wantStates("before", access.Open)
	r.settle()
	r.wantPublisher(landed, r.luis)
	if got := r.open(); len(got) != 0 {
		t.Errorf("it is reported open: %q", got)
	}
}

// together holds each commit back until both People have asked for theirs.
type together struct {
	*fakeRepo
	both *sync.WaitGroup
}

func (r together) CreateCommit(ctx context.Context, c github.NewCommit) (string, error) {
	r.both.Done()
	r.both.Wait()
	return r.fakeRepo.CreateCommit(ctx, c)
}

func TestTwoPeopleWhoPublishTheSameAtOnceAreNeverConfused(t *testing.T) {
	// Either can be first, so it goes both ways within a few rounds.
	for range 4 {
		r := newRecorded(t)
		// Only the first commit lands, and nobody is told anything.
		r.repo.answers = []answer{{landed: true, err: github.ErrUncertain}, {err: github.ErrUncertain}}
		repo := together{r.repo, &sync.WaitGroup{}}
		repo.both.Add(2)
		var done sync.WaitGroup
		for _, who := range []Author{r.ana, r.luis} {
			done.Go(func() { _, _ = r.lost(repo).Publish(t.Context(), sandbox, price(t), as(who)) })
		}
		done.Wait()
		landed := r.repo.head
		r.repo.push(map[string]string{"README.md": "later"})
		r.wantStates("before", access.Open, access.Open)
		r.settle()

		// The trailer of the commit tells whose it is.
		m, _ := ParseMessage(r.repo.commits[landed].message)
		for _, a := range r.attempts() {
			who := r.ana
			if a.Person == r.luis.Actor.ID {
				who = r.luis
			}
			if a.ID == *m.Attempt {
				r.wantPublisher(landed, who)
			} else if a.State != access.Failed || a.Commit != nil {
				t.Errorf("the other's attempt is %+v, want one that failed", a)
			}
		}
	}
}

// Both servers go on this time: the second finds everything published, and must
// not take the commit for its own.
func TestAnAnswerWithAnotherPersonsCommitLinksNothing(t *testing.T) {
	r := newRecorded(t)
	first, err := r.server(r.repo).Publish(t.Context(), sandbox, price(t), as(r.ana))
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.server(r.repo).Publish(t.Context(), sandbox, price(t), as(r.luis))
	if err != nil || second.SHA != first.SHA {
		t.Fatalf("Publish = %+v, %v, want the first one's commit", second, err)
	}
	r.wantStates("after both", access.Landed)
	r.wantPublisher(first.SHA, r.ana)
}

func TestEachTryIsAnAttemptOfItsOwn(t *testing.T) {
	r := newRecorded(t)
	r.repo.answers = []answer{{err: github.ErrStale}, {err: github.ErrUncertain}}
	published, err := r.server(r.repo).Publish(t.Context(), sandbox, price(t), as(r.ana))
	if err != nil {
		t.Fatal(err)
	}
	all := r.wantStates("after it", access.Failed, access.Open, access.Landed)
	if all[0].ID == all[1].ID || all[1].ID == all[2].ID {
		t.Error("two tries share an identifier")
	}
	r.settle()
	r.wantStates("once main moved on", access.Failed, access.Failed, access.Landed)
	r.wantPublisher(published.SHA, r.ana)
}

func TestARefusalEndsTheAttempt(t *testing.T) {
	r := newRecorded(t)
	refused := &github.Error{Call: "createCommitOnBranch", Status: 200, Message: "Resource not accessible by integration"}
	r.repo.answers = []answer{{err: refused}}
	if _, err := r.server(r.repo).Publish(t.Context(), sandbox, price(t), as(r.ana)); !errors.Is(err, refused) {
		t.Fatalf("Publish: %v, want the refusal", err)
	}
	r.wantStates("after it", access.Failed)
}

func TestNoAttemptFailsBecauseOfItsAge(t *testing.T) {
	r := newRecorded(t)
	r.repo.answers = []answer{{err: github.ErrUncertain}}
	_, _ = r.lost(r.repo).Publish(t.Context(), sandbox, price(t), as(r.ana))

	newSettler(r.server(r.repo)).settle(t.Context(), []site.Site{sandbox})
	if got := r.open(); len(got) != 0 {
		t.Errorf("one just started is reported open: %q", got)
	}
	r.later("10 years")
	r.settle()
	r.wantStates("ten years later", access.Open)
	if got := r.open(); !slices.Equal(got, []string{string(errUnmoved)}) {
		t.Errorf("reported open: %q", got)
	}

	// Main moves on without it, so GitHub can't make the commit any more.
	r.repo.push(map[string]string{"README.md": "later"})
	r.settle()
	r.wantStates("once main moved", access.Failed)
	// Not at the first look: the next one had to find the same.
	if got := r.open(); !slices.Equal(got, []string{string(errAbsent)}) {
		t.Errorf("reported open: %q", got)
	}
}

func TestAnAttemptOfARewrittenMainStaysOpen(t *testing.T) {
	for name, back := range map[string]int{"from its parent on": 1, "from before its parent": 2, "so long ago that GitHub forgot its parent": 2} {
		t.Run(name, func(t *testing.T) {
			r := newRecorded(t)
			if strings.Contains(name, "forgot") {
				r.repo.searching = func(context.Context, string) error { return github.ErrNotFound }
			}
			r.repo.push(map[string]string{"README.md": "first"})
			r.repo.answers = []answer{{landed: true, err: github.ErrUncertain}}
			_, _ = r.lost(r.repo).Publish(t.Context(), sandbox, price(t), as(r.ana))
			for range back {
				r.repo.head = r.repo.commits[r.repo.head].parent
			}
			r.repo.push(map[string]string{"README.md": "rewritten"})
			if back == 1 {
				// Only the force push tells: the parent is still on main.
				r.repo.rewritten = time.Now()
			}

			r.settle()
			r.wantStates("afterwards", access.Open)
			if got := r.open(); !slices.Equal(got, []string{string(errRewritten)}) {
				t.Errorf("reported open: %q", got)
			}
		})
	}
}

func TestACommitLinkedBeforeMainWasRewrittenKeepsItsPublisher(t *testing.T) {
	r := newRecorded(t)
	published, err := r.server(r.repo).Publish(t.Context(), sandbox, price(t), as(r.ana))
	if err != nil {
		t.Fatal(err)
	}
	r.repo.head = r.repo.commits[published.SHA].parent
	r.repo.push(map[string]string{"README.md": "rewritten"})
	r.repo.rewritten = time.Now()
	r.settle()
	r.wantPublisher(published.SHA, r.ana)
}

func TestAnIdentifierWrittenByHandLinksNothing(t *testing.T) {
	r := newRecorded(t)
	r.repo.answers = []answer{{err: github.ErrUncertain}}
	_, _ = r.lost(r.repo).Publish(t.Context(), sandbox, price(t), as(r.ana))
	id := r.attempts()[0].ID
	forged := []string{
		r.repo.add(r.repo.head, "Mario Rojas Padrón", message("home", []string{"visit.price"}, id), nil),
		// With the App's name as its author, which anyone can write.
		r.repo.add(r.repo.head, bot, message("home", []string{"visit.price"}, id), nil),
		// GitHub's, but for another account, and the App's, but on another
		// parent than the attempt's.
		r.repo.add(r.repo.head, "someone", message("home", []string{"visit.price"}, id), nil),
		r.repo.add(r.repo.head, bot, message("home", []string{"visit.price"}, id), nil),
	}
	for _, sha := range forged[2:] {
		c := r.repo.commits[sha]
		c.verified = true
		r.repo.commits[sha] = c
	}

	r.settle()

	r.wantStates("afterwards", access.Open)
	if got := r.open(); !slices.Equal(got, []string{string(errUnverified)}) {
		t.Errorf("reported open: %q", got)
	}
	for _, sha := range forged {
		if got, err := r.access.AttemptOf(t.Context(), sha); !errors.Is(err, access.ErrNoAttempt) {
			t.Errorf("%s was made by %+v, %v, want nobody known", sha, got, err)
		}
	}
}

// A commit that landed is not published again, nor told as a Conflict, when the
// search for it fails.
func TestAPublishWaitsForTheSearchForItsCommit(t *testing.T) {
	draft := Draft{Page: "home", Changes: []Change{
		change(t, "visit.price", `35`, `40`),
		change(t, "hero.cta", `"Pide tu cita"`, `"Ven a vernos"`),
	}}
	for name, c := range map[string]struct {
		// refusals is how many searches GitHub refuses.
		refusals int
		want     error
	}{"once": {1, nil}, "every time": {tries, ErrBusy}} {
		repo, m := newRepo(t, sandboxFiles(t)), &memory{}
		repo.answers = []answer{{landed: true, err: github.ErrUncertain}}
		searches := 0
		repo.searching = func(context.Context, string) error {
			if searches++; searches <= c.refusals {
				return &github.Error{Call: "GET /x", Status: 502}
			}
			return nil
		}
		p := recordedIn(repo, m)
		landed := ""
		p.wait = func(context.Context, int) error {
			if landed == "" {
				landed = repo.head
				// Someone puts the value back meanwhile.
				repo.push(map[string]string{"src/content/home.json": repo.commits[repo.commits[landed].parent].files["src/content/home.json"]})
			}
			return nil
		}
		published, err := p.Publish(t.Context(), sandbox, draft, anyone)
		if !errors.Is(err, c.want) || repo.made != 1 || err == nil && published.SHA != landed {
			t.Errorf("refused %s: Publish = %+v, %v, made %d, want %v and one commit", name, published, err, repo.made, c.want)
		}
	}
}

// Once GitHub may have made a commit, nobody is told that nothing was published,
// whatever fails next.
func TestALostAnswerIsNotToldAsNothingPublished(t *testing.T) {
	down := &github.Error{Call: "GET /x", Status: 404}
	for name, c := range map[string]struct {
		landed bool
		then   func(*fakeRepo, *memory, *Publisher)
		// found tells that the Publish finds its commit in the end.
		found bool
	}{
		"main can't be read once":   {true, func(r *fakeRepo, _ *memory, _ *Publisher) { r.unread = 1; r.failure = down }, true},
		"main can't be read":        {true, func(r *fakeRepo, _ *memory, _ *Publisher) { r.unread = 100; r.failure = down }, false},
		"the content can't be read": {false, func(r *fakeRepo, _ *memory, _ *Publisher) { r.noFiles = down }, false},
		"no record":                 {false, func(_ *fakeRepo, m *memory, _ *Publisher) { m.refuse = errors.New("no connection") }, false},
		"a refusal":                 {false, func(r *fakeRepo, _ *memory, _ *Publisher) { r.answers = []answer{{err: down}} }, false},
		"no time left":              {true, nil, false},
	} {
		repo, m := newRepo(t, sandboxFiles(t)), &memory{}
		repo.answers = []answer{{landed: c.landed, err: github.ErrUncertain}}
		p := recordedIn(repo, m)
		waits := 0
		p.wait = func(context.Context, int) error {
			if c.then == nil {
				return context.DeadlineExceeded
			}
			if waits++; waits == 1 {
				c.then(repo, m, p)
			}
			return nil
		}
		published, err := p.Publish(t.Context(), sandbox, price(t), anyone)
		if c.found {
			if err != nil || published.SHA != repo.head || repo.made != 1 {
				t.Errorf("%s: Publish = %+v, %v, made %d, want its one commit", name, published, err, repo.made)
			}
		} else if !errors.Is(err, ErrUntold) || errors.Is(err, ErrNotRecorded) || errors.Is(err, down) {
			t.Errorf("%s: Publish: %v, want ErrUntold alone", name, err)
		}
	}
}

// noLink is a database that fails between the commit and its link.
type noLink struct{ *access.Access }

func (noLink) AttemptLanded(context.Context, uuid.UUID, string) error {
	return errors.New("no connection")
}

func TestAPublishWhoseLinkTheDatabaseMissedIsLinkedLater(t *testing.T) {
	r := newRecorded(t)
	published, err := recordedIn(r.repo, noLink{r.access}).Publish(t.Context(), sandbox, price(t), as(r.ana))
	if err != nil || published.SHA != r.repo.head {
		t.Fatalf("Publish = %+v, %v, want it made all the same", published, err)
	}
	r.wantStates("before", access.Open)
	r.settle()
	r.wantPublisher(published.SHA, r.ana)
}

func TestNothingIsCommittedWithoutARecord(t *testing.T) {
	for name, c := range map[string]struct {
		refuse error
		want   []access.AttemptState
	}{
		"refused": {errors.New("no connection"), nil},
		// Its record is there, of a commit GitHub was never asked for.
		"unconfirmed": {access.ErrUnknownOutcome, []access.AttemptState{access.Failed}},
	} {
		repo, m := newRepo(t, sandboxFiles(t)), &memory{refuse: c.refuse}
		_, err := recordedIn(repo, m).Publish(t.Context(), sandbox, price(t), anyone)
		if !errors.Is(err, ErrNotRecorded) || repo.made != 0 {
			t.Errorf("%s: Publish = %v, made %d, want ErrNotRecorded and nothing", name, err, repo.made)
		}
		if got := m.states(); !slices.Equal(got, c.want) {
			t.Errorf("%s: the attempts are %v, want %v", name, got, c.want)
		}
	}
}

func TestAPublishWithNothingToCommitRecordsNoAttempt(t *testing.T) {
	repo, m := newRepo(t, sandboxFiles(t)), &memory{}
	p := recordedIn(repo, m)
	if _, err := p.Publish(t.Context(), sandbox, price(t), anyone); err != nil {
		t.Fatal(err)
	}
	// Published already, then a Conflict, then a broken Limit.
	for name, d := range map[string]Draft{
		"published already": price(t),
		"a Conflict":        {Page: "home", Changes: []Change{change(t, "visit.price", `35`, `50`)}},
		"a broken Limit":    {Page: "home", Changes: []Change{change(t, "hero.cta", `"Reserva tu cita"`, `"`+strings.Repeat("a", 200)+`"`)}},
	} {
		_, _ = p.Publish(t.Context(), sandbox, d, anyone)
		if got := m.states(); !slices.Equal(got, []access.AttemptState{access.Landed}) {
			t.Errorf("%s: the attempts are %v, want the first alone", name, got)
		}
	}
}

func TestSettlesGoesOnWhileGitHubIsSlowOrRefuses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		repo, m := newRepo(t, sandboxFiles(t)), &memory{}
		p := recordedIn(repo, m)
		var logs bytes.Buffer
		p.logger = slog.New(slog.NewJSONHandler(&logs, nil))
		p.wait = func(context.Context, int) error { return errors.New("the server stopped") }
		repo.answers = []answer{{landed: true, err: github.ErrUncertain}}
		_, _ = p.Publish(t.Context(), sandbox, price(t), anyone)
		landed := repo.head

		// It never answers the first search, and refuses the second.
		var searches atomic.Int32
		repo.searching = func(ctx context.Context, _ string) error {
			switch searches.Add(1) {
			case 1:
				<-ctx.Done()
				return ctx.Err()
			case 2:
				return &github.Error{Call: "GET /x", Status: 403, RetryAfter: time.Minute}
			}
			return nil
		}
		ctx, stop := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() { defer close(stopped); p.Settles(ctx, []site.Site{sandbox}, SettlePeriod) }()

		// The first round finds an attempt that is under way.
		time.Sleep(SettlePeriod - time.Second)
		if n := searches.Load(); n != 0 {
			t.Errorf("searched %d times for an attempt under way", n)
		}
		for round, want := range []access.AttemptState{access.Open, access.Open, access.Landed} {
			time.Sleep(SettlePeriod)
			synctest.Wait()
			if got := m.states(); got[0] != want || int(searches.Load()) != round+1 {
				t.Errorf("after search %d of %d it is %v, want %v", searches.Load(), round+1, got, want)
			}
		}
		if m.list[0].sha != landed {
			t.Errorf("linked to %s, want %s", m.list[0].sha, landed)
		}
		stop()
		<-stopped
		if n := strings.Count(logs.String(), `"msg":"publish attempt open"`); n != 2 {
			t.Errorf("reported open %d times, want once a round while it was:\n%s", n, logs.String())
		}
	})
}

func TestOneAttemptHoldsUpNoOther(t *testing.T) {
	other := site.Site{ID: "bakery", Repository: site.Repository{Owner: "RMYPG", Name: "bakery"}}
	// What the search for the sandbox's oldest attempt does every time.
	for name, first := range map[string]func(context.Context) error{
		"refused": func(context.Context) error { return errors.New("no answer") },
		"slow":    func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
	} {
		synctest.Test(t, func(t *testing.T) {
			broken, fine := newRepo(t, sandboxFiles(t)), newRepo(t, sandboxFiles(t))
			oldest := broken.head
			broken.push(map[string]string{"README.md": "first"})
			m := &siteMemory{}
			for i, slug := range []string{"edity-sandbox", "edity-sandbox", "bakery", "gone"} {
				parent := map[string]string{"edity-sandbox": broken.head, "bakery": fine.head}[slug]
				if i == 0 {
					parent = oldest
				}
				m.open = append(m.open, access.OpenAttempt{ID: uuid.New(), Slugs: []string{slug, slug + "-before"}, Parent: parent, Started: time.Now().Add(time.Duration(i-10) * time.Hour)})
			}
			broken.searching = func(ctx context.Context, base string) error {
				if base == oldest {
					return first(ctx)
				}
				return ctx.Err()
			}
			for _, r := range []*fakeRepo{broken, fine} {
				r.push(map[string]string{"README.md": "later"})
			}
			s := newSettler(New(func(r site.Repository) Repository {
				if r.Name == "bakery" {
					return fine
				}
				return broken
			}, botLogin, m, slog.New(slog.DiscardHandler)))
			start := time.Now()

			// The other goes first every second round, and ends at its second.
			for range 4 {
				s.settle(t.Context(), []site.Site{sandbox, other})
			}

			if want := []uuid.UUID{m.open[2].ID, m.open[1].ID}; !slices.Equal(m.ended, want) || time.Since(start) > 4*lookTimeout {
				t.Errorf("%s: ended %v in %v, want %v", name, m.ended, time.Since(start), want)
			}
		})
	}
}

type siteMemory struct {
	memory
	open  []access.OpenAttempt
	ended []uuid.UUID
}

func (m *siteMemory) OpenAttempts(context.Context, time.Duration) (open []access.OpenAttempt, err error) {
	for _, o := range m.open {
		if !slices.Contains(m.ended, o.ID) {
			open = append(open, o)
		}
	}
	return open, nil
}

func (m *siteMemory) AttemptFailed(_ context.Context, id uuid.UUID) error {
	m.ended = append(m.ended, id)
	return nil
}
