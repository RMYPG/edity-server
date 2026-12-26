package publish

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/content"
	"github.com/RMYPG/edity-server/internal/fields"
	"github.com/RMYPG/edity-server/internal/github"
	"github.com/RMYPG/edity-server/internal/release"
	"github.com/RMYPG/edity-server/internal/site"
)

// fakeRepo is a Site repository in memory, whose main a test can move
// between a Publish's reads and its commit.
type fakeRepo struct {
	mu      sync.Mutex
	commits map[string]fakeCommit
	head    string
	// beforeCommit runs as CreateCommit starts, before it checks the
	// parent.
	beforeCommit func(r *fakeRepo)
	// answers, while there are any, replace what CreateCommit returns, one
	// per call: landed makes the commit first, and err is returned.
	answers []answer
	made    int
	// rewritten is when main was last force pushed.
	rewritten time.Time
	// searching runs before Since answers, and its error is the answer.
	searching func(ctx context.Context, base string) error
	// unread is how many times more main can't be read, for failure, and
	// noFiles is why its files can't.
	unread           int
	failure, noFiles error
}

type answer struct {
	landed bool
	err    error
}

type fakeCommit struct {
	parent  string
	message string
	// author is the App's bot for the commits CreateCommit makes, and the
	// Developer for the others.
	author string
	// verified tells that GitHub made and signed it for its author.
	verified bool
	files    map[string]string
}

// bot is the App's bot login, which authors its commits.
const bot = "edity-publisher[bot]"

func botLogin(context.Context) (string, error) { return bot, nil }

func newRepo(t *testing.T, files map[string]string) *fakeRepo {
	t.Helper()
	r := &fakeRepo{commits: map[string]fakeCommit{}}
	r.head = r.add("", "Mario Rojas Padrón", "Initial commit", files)
	return r
}

// add makes a commit of author's on main with files changed.
func (r *fakeRepo) add(parent, author, message string, changed map[string]string) string {
	files := map[string]string{}
	if parent != "" {
		maps.Copy(files, r.commits[parent].files)
	}
	maps.Copy(files, changed)
	sha := fmt.Sprintf("%040x", len(r.commits)+1)
	r.commits[sha] = fakeCommit{parent: parent, message: message, author: author, files: files}
	r.head = sha
	return sha
}

// push is a Developer's commit on main.
func (r *fakeRepo) push(changed map[string]string) {
	r.add(r.head, "Mario Rojas Padrón", "A Developer's commit", changed)
}

func (r *fakeRepo) Head(_ context.Context, branch string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if branch != "main" {
		return "", github.ErrNotFound
	}
	if r.unread > 0 {
		r.unread--
		return "", r.failure
	}
	return r.head, nil
}

func (r *fakeRepo) File(_ context.Context, path, ref string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.noFiles != nil {
		return nil, r.noFiles
	}
	f, ok := r.commits[ref].files[path]
	if !ok {
		return nil, github.ErrNotFound
	}
	return []byte(f), nil
}

func (r *fakeRepo) CreateCommit(_ context.Context, c github.NewCommit) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.beforeCommit != nil {
		r.beforeCommit(r)
	}
	commit := func() string {
		files := map[string]string{}
		for _, f := range c.Files {
			files[f.Path] = string(f.Contents)
		}
		r.made++
		sha := r.add(c.Parent, bot, c.Message, files)
		made := r.commits[sha]
		made.verified = true
		r.commits[sha] = made
		return sha
	}
	if len(r.answers) > 0 {
		a := r.answers[0]
		r.answers = r.answers[1:]
		if a.landed {
			commit()
		}
		if a.err != nil {
			return "", a.err
		}
	}
	if c.Branch != "main" || c.Parent != r.head {
		return "", github.ErrStale
	}
	return commit(), nil
}

