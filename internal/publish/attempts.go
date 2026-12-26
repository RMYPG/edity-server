package publish

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/github"
	"github.com/RMYPG/edity-server/internal/site"
)

// Attempts is the record of who tried to publish what. *access.Access is one,
// which says what each method does.
type Attempts interface {
	StartAttempt(ctx context.Context, t access.NewAttempt) error
	AttemptLanded(ctx context.Context, id uuid.UUID, sha string) error
	AttemptFailed(ctx context.Context, id uuid.UUID) error
	OpenAttempts(ctx context.Context, age time.Duration) ([]access.OpenAttempt, error)
}

const (
	// SettlePeriod is how often Settles looks for the open attempts' commits.
	SettlePeriod = 5 * time.Minute
	// underWay is how long an attempt is left to the request that makes it. It
	// is well over what that has, together with the 10 seconds after which
	// GitHub ends a request, so no commit comes later than this.
	underWay = 2 * time.Minute
	// lookTimeout bounds the search for the commits of one Site's attempts.
	lookTimeout = time.Minute
	// clockSlack is more than GitHub's clock and the database's may differ by.
	clockSlack = 5 * time.Minute
)

// An attempt is one commit GitHub was asked for.
type attempt struct {
	id   uuid.UUID
	plan *plan
}

// start records an attempt at pl by author, and writes its identifier in the
// commit's message.
func (p *Publisher) start(ctx context.Context, pl *plan, author Author) (attempt, error) {
	a := attempt{id: uuid.New(), plan: pl}
	pl.commit.Message = message(pl.page, pl.merged, a.id)
	err := p.attempts.StartAttempt(ctx, access.NewAttempt{
		ID: a.id, Site: author.Site, Actor: author.Actor, Organization: author.Organization, Member: author.Member,
		Version: pl.version.String(), Parent: pl.commit.Parent,
	})
	if err == nil {
		return a, nil
	}
	if errors.Is(err, access.ErrUnknownOutcome) {
		// If it is there, it is of a commit GitHub is never asked for.
		p.failed(ctx, a.id)
	}
	return attempt{}, fmt.Errorf("%w: %w", ErrNotRecorded, err)
}

// landed links the attempt id to its commit. The Publish is made whether the
// database takes it or not, and what it doesn't take Settles does later.
func (p *Publisher) landed(ctx context.Context, id uuid.UUID, sha string) {
	if err := p.attempts.AttemptLanded(context.WithoutCancel(ctx), id, sha); err != nil {
		p.logger.LogAttrs(ctx, slog.LevelWarn, "publish attempt not linked to its commit",
			slog.String("publication", id.String()), slog.String("sha", sha), slog.String("error", err.Error()))
	}
}

// failed ends the attempt id, which certainly made no commit.
func (p *Publisher) failed(ctx context.Context, id uuid.UUID) {
	if err := p.attempts.AttemptFailed(context.WithoutCancel(ctx), id); err != nil {
		p.logger.LogAttrs(ctx, slog.LevelWarn, "publish attempt not ended",
			slog.String("publication", id.String()), slog.String("error", err.Error()))
	}
}

// lookFor looks for the commit of one of a Publish's own open attempts from head
// back, and returns the Publish if it found one. told is whether head certainly
// has none of the others. They stay open: only Settles ends an attempt because
// its commit is not there.
func (p *Publisher) lookFor(ctx context.Context, repo Repository, head string, open []attempt) (published Published, told, found bool) {
	told = true
	for _, a := range open {
		sha, err := p.find(ctx, repo, head, a.id, a.plan.commit.Parent)
		if err == nil {
			p.landed(ctx, a.id, sha)
			return a.plan.published(sha), true, true
		}
		told = told && (errors.Is(err, errUnmoved) || errors.Is(err, errAbsent))
	}
	return Published{}, told, false
}

// undecided is why nobody can tell yet whether an attempt made its commit.
type undecided string

func (u undecided) Error() string { return string(u) }

const (
	errUnmoved    undecided = "main has not moved since, so its commit could still come"
	errRewritten  undecided = "main was rewritten since, which could have taken its commit away"
	errUnverified undecided = "a commit carries its identifier, but it is not as GitHub makes the App's"
	// errAbsent is an attempt with no commit on main, which has moved on.
	errAbsent undecided = "no commit on main carries its identifier"
)