func (r *fakeRepo) Since(ctx context.Context, base, head string) ([]github.GitCommit, error) {
	if r.searching != nil {
		if err := r.searching(ctx, base); err != nil {
			return nil, err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var commits []github.GitCommit
	for sha := head; sha != base; sha = r.commits[sha].parent {
		c, ok := r.commits[sha]
		if !ok {
			return nil, github.ErrNotAfter
		}
		listed := github.GitCommit{SHA: sha, Message: c.message, Author: c.author, Parents: []string{c.parent}}
		if c.verified {
			listed.MadeFor = c.author
		}
		commits = append(commits, listed)
	}
	slices.Reverse(commits)
	return commits, nil
}

func (r *fakeRepo) LastRewrite(context.Context, string) (time.Time, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rewritten, nil
}

func (r *fakeRepo) Commits(_ context.Context, ref, path string) ([]github.GitCommit, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.commits[ref]; !ok {
		return nil, github.ErrNotFound
	}
	var changed []github.GitCommit
	for sha := ref; sha != ""; sha = r.commits[sha].parent {
		c := r.commits[sha]
		if c.files[path] != r.commits[c.parent].files[path] {
			changed = append(changed, github.GitCommit{SHA: sha, Message: c.message, Author: c.author, Parents: []string{c.parent}})
		}
	}
	return changed, nil
}

// file is a file of main HEAD.
func (r *fakeRepo) file(path string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.commits[r.head].files[path]
}

var sandbox = site.Site{ID: "edity-sandbox", Repository: site.Repository{Owner: "RMYPG", Name: "edity-sandbox"}}

// sandboxFiles are edity-sandbox's home page and package.json as Migration
// left them.
func sandboxFiles(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	for path, name := range map[string]string{
		"src/content/home.json":        "testdata/home.json",
		"src/content/home.schema.json": "testdata/home.schema.json",
		"package.json":                 "testdata/package.json",
	} {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		files[path] = string(b)
	}
	return files
}

func publisherFor(repo Repository) *Publisher { return recordedIn(repo, &memory{}) }

func recordedIn(repo Repository, attempts Attempts) *Publisher {
	p := New(func(site.Repository) Repository { return repo }, botLogin, attempts, slog.New(slog.DiscardHandler))
	p.wait = func(context.Context, int) error { return nil }
	return p
}

func value(t *testing.T, json string) *content.Value {
	t.Helper()
	v, err := content.ParseChange([]byte(json))
	if err != nil {
		t.Fatalf("ParseChange(%s): %v", json, err)
	}
	return v
}

func change(t *testing.T, path, before, after string) Change {
	t.Helper()
	return Change{Path: path, Before: value(t, before), After: value(t, after)}
}

// memory keeps attempts as the database does.
type memory struct {
	mu   sync.Mutex
	list []*kept
	// refuse, when set, is what starting an attempt returns, and refuseEnd what
	// ending one does.
	refuse, refuseEnd error
}

type kept struct {
	access.NewAttempt
	started time.Time
	state   access.AttemptState
	sha     string
}

func (m *memory) StartAttempt(_ context.Context, t access.NewAttempt) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refuse == nil || errors.Is(m.refuse, access.ErrUnknownOutcome) {
		m.list = append(m.list, &kept{NewAttempt: t, started: time.Now(), state: access.Open})
	}
	return m.refuse
}

func (m *memory) end(id uuid.UUID, state access.AttemptState, sha string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range m.list {
		if k.ID == id && m.refuseEnd == nil && k.state == access.Open {
			k.state, k.sha = state, sha
			return nil
		}
	}
	return errors.Join(m.refuseEnd, access.ErrSettled)
}

func (m *memory) AttemptLanded(_ context.Context, id uuid.UUID, sha string) error {
	return m.end(id, access.Landed, sha)
}

func (m *memory) AttemptFailed(_ context.Context, id uuid.UUID) error {
	return m.end(id, access.Failed, "")
}

func (m *memory) OpenAttempts(_ context.Context, age time.Duration) (open []access.OpenAttempt, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range m.list {
		if k.state == access.Open && time.Since(k.started) > age {
			open = append(open, access.OpenAttempt{ID: k.ID, Slugs: []string{"edity-sandbox"}, Parent: k.Parent, Started: k.started})
		}
	}
	return open, nil
}

// states are how the attempts ended, in the order they started.
func (m *memory) states() (states []access.AttemptState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range m.list {
		states = append(states, k.state)
	}
	return states
}

// anyone may publish anything.
func anyone(context.Context, []fields.Kind) (Author, error) { return Author{}, nil }

// signed is the trailer of the commit sha, which the App made.
func (r *fakeRepo) signed(t *testing.T, sha string) string {
	t.Helper()
	m, ok := ParseMessage(r.commits[sha].message)
	if !ok || m.Attempt == nil {
		t.Fatalf("not a Publish's message: %q", r.commits[sha].message)
	}
	return "Edity-Publication: " + m.Attempt.String()
}

func TestAPublishCommitsTheChangesAndAPatchBumpOnHead(t *testing.T) {
	repo := newRepo(t, sandboxFiles(t))
	head := repo.head
	draft := Draft{Page: "home", Changes: []Change{
		change(t, "hero.title", `"Fisioterapia cerca de ti, sin esperas"`, `"Fisioterapia en casa 中文"`),
		change(t, "plans.1.price", `49.5`, `52.00`),
		change(t, "services",
			`["Fisioterapia deportiva", "Suelo pélvico", "Punción seca", "Rehabilitación tras cirugía 🦴"]`,
			`["Punción seca", "Suelo pélvico"]`),
	}}

	published, err := publisherFor(repo).Publish(t.Context(), sandbox, draft, anyone)
	if err != nil {
		t.Fatal(err)
	}
	if published.SHA != repo.head || published.Version != (release.Version{1, 0, 1}) || published.Conflicts != nil {
		t.Errorf("Publish = %+v, want main HEAD %s at 1.0.1, no conflicts", published, repo.head)
	}
	commit := repo.commits[repo.head]
	if commit.parent != head {
		t.Errorf("the commit's parent is %s, want the HEAD it read, %s", commit.parent, head)
	}
	wantMessage := "content: publish home\n\nChanged:\n- hero.title\n- plans.1.price\n- services\n\n" + repo.signed(t, repo.head)
	if commit.message != wantMessage {
		t.Errorf("message:\n%s\nwant:\n%s", commit.message, wantMessage)
	}

	before := sandboxFiles(t)
	var changed []string
	for path, f := range commit.files {
		if f != repo.commits[head].files[path] {
			changed = append(changed, path)
		}
	}
	slices.Sort(changed)
	if !slices.Equal(changed, []string{"package.json", "src/content/home.json"}) {
		t.Errorf("the commit changes %v, want the page's content and package.json alone", changed)
	}
	if got, want := commit.files["package.json"], strings.Replace(before["package.json"], `"version": "1.0.0"`, `"version": "1.0.1"`, 1); got != want {
		t.Errorf("package.json:\n%s\nwant only its version changed", got)
	}
	// The file's own key order, values no Change touched as they were, and
	// the Changes' values written as the Editor writes them.
	want := strings.NewReplacer(
		`"title": "Fisioterapia cerca de ti, sin esperas"`, `"title": "Fisioterapia en casa 中文"`,
		`"price": 49.5`, `"price": 52`,
		`"services": [
    "Fisioterapia deportiva",
    "Suelo pélvico",
    "Punción seca",
    "Rehabilitación tras cirugía 🦴"
  ]`, `"services": ["Punción seca", "Suelo pélvico"]`,
	).Replace(before["src/content/home.json"])
	if got := commit.files["src/content/home.json"]; got != want {
		t.Errorf("home.json:\n%s\nwant:\n%s", got, want)
	}
}

func TestAChangeWhoseStoredValueMovedIsAConflictAndTheRestMerge(t *testing.T) {
	repo := newRepo(t, sandboxFiles(t))
	draft := Draft{Page: "home", Changes: []Change{
		change(t, "hero.cta", `"Pide tu cita"`, `"Ven a vernos"`),
		change(t, "visit.price", `35`, `40`),
		// The Item is gone from main.
		change(t, "plans.2.name", `"Premium"`, `"Premium plus"`),
		// The List's Items are not the ones the Client reordered.
		change(t, "plans.0.features", `["Una sesión al mes"]`, `["Dos sesiones al mes"]`),
	}}
	published, err := publisherFor(repo).Publish(t.Context(), sandbox, draft, anyone)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"hero.cta", "plans.2.name", "plans.0.features"}; !slices.Equal(published.Conflicts, want) {
		t.Errorf("Conflicts = %v, want %v", published.Conflicts, want)
	}
	if f := repo.file("src/content/home.json"); !strings.Contains(f, `"price": 40`) || !strings.Contains(f, `"cta": "Reserva tu cita"`) {
		t.Errorf("home.json does not hold the merged Change alone:\n%s", f)
	}
	if msg := repo.commits[repo.head].message; strings.Contains(msg, "hero.cta") || !strings.Contains(msg, "- visit.price\n") {
		t.Errorf("the message lists more or less than what merged:\n%s", msg)
	}
}

func TestAPublishInWhichEveryChangeIsAConflictCommitsNothing(t *testing.T) {
	repo := newRepo(t, sandboxFiles(t))
	head := repo.head
	draft := Draft{Page: "home", Changes: []Change{
		change(t, "hero.cta", `"Pide tu cita"`, `"Ven a vernos"`),
		change(t, "stats.patients", `12000`, `13000`),
	}}
	_, err := publisherFor(repo).Publish(t.Context(), sandbox, draft, anyone)
	var conflicts *ConflictsError
	if !errors.As(err, &conflicts) || !slices.Equal(conflicts.Paths, []string{"hero.cta", "stats.patients"}) {
		t.Errorf("Publish: %v, want both Conflicts", err)
	}
	if repo.head != head {
		t.Error("main moved")
	}
}

func TestAChangeAlreadyPublishedIsNoConflictAndCommitsNothing(t *testing.T) {
	repo := newRepo(t, sandboxFiles(t))
	draft := Draft{Page: "home", Changes: []Change{
		change(t, "visit.price", `35`, `40`),
		// hero.cta holds its value after already, whatever its value
		// before.
		change(t, "hero.cta", `"Pide tu cita"`, `"Reserva tu cita"`),
		change(t, "stats.patients", `12000`, `13000`),
	}}
	published, err := publisherFor(repo).Publish(t.Context(), sandbox, draft, anyone)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(published.Conflicts, []string{"stats.patients"}) {
		t.Errorf("Conflicts = %v, want stats.patients alone", published.Conflicts)
	}
	if msg := repo.commits[repo.head].message; msg != "content: publish home\n\nChanged:\n- visit.price\n\n"+repo.signed(t, repo.head) {
		t.Errorf("the message lists more than what merged:\n%s", msg)
	}

	// Nothing merges, and a Change is a Conflict: the Conflicts alone.
	head := repo.head
	_, err = publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: []Change{
		change(t, "hero.cta", `"Pide tu cita"`, `"Reserva tu cita"`),
		change(t, "stats.patients", `12000`, `13000`),
	}}, anyone)
	var conflicts *ConflictsError
	if !errors.As(err, &conflicts) || !slices.Equal(conflicts.Paths, []string{"stats.patients"}) || repo.head != head {
		t.Errorf("Publish: %v, want stats.patients alone as a Conflict, and no commit", err)
	}
}