// find returns the commit on main, whose HEAD is head, that the attempt id made
// on parent. An error means that it can't tell, or errAbsent.
//
// GitHub makes a commit only while main is at its parent, so it is among those
// that came after the parent, however many they are.
func (p *Publisher) find(ctx context.Context, repo Repository, head string, id uuid.UUID, parent string) (string, error) {
	if head == parent {
		return "", errUnmoved
	}
	bot, err := p.bot(ctx)
	if err != nil {
		return "", err
	}
	commits, err := repo.Since(ctx, parent, head)
	if errors.Is(err, github.ErrNotAfter) || errors.Is(err, github.ErrNotFound) {
		// GitHub forgets a commit some time after no branch has it.
		return "", errRewritten
	}
	if err != nil {
		return "", err
	}
	mentioned := false
	for _, c := range commits {
		if !strings.Contains(c.Message, id.String()) {
			continue
		}
		mentioned = true
		m, ok := ParseMessage(c.Message)
		if ok && m.Attempt != nil && *m.Attempt == id && c.MadeFor == bot && slices.Equal(c.Parents, []string{parent}) {
			return c.SHA, nil
		}
	}
	if mentioned {
		// Someone wrote it by hand or amended the real one, or GitHub fails to
		// verify that for now.
		return "", errUnverified
	}
	return "", errAbsent
}

// Settles looks for the commits of the open attempts on sites every period,
// from now until ctx is done: those whose answer was lost, whose link the
// database didn't take, or whose server stopped. Each one still open after
// that is logged as "publish attempt open", which the platform's alert reads.
func (p *Publisher) Settles(ctx context.Context, sites []site.Site, period time.Duration) {
	tick := time.NewTicker(period)
	defer tick.Stop()
	s := settler{Publisher: p, absent: map[uuid.UUID]bool{}}
	for {
		s.settle(ctx, sites)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// settler is what Settles remembers between its rounds.
type settler struct {
	*Publisher
	round int
	// absent are the open attempts whose commit was not on main in an earlier
	// round.
	absent map[uuid.UUID]bool
}

// settle is one round. Its number tells which attempt of a Site goes first: each
// has its turn, so that none can hold up the others for good.
func (p *settler) settle(ctx context.Context, sites []site.Site) {
	defer func() { p.round++ }()
	open, err := p.attempts.OpenAttempts(ctx, underWay)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		p.logger.LogAttrs(ctx, slog.LevelError, "open publish attempts not read", slog.String("error", err.Error()))
		return
	}
	slugOf := func(o access.OpenAttempt) string { return strings.Join(o.Slugs[:min(1, len(o.Slugs))], "") }
	bySite := map[string][]access.OpenAttempt{}
	for _, o := range open {
		bySite[slugOf(o)] = append(bySite[slugOf(o)], o)
	}
	for _, slug := range slices.Sorted(maps.Keys(bySite)) {
		// A Site whose GitHub is slow holds up the others for this long at most.
		looking, cancel := context.WithTimeout(ctx, lookTimeout)
		attempts := bySite[slug]
		first := p.round % len(attempts)
		for _, o := range slices.Concat(attempts[first:], attempts[:first]) {
			err := p.settleOne(looking, sites, o)
			if ctx.Err() != nil {
				break
			}
			if err != nil {
				p.logger.LogAttrs(ctx, slog.LevelWarn, "publish attempt open",
					slog.String("site", slug), slog.String("publication", o.ID.String()),
					slog.Time("started", o.Started.UTC()), slog.Int("open_minutes", int(time.Since(o.Started).Minutes())),
					slog.String("reason", err.Error()))
			}
		}
		cancel()
	}
}

// settleOne returns nil once the end of o is told and recorded.
func (p *settler) settleOne(ctx context.Context, sites []site.Site, o access.OpenAttempt) error {
	i := slices.IndexFunc(sites, func(s site.Site) bool { return slices.Contains(o.Slugs, s.ID) })
	if i < 0 {
		return errors.New("this server does not serve its Site")
	}
	repo := p.repository(sites[i].Repository)
	head, err := repo.Head(ctx, branch)
	if err != nil {
		return err
	}
	sha, err := p.find(ctx, repo, head, o.ID, o.Parent)
	end := access.Landed
	switch {
	case err == nil:
		err = p.attempts.AttemptLanded(ctx, o.ID, sha)
	case errors.Is(err, errAbsent):
		end = access.Failed
		err = p.neverLanded(ctx, repo, o)
	}
	if err != nil {
		return err
	}
	p.logger.LogAttrs(ctx, slog.LevelInfo, "publish attempt settled",
		slog.String("site", sites[i].ID), slog.String("publication", o.ID.String()),
		slog.String("end", string(end)), slog.String("sha", sha))
	return nil
}

// neverLanded ends o, whose commit is not on main although main has moved on
// from its parent. GitHub can't make it any more, and if nobody rewrote main it
// never did. How long ago o started plays no part.
func (p *settler) neverLanded(ctx context.Context, repo Repository, o access.OpenAttempt) error {
	rewritten, err := repo.LastRewrite(ctx, branch)
	if err != nil {
		return err
	}
	// GitHub's clock tells one time and the database's the other.
	if rewritten.After(o.Started.Add(-clockSlack)) {
		return errRewritten
	}
	if !p.absent[o.ID] {
		// GitHub may list a rewrite a little after it shows the new main, so
		// the next round has to find the same.
		p.absent[o.ID] = true
		return errAbsent
	}
	if err := p.attempts.AttemptFailed(ctx, o.ID); err != nil {
		return err
	}
	delete(p.absent, o.ID)
	return nil
}