// The Client missed the 202 of a Publish, and publishes the same Draft
// again: they are told of the Publish that made it, and can follow it.
func TestADraftAlreadyPublishedIsAnsweredWithThePagesLastPublish(t *testing.T) {
	repo := newRepo(t, sandboxFiles(t))
	draft := Draft{Page: "home", Changes: []Change{
		change(t, "visit.price", `35`, `40`),
		change(t, "services", `["Fisioterapia deportiva", "Suelo pélvico", "Punción seca", "Rehabilitación tras cirugía 🦴"]`, `["Punción seca", "Suelo pélvico"]`),
	}}
	first, err := publisherFor(repo).Publish(t.Context(), sandbox, draft, anyone)
	if err != nil {
		t.Fatal(err)
	}
	// A Developer's commit that does not touch the page.
	repo.push(map[string]string{"README.md": "# Fisio Sandbox"})

	again, err := publisherFor(repo).Publish(t.Context(), sandbox, draft, anyone)
	if err != nil || again.SHA != first.SHA || again.Version != (release.Version{1, 0, 1}) || again.Conflicts != nil || repo.made != 1 {
		t.Errorf("Publish again = %+v, %v, made %d, want the first Publish %s at 1.0.1 and no commit", again, err, repo.made, first.SHA)
	}

	// Published again after a later Publish of the page, it is that one.
	later, err := publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: []Change{change(t, "stats.patients", `12500`, `13000`)}}, anyone)
	if err != nil {
		t.Fatal(err)
	}
	again, err = publisherFor(repo).Publish(t.Context(), sandbox, draft, anyone)
	if err != nil || again.SHA != later.SHA || again.Version != (release.Version{1, 0, 2}) || repo.made != 2 {
		t.Errorf("Publish again = %+v, %v, made %d, want the later Publish %s at 1.0.2", again, err, repo.made, later.SHA)
	}
}

// With no Publish of the page to follow, an already published Change is
// what it would be without the rule.
func TestADraftAlreadyPublishedWithNoPublishOfThePage(t *testing.T) {
	repo := newRepo(t, sandboxFiles(t))
	head := repo.head
	_, err := publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: []Change{
		change(t, "hero.cta", `"Pide tu cita"`, `"Reserva tu cita"`),
	}}, anyone)
	var conflicts *ConflictsError
	if !errors.As(err, &conflicts) || !slices.Equal(conflicts.Paths, []string{"hero.cta"}) || repo.head != head {
		t.Errorf("Publish: %v, want hero.cta as a Conflict, and no commit", err)
	}

	// Before and after alike, the Change merges.
	published, err := publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: []Change{
		change(t, "hero.cta", `"Reserva tu cita"`, `"Reserva tu cita"`),
	}}, anyone)
	if err != nil || repo.made != 1 || published.SHA != repo.head {
		t.Errorf("Publish = %+v, %v, made %d, want one commit", published, err, repo.made)
	}
}

func TestAPublishThatBreaksALimitCommitsNothing(t *testing.T) {
	for name, c := range map[string]struct {
		changes []Change
		want    []fields.Violation
	}{
		"too long": {
			[]Change{change(t, "hero.cta", `"Reserva tu cita"`, `"`+strings.Repeat("a", 25)+`"`)},
			[]fields.Violation{{Path: "hero.cta", Limit: fields.MaxChars}},
		},
		"too many Items": {
			[]Change{change(t, "plans.0.features", `["Una sesión al mes", "Seguimiento por WhatsApp"]`, `["a", "b", "c", "d", "e", "f"]`)},
			[]fields.Violation{{Path: "plans.0.features", Limit: fields.MaxItems}},
		},
		"text for a number": {
			[]Change{change(t, "visit.price", `35`, `"35"`)},
			[]fields.Violation{{Path: "visit.price", Limit: fields.Type}},
		},
		"not a Field or a List": {
			[]Change{
				change(t, "hero", `{}`, `{}`),
				change(t, "plans.1", `{}`, `{}`),
				change(t, "brand.slogan", `"a"`, `"b"`),
				change(t, "visit.price", `35`, `36`),
			},
			[]fields.Violation{{Path: "hero", Limit: fields.Unknown}, {Path: "plans.1", Limit: fields.Unknown}, {Path: "brand.slogan", Limit: fields.Unknown}},
		},
		"both": {
			[]Change{change(t, "nope", `1`, `2`), change(t, "visit.price", `35`, `36.123`)},
			[]fields.Violation{{Path: "nope", Limit: fields.Unknown}, {Path: "visit.price", Limit: fields.Decimals}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo := newRepo(t, sandboxFiles(t))
			head := repo.head
			_, err := publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: c.changes}, anyone)
			var violations *ViolationsError
			if !errors.As(err, &violations) || !slices.Equal(violations.Violations, c.want) {
				t.Errorf("Publish: %v, want violations %v", err, c.want)
			}
			if repo.head != head {
				t.Error("main moved")
			}
		})
	}
}

// N3 over L7: content that breaks the Field definitions at HEAD is never
// committed, though no Change touched it.
func TestContentNoChangeTouchedMustPassTheFieldDefinitionsToo(t *testing.T) {
	files := sandboxFiles(t)
	files["src/content/home.json"] = strings.Replace(files["src/content/home.json"], `"Llámanos"`, `"Llámanos al 600 000 000 o escríbenos"`, 1)
	repo := newRepo(t, files)
	_, err := publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: []Change{change(t, "visit.price", `35`, `36`)}}, anyone)
	var violations *ViolationsError
	if !errors.As(err, &violations) || !slices.Equal(violations.Violations, []fields.Violation{{Path: "contact.call", Limit: fields.MaxChars}}) {
		t.Errorf("Publish: %v, want contact.call's maxChars", err)
	}
}

func TestAPageWithNoContentHasNoFields(t *testing.T) {
	for _, missing := range []string{"src/content/home.json", "src/content/home.schema.json"} {
		files := sandboxFiles(t)
		delete(files, missing)
		repo := newRepo(t, files)
		_, err := publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: []Change{change(t, "visit.price", `35`, `36`)}}, anyone)
		var violations *ViolationsError
		if !errors.As(err, &violations) || !slices.Equal(violations.Violations, []fields.Violation{{Path: "visit.price", Limit: fields.Unknown}}) {
			t.Errorf("without %s: %v, want visit.price unknown", missing, err)
		}
	}
}

func TestARepositoryThatCantBePublishedAsItIs(t *testing.T) {
	for name, breakIt := range map[string]func(map[string]string){
		"content that is not JSON": func(f map[string]string) { f["src/content/home.json"] += "}" },
		"a key twice":              func(f map[string]string) { f["src/content/home.json"] = `{"brand": {}, "brand": {}}` },
		"Field definitions in another dialect": func(f map[string]string) {
			f["src/content/home.schema.json"] = `{"$schema": "https://json-schema.org/draft/2020-12/schema"}`
		},
		"no package.json":   func(f map[string]string) { delete(f, "package.json") },
		"a version 1.0":     func(f map[string]string) { f["package.json"] = `{"version": "1.0"}` },
		"no version":        func(f map[string]string) { f["package.json"] = `{"name": "site"}` },
		"a version as text": func(f map[string]string) { f["package.json"] = `{"version": 1}` },
	} {
		files := sandboxFiles(t)
		breakIt(files)
		repo := newRepo(t, files)
		_, err := publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: []Change{change(t, "visit.price", `35`, `36`)}}, anyone)
		var broken *BrokenError
		if !errors.As(err, &broken) {
			t.Errorf("with %s: %v, want a BrokenError", name, err)
		}
	}
}

// The acceptance criterion: if main moves between read and commit, the
// commit is retried or rejected, never written on a stale base.
func TestWhenMainMovesThePublishStartsOverOnTheNewHead(t *testing.T) {
	repo := newRepo(t, sandboxFiles(t))
	// The Developer changes hero.cta between the Publish's reads and its
	// commit.
	moved := ""
	repo.beforeCommit = func(r *fakeRepo) {
		if moved == "" {
			files := r.commits[r.head].files
			r.push(map[string]string{"src/content/home.json": strings.Replace(files["src/content/home.json"], "Reserva tu cita", "Pide cita", 1)})
			moved = r.head
		}
	}
	draft := Draft{Page: "home", Changes: []Change{
		change(t, "hero.cta", `"Reserva tu cita"`, `"Ven a vernos"`),
		change(t, "visit.price", `35`, `40`),
	}}
	published, err := publisherFor(repo).Publish(t.Context(), sandbox, draft, anyone)
	if err != nil {
		t.Fatal(err)
	}
	if repo.made != 1 || repo.commits[published.SHA].parent != moved {
		t.Errorf("made %d commits, the last on %s, want one on the moved HEAD %s", repo.made, repo.commits[published.SHA].parent, moved)
	}
	// Read again on the new HEAD, hero.cta is a Conflict now.
	if !slices.Equal(published.Conflicts, []string{"hero.cta"}) {
		t.Errorf("Conflicts = %v, want hero.cta", published.Conflicts)
	}
	if f := repo.file("src/content/home.json"); !strings.Contains(f, `"cta": "Pide cita"`) || !strings.Contains(f, `"price": 40`) {
		t.Errorf("home.json:\n%s", f)
	}
}

func TestAPublishGivesUpWhenMainKeepsMoving(t *testing.T) {
	repo := newRepo(t, sandboxFiles(t))
	repo.beforeCommit = func(r *fakeRepo) { r.push(map[string]string{"README.md": r.head}) }
	_, err := publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: []Change{change(t, "visit.price", `35`, `40`)}}, anyone)
	if !errors.Is(err, ErrBusy) {
		t.Errorf("Publish: %v, want ErrBusy", err)
	}
	if repo.made != 0 {
		t.Errorf("made %d commits", repo.made)
	}
}

// GitHub sometimes answers STALE_DATA though main has not moved.
func TestAStaleAnswerOnAnUnmovedHeadIsRetried(t *testing.T) {
	repo := newRepo(t, sandboxFiles(t))
	head := repo.head
	repo.answers = []answer{{err: github.ErrStale}}
	published, err := publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: []Change{change(t, "visit.price", `35`, `40`)}}, anyone)
	if err != nil || repo.made != 1 || repo.commits[published.SHA].parent != head {
		t.Errorf("Publish = %+v, %v, made %d, want one commit on %s", published, err, repo.made, head)
	}
}

func TestACommitGitHubMadeWithoutTellingIsFoundAndNotMadeAgain(t *testing.T) {
	repo := newRepo(t, sandboxFiles(t))
	repo.answers = []answer{{landed: true, err: github.ErrUncertain}}
	published, err := publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: []Change{change(t, "visit.price", `35`, `40`)}}, anyone)
	if err != nil {
		t.Fatal(err)
	}
	if repo.made != 1 || published.SHA != repo.head || published.Version != (release.Version{1, 0, 1}) {
		t.Errorf("Publish = %+v, made %d, want the one commit at HEAD %s", published, repo.made, repo.head)
	}
}

// Ticket 20's uncertain commit, which GitHub made without telling, and
// which a Developer pushed on top of before the Publish read main again: the
// Changes are already published, so the Publish answers with its commit
// rather than with Conflicts.
func TestACommitGitHubMadeWithoutTellingUnderAnotherIsFound(t *testing.T) {
	repo := newRepo(t, sandboxFiles(t))
	repo.answers = []answer{{landed: true, err: github.ErrUncertain}}
	m := &memory{}
	p := recordedIn(repo, m)
	var landed string
	p.wait = func(context.Context, int) error {
		landed = repo.head
		repo.push(map[string]string{"README.md": "# Fisio Sandbox"})
		return nil
	}
	published, err := p.Publish(t.Context(), sandbox, Draft{Page: "home", Changes: []Change{change(t, "visit.price", `35`, `40`)}}, anyone)
	if err != nil || repo.made != 1 || published.SHA != landed || published.Version != (release.Version{1, 0, 1}) {
		t.Errorf("Publish = %+v, %v, made %d, want the commit that landed, %s, at 1.0.1", published, err, repo.made, landed)
	}
	if got := m.states(); !slices.Equal(got, []access.AttemptState{access.Landed}) || m.list[0].sha != landed {
		t.Errorf("the attempts are %v, want one, linked at once", got)
	}
}

func TestACommitGitHubDidNotMakeIsMadeOnce(t *testing.T) {
	repo := newRepo(t, sandboxFiles(t))
	repo.answers = []answer{{err: github.ErrUncertain}}
	published, err := publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: []Change{change(t, "visit.price", `35`, `40`)}}, anyone)
	if err != nil || repo.made != 1 || published.SHA != repo.head {
		t.Errorf("Publish = %+v, %v, made %d", published, err, repo.made)
	}
}

func TestAnErrorFromGitHubCommitsNothing(t *testing.T) {
	repo := newRepo(t, sandboxFiles(t))
	failed := &github.Error{Call: "createCommitOnBranch", Status: 200, Message: "Resource not accessible by integration"}
	repo.answers = []answer{{err: failed}}
	_, err := publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: []Change{change(t, "visit.price", `35`, `40`)}}, anyone)
	if !errors.Is(err, failed) || repo.made != 0 {
		t.Errorf("Publish: %v, made %d, want GitHub's error and no commit", err, repo.made)
	}
}

func TestDraftCheck(t *testing.T) {
	ok := change(t, "hero.title", `"a"`, `"b"`)
	for name, d := range map[string]Draft{
		"a page out of src/content": {Page: "../home", Changes: []Change{ok}},
		"a page with a dot":         {Page: "home.schema", Changes: []Change{ok}},
		"no page":                   {Changes: []Change{ok}},
		"no Changes":                {Page: "home"},
		"an empty key":              {Page: "home", Changes: []Change{change(t, "hero..title", `"a"`, `"b"`)}},
		"no path":                   {Page: "home", Changes: []Change{change(t, "", `"a"`, `"b"`)}},
		"one path twice":            {Page: "home", Changes: []Change{ok, ok}},
		"one inside another":        {Page: "home", Changes: []Change{change(t, "plans.1.features.0", `"a"`, `"b"`), change(t, "plans", `[]`, `[]`)}},
		"no value after":            {Page: "home", Changes: []Change{{Path: "hero.title", Before: value(t, `"a"`)}}},
	} {
		if err := d.Check(); err == nil {
			t.Errorf("%s: Check passed", name)
		}
	}
	d := Draft{Page: "home_2-b", Changes: []Change{ok, change(t, "plans.1.features", `[]`, `[]`), change(t, "plans.10.price", `1`, `2`), change(t, "plan", `[]`, `[]`)}}
	if err := d.Check(); err != nil {
		t.Errorf("Check: %v", err)
	}
}

func TestParseMessageReadsWhatAPublishWrote(t *testing.T) {
	id := uuid.MustParse("5f0c7a34-91b0-4d3e-8a55-0f3b7f3f1c22")
	m := message("home", []string{"hero.title", "plans.1.price", "services"}, id)
	if !strings.HasSuffix(m, "\n\nEdity-Publication: 5f0c7a34-91b0-4d3e-8a55-0f3b7f3f1c22") {
		t.Errorf("the message ends otherwise:\n%s", m)
	}
	got, ok := ParseMessage(m)
	if !ok || got.Page != "home" || !slices.Equal(got.Changed, []string{"hero.title", "plans.1.price", "services"}) || got.Attempt == nil || *got.Attempt != id {
		t.Errorf("ParseMessage(%q) = %+v, %v", m, got, ok)
	}
	// The sandbox's first Publish, as GitHub has it, with a name and a newline
	// at the end.
	if got, ok := ParseMessage("content: publish home\n\nChanged:\n- hero.cta\n\nEdity-Client: Edity end-to-end check\n"); !ok ||
		got.Page != "home" || !slices.Equal(got.Changed, []string{"hero.cta"}) || got.Attempt != nil {
		t.Errorf("ParseMessage of the sandbox's Publish = %+v, %v", got, ok)
	}
	for _, other := range []string{
		"Take @edity/core and @edity/astro 0.1.0 from npm (#3)\n\nCo-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>",
		"content: publish home",
		"content: publish home\n\nEdity-Client: Ana",
		"content: publish ../home\n\nChanged:\n- a\n\nEdity-Client: Ana",
		"content: publish home\n\nChanged:\n\nEdity-Client: Ana",
		"content: publish home\n\nChanged:\n- a\n\nEdity-Client: ",
		"content: publish home\n\nChanged:\n- a\n\nEdity-Client: Ana\nx",
		"content: publish home\n\nChanged:\n- a\n\nEdity-Publication: Ana",
		"content: publish home\n\nChanged:\n- a\n\nReviewed-By: Ana",
	} {
		if got, ok := ParseMessage(other); ok {
			t.Errorf("ParseMessage(%q) = %+v, want false", other, got)
		}
	}
}

func TestBumpPatchChangesTheVersionAlone(t *testing.T) {
	pkg := "{\n  \"name\": \"site\",\n  \"engines\": {\"version\": \"9.9.9\"},\n  \"version\":   \"1.4.9\" ,\n  \"private\": true\n}\n"
	version, bumped, err := bumpPatch([]byte(pkg))
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Replace(pkg, `"1.4.9"`, `"1.4.10"`, 1); version != (release.Version{1, 4, 10}) || string(bumped) != want {
		t.Errorf("bumpPatch = %s,\n%s\nwant 1.4.10,\n%s", version, bumped, want)
	}
	for _, broken := range []string{
		`{"version": "1.4.9", "version": "1.5.0"}`,
		`{"version": "01.4.9"}`,
		`{"version": "1.4.9-beta"}`,
		`{"version": "1.4.9"} {}`,
		`{"version": "1.4.9", "name": }`,
		`["1.4.9"]`,
		`{"version": "1.4.18446744073709551615"}`,
	} {
		if _, _, err := bumpPatch([]byte(broken)); err == nil {
			t.Errorf("bumpPatch(%s) passed", broken)
		}
	}
}

// asked records what a Publish asks to be authorized, and answers with err.
type asked struct {
	kinds [][]fields.Kind
	err   error
}

func (a *asked) authorize(_ context.Context, kinds []fields.Kind) (Author, error) {
	a.kinds = append(a.kinds, kinds)
	return Author{}, a.err
}

func (a *asked) want(t *testing.T, want ...[]fields.Kind) {
	t.Helper()
	if !slices.EqualFunc(a.kinds, want, slices.Equal) {
		t.Errorf("asked about the kinds %v, want %v", a.kinds, want)
	}
}

func TestAPublishIsAuthorizedForTheKindsItsChangesWrite(t *testing.T) {
	price := change(t, "visit.price", `35`, `40`)
	services := change(t, "services",
		`["Fisioterapia deportiva", "Suelo pélvico", "Punción seca", "Rehabilitación tras cirugía 🦴"]`, `["Suelo pélvico"]`)
	stale := change(t, "services", `[]`, `["Suelo pélvico"]`)
	for name, c := range map[string]struct {
		changes []Change
		want    []fields.Kind
	}{
		"a Field":              {[]Change{price}, []fields.Kind{fields.Field}},
		"a List":               {[]Change{services}, []fields.Kind{fields.Field, fields.List}},
		"a Field and Conflict": {[]Change{price, stale}, []fields.Kind{fields.Field, fields.List}},
	} {
		t.Run(name, func(t *testing.T) {
			repo := newRepo(t, sandboxFiles(t))
			refuses := &asked{err: errors.New("no")}
			if _, err := publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: c.changes}, refuses.authorize); !errors.Is(err, refuses.err) {
				t.Errorf("refused: got %v, want the refusal", err)
			}
			refuses.want(t, c.want)
			if repo.made != 0 {
				t.Errorf("made %d commits, want none", repo.made)
			}

			allows := &asked{}
			if _, err := publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: c.changes}, allows.authorize); err != nil {
				t.Errorf("allowed: %v", err)
			}
			allows.want(t, c.want)
		})
	}
}

func TestAPublishThatAnswersWithAnotherIsAuthorizedToo(t *testing.T) {
	repo := newRepo(t, sandboxFiles(t))
	draft := Draft{Page: "home", Changes: []Change{change(t, "visit.price", `35`, `40`)}}
	if _, err := publisherFor(repo).Publish(t.Context(), sandbox, draft, anyone); err != nil {
		t.Fatal(err)
	}
	refuses := &asked{err: errors.New("no")}
	if _, err := publisherFor(repo).Publish(t.Context(), sandbox, draft, refuses.authorize); !errors.Is(err, refuses.err) {
		t.Errorf("got %v, want the refusal", err)
	}
}

func TestAPublishUnderWayGoesOnWhateverIsRefusedLater(t *testing.T) {
	repo := newRepo(t, sandboxFiles(t))
	who := &asked{}
	// Main moves twice, and access is gone from the first commit on.
	moves := 2
	repo.beforeCommit = func(r *fakeRepo) {
		who.err = errors.New("no")
		if moves > 0 {
			moves--
			r.push(map[string]string{"README.md": fmt.Sprint(moves)})
		}
	}

	_, err := publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: []Change{change(t, "visit.price", `35`, `40`)}}, who.authorize)

	if err != nil || repo.made != 1 {
		t.Errorf("Publish = %v after %d commits, want it to finish", err, repo.made)
	}
	who.want(t, []fields.Kind{fields.Field})
}

func TestAPublishStartedOverAsksAboutAKindItWasNotAuthorizedFor(t *testing.T) {
	const (
		text = `{"$schema": "https://github.com/RMYPG/edity/contracts/v1/schema", "type": "object", "additionalProperties": false,
			"properties": {"rows": {"type": "array", "items": {"type": "string"}}}}`
		switches = `{"$schema": "https://github.com/RMYPG/edity/contracts/v1/schema", "type": "object", "additionalProperties": false,
			"properties": {"rows": {"type": "array", "items": {"type": ["string", "boolean"]}}}}`
	)
	files := sandboxFiles(t)
	files["src/content/home.json"], files["src/content/home.schema.json"] = `{"rows": ["a"]}`, text
	repo := newRepo(t, files)
	who := &asked{}
	repo.beforeCommit = func(r *fakeRepo) {
		who.err = errors.New("no")
		r.push(map[string]string{"src/content/home.schema.json": switches})
	}

	_, err := publisherFor(repo).Publish(t.Context(), sandbox, Draft{Page: "home", Changes: []Change{change(t, "rows", `["a"]`, `["b"]`)}}, who.authorize)

	if !errors.Is(err, who.err) || repo.made != 0 {
		t.Errorf("Publish = %v after %d commits, want the refusal and none", err, repo.made)
	}
	who.want(t, []fields.Kind{fields.Field, fields.List}, []fields.Kind{fields.NotEditable, fields.List})
}
