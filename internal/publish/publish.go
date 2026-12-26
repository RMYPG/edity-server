// Package publish makes a Publish: it reads a page's content and Field
// definitions from the Site repository at main HEAD, finds the Changes that
// are Conflicts and those already published, merges the others, checks the content they make against
// the Field definitions, and commits it on top of that HEAD with a patch
// bump of package.json, which a workflow in the Site repository then cuts
// as a Release (ADR-0003).
//
// A Publish writes only the page's content file and package.json (V4), and
// nothing it commits breaks the Field definitions at the commit it goes on
// (N3).
//
// Each attempt at a commit is recorded before GitHub is asked for it, and its
// commit says nothing of the Client but the attempt's random identifier. An
// attempt whose answer was lost is found again by that identifier alone, never
// by what a commit holds or by when it was made, which could be another
// person's (attempts.go).
package publish

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/content"
	"github.com/RMYPG/edity-server/internal/fields"
	"github.com/RMYPG/edity-server/internal/github"
	"github.com/RMYPG/edity-server/internal/release"
	"github.com/RMYPG/edity-server/internal/site"
)

// branch is the branch every Publish commits on (ADR-0003).
const branch = "main"

// tries is how many times a Publish reads main and commits on it before
// it gives up, when main moves in between each time.
const tries = 3

// A Repository is a Site repository, as the publisher App reads and writes
// it. *github.Repo is one.
type Repository interface {
	Head(ctx context.Context, branch string) (string, error)
	// File returns github.ErrNotFound when there is no file at path.
	File(ctx context.Context, path, ref string) ([]byte, error)
	// CreateCommit returns github.ErrStale or github.ErrUncertain as
	// *github.Repo does.
	CreateCommit(ctx context.Context, c github.NewCommit) (string, error)
	// Since returns every commit head has and base has not, and
	// github.ErrNotAfter when head does not come after base.
	Since(ctx context.Context, base, head string) ([]github.GitCommit, error)
	// LastRewrite returns when branch was last force pushed, deleted or created,
	// or the zero time.
	LastRewrite(ctx context.Context, branch string) (time.Time, error)
	// Commits returns the newest commits from ref back that change the
	// file at path, newest first.
	Commits(ctx context.Context, ref, path string) ([]github.GitCommit, error)
}

// A Publisher makes Publishes. It is safe for concurrent use.
type Publisher struct {
	repository func(site.Repository) Repository
	bot        func(context.Context) (string, error)
	attempts   Attempts
	logger     *slog.Logger
	// wait pauses before a Publish reads main again.
	wait func(ctx context.Context, attempt int) error
}

// New returns a Publisher that reaches a Site's repository through
// repository, and tells its own commits by their author, the login bot
// returns: the publisher App's. It records each attempt in attempts.
func New[R Repository](repository func(site.Repository) R, bot func(context.Context) (string, error), attempts Attempts, logger *slog.Logger) *Publisher {
	return &Publisher{
		repository: func(r site.Repository) Repository { return repository(r) }, bot: bot,
		attempts: attempts, logger: logger, wait: backOff,
	}
}

// backOff waits a little longer before each new attempt.
func backOff(ctx context.Context, attempt int) error {
	t := time.NewTimer(time.Duration(attempt) * 500 * time.Millisecond)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// A Client is the person who publishes, as Edity knows them.
type Client struct {
	// Name is what they are called. No commit or issue carries it.
	Name string
	// Locale is the Client's locale, which the Editor's language follows (N6).
	Locale string
}

// An Author is who publishes, and for whom.
type Author struct {
	// Site is the Site's identifier in Edity's database.
	Site  uuid.UUID
	Actor access.Actor
	// Organization is the one the Actor publishes for, and Member their place
	// in it.
	Organization, Member uuid.UUID
}

// Authorize tells whether the Client may publish Changes that write kinds of
// Field, and as whom. Publish gives up with any error it returns.
type Authorize func(ctx context.Context, kinds []fields.Kind) (Author, error)

// A Draft is the Changes a Client publishes on one page.
type Draft struct {
	// Page is the page's name, its content collection's.
	Page    string
	Changes []Change
}

// A Change is an edit to the Field or List at Path, from Before to After.
type Change struct {
	Path   string
	Before *content.Value
	After  *content.Value
}

// pageName is the OpenAPI file's pattern for a page.
var pageName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// Check tells why d is not a Draft whatever the Site's content: a page whose
// name could lead out of src/content/, no Changes, a path that is not a
// content path, or two Changes for one Field or List, or one inside the
// other's, which the Editor never sends.
func (d Draft) Check() error {
	if !pageName.MatchString(d.Page) {
		return fmt.Errorf("%q is not a page name", d.Page)
	}
	if len(d.Changes) == 0 {
		return errors.New("no Changes")
	}
	paths := map[string]bool{}
	for _, c := range d.Changes {
		if c.Before == nil || c.After == nil {
			return fmt.Errorf("the Change to %s has no value before or after", c.Path)
		}
		if keys := content.Keys(c.Path); len(keys) == 0 || slices.Contains(keys, "") {
			return fmt.Errorf("%q is not a content path", c.Path)
		}
		if paths[c.Path] {
			return fmt.Errorf("two Changes to %s", c.Path)
		}
		paths[c.Path] = true
	}
	for path := range paths {
		keys := content.Keys(path)
		for n := 1; n < len(keys); n++ {
			if outer := strings.Join(keys[:n], "."); paths[outer] {
				return fmt.Errorf("a Change to %s inside the Change to %s", path, outer)
			}
		}
	}
	return nil
}

// Published is a Publish that was committed.
type Published struct {
	SHA string
	// Version is the version of the Release the commit becomes.
	Version release.Version
	// Conflicts are the paths of the Changes that did not merge.
	Conflicts []string
}

// A ConflictsError is a Publish in which every Change is a Conflict, so
// nothing was committed.
type ConflictsError struct {
	Paths []string
}

func (e *ConflictsError) Error() string {
	return "every Change is a Conflict: " + strings.Join(e.Paths, ", ")
}

// A ViolationsError is a Publish whose Changes, or the content they would
// make, break the page's Field definitions, so nothing was committed.
type ViolationsError struct {
	Violations []fields.Violation
}

func (e *ViolationsError) Error() string {
	return fmt.Sprintf("the Changes break the Field definitions: %v", e.Violations)
}

// A BrokenError is a Site repository whose main can't be published as it
// is: its content or Field definitions at main HEAD can't be read, or its
// package.json has no version to bump. The Developer has to fix it.
type BrokenError struct {
	Reason error
}

func (e *BrokenError) Error() string {
	return "the Site repository can't be published as it is: " + e.Reason.Error()
}

func (e *BrokenError) Unwrap() error { return e.Reason }

// ErrBusy is a Publish that main kept moving under.
var ErrBusy = errors.New("main moved each time the Publish went to commit")

// ErrUntold is an ErrBusy that may have made its commit all the same.
var ErrUntold = fmt.Errorf("%w: GitHub did not tell whether it made a commit", ErrBusy)

// ErrNotRecorded is a Publish that committed nothing because the database
// didn't take the record of it.
var ErrNotRecorded = errors.New("the Publish could not be recorded")

// Publish publishes d on s for the Client authorize knows. It returns a
// *ConflictsError, a *ViolationsError or a *BrokenError when it commits nothing
// for those reasons. When main moves between reading it and committing, it reads main
// again and starts over, and gives up with ErrBusy after a few attempts:
// it never commits on a HEAD it did not read.
//
// A Change whose Field or List already holds its value after is already
// published, whatever its value before, as when the Client missed the
// answer to the Publish that made it and publishes again. It is not a
// Conflict, and it has nothing to commit. When every Change of d is
// already published, Publish commits nothing and returns the page's last
// Publish, so that the Client can follow it.
//
// It asks authorize once it knows what d's Changes write and that they are
// valid, just before it commits or answers with a Publish. From then on the
// Publish is under way: starting over asks again only if the Field definitions
// moved too, and a Change now writes a kind that authorize was not asked about.
//
// Each commit it asks GitHub for is an attempt of its own, recorded first. When
// GitHub's answer is lost, it looks for the commit before it tries again, and
// leaves what it can't tell to Settles.
func (p *Publisher) Publish(ctx context.Context, s site.Site, d Draft, authorize Authorize) (Published, error) {
	if err := d.Check(); err != nil {
		return Published{}, err
	}
	repo := p.repository(s.Repository)
	// open are the attempts whose answers were lost.
	var open []attempt
	var author Author
	var authorized []fields.Kind
	// giveUp ends a Publish that err stopped, without saying that it committed
	// nothing when an answer was lost.
	giveUp := func(err error) error {
		if len(open) == 0 {
			return err
		}
		return fmt.Errorf("%w, and then: %s", ErrUntold, err.Error())
	}
	for try := range tries {
		if try > 0 {
			if err := p.wait(ctx, try); err != nil {
				return Published{}, giveUp(err)
			}
		}
		head, err := repo.Head(ctx, branch)
		if err != nil && len(open) > 0 {
			// The search for its commit starts with this.
			continue
		}
		if err != nil {
			return Published{}, err
		}
		published, told, found := p.lookFor(ctx, repo, head, open)
		if found {
			return published, nil
		}
		if !told {
			// Its commit may be there, and going on could make it twice, or
			// answer with a Conflict with itself.
			continue
		}
		pl, err := p.prepare(ctx, repo, head, d)
		if answersDraft(err) {
			return Published{}, err
		}
		if err != nil {
			return Published{}, giveUp(err)
		}
		if slices.ContainsFunc(pl.kinds, func(k fields.Kind) bool { return !slices.Contains(authorized, k) }) {
			if author, err = authorize(ctx, pl.kinds); err != nil {
				return Published{}, err
			}
			authorized = append(authorized, pl.kinds...)
		}
		if pl.done != nil {
			return *pl.done, nil
		}
		a, err := p.start(ctx, pl, author)
		if err != nil {
			return Published{}, giveUp(err)
		}
		sha, err := repo.CreateCommit(ctx, pl.commit)
		switch {
		case err == nil:
			p.landed(ctx, a.id, sha)
			return pl.published(sha), nil
		case errors.Is(err, github.ErrUncertain):
			open = append(open, a)
		case errors.Is(err, github.ErrStale):
			// Main moved, or GitHub has yet to see it where Head read it.
			p.failed(ctx, a.id)
		default:
			p.failed(ctx, a.id)
			return Published{}, giveUp(err)
		}
	}
	if len(open) == 0 {
		return Published{}, ErrBusy
	}
	if head, err := repo.Head(ctx, branch); err == nil {
		if published, _, found := p.lookFor(ctx, repo, head, open); found {
			return published, nil
		}
	}
	return Published{}, ErrUntold
}

// answersDraft tells whether err is what the content on main answers a Draft
// with, once none of the Publish's own commits is there.
func answersDraft(err error) bool {
	var (
		conflicts  *ConflictsError
		violations *ViolationsError
		broken     *BrokenError
	)
	return errors.As(err, &conflicts) || errors.As(err, &violations) || errors.As(err, &broken)
}

// A plan is the commit a Publish makes on one HEAD, or, when it has
// nothing to commit, the Publish it answers with instead.
type plan struct {
	// kinds are what the Changes write, merged or not, each once.
	kinds []fields.Kind
	// commit has its message once the attempt has its identifier.
	commit    github.NewCommit
	page      string
	merged    []string
	version   release.Version
	conflicts []string
	done      *Published
}

func (pl *plan) published(sha string) Published {
	return Published{SHA: sha, Version: pl.version, Conflicts: pl.conflicts}
}

// prepare reads the page at head and works out the commit d makes on it.
func (p *Publisher) prepare(ctx context.Context, repo Repository, head string, d Draft) (*plan, error) {
	contentPath := "src/content/" + d.Page + ".json"
	file, err := readFile(ctx, repo, contentPath, head)
	if err != nil {
		return nil, err
	}
	schema, err := readFile(ctx, repo, "src/content/"+d.Page+".schema.json", head)
	if err != nil {
		return nil, err
	}
	if file == nil || schema == nil {
		// No such page, so none of its Fields or Lists.
		var unknown []fields.Violation
		for _, c := range d.Changes {
			unknown = append(unknown, fields.Violation{Path: c.Path, Limit: fields.Unknown})
		}
		return nil, &ViolationsError{Violations: unknown}
	}
	defs, err := fields.Compile(schema)
	if err != nil {
		return nil, &BrokenError{fmt.Errorf("%s at %s: %w", contentPath, head, err)}
	}
	page, err := content.Parse(file)
	if err != nil {
		return nil, &BrokenError{fmt.Errorf("%s at %s: %w", contentPath, head, err)}
	}
	pkg, err := readFile(ctx, repo, "package.json", head)
	if err != nil {
		return nil, err
	}
	if pkg == nil {
		return nil, &BrokenError{fmt.Errorf("no package.json at %s", head)}
	}
	version, bumped, err := bumpPatch(pkg)
	if err != nil {
		return nil, &BrokenError{fmt.Errorf("package.json at %s: %w", head, err)}
	}

	var kinds []fields.Kind
	for _, c := range d.Changes {
		kinds = append(kinds, defs.KindsOf(c.Path)...)
	}
	slices.Sort(kinds)
	kinds = slices.Compact(kinds)

	var violations []fields.Violation
	var conflicts, merged []string
	// already counts the Changes already published, which the Field or List
	// holds already: none is a Conflict, and none has anything to commit.
	already := 0
	for _, c := range d.Changes {
		if defs.KindOf(c.Path) == fields.NotEditable {
			violations = append(violations, fields.Violation{Path: c.Path, Limit: fields.Unknown})
			continue
		}
		stored, ok := page.At(c.Path)
		switch {
		case ok && content.Equal(stored, c.After):
			already++
		case !ok || !content.Equal(stored, c.Before):
			// A Change whose Field, List or Item is gone is a Conflict too.
			conflicts = append(conflicts, c.Path)
		default:
			page.Replace(c.Path, c.After)
			merged = append(merged, c.Path)
		}
	}
	if already == len(d.Changes) {
		last, found, err := p.lastPublish(ctx, repo, head, contentPath)
		if err != nil {
			return nil, err
		}
		if found {
			return &plan{kinds: kinds, done: &last}, nil
		}
		// No Publish of the page to follow: each Change merges or is a
		// Conflict by its value before alone.
		for _, c := range d.Changes {
			if stored, _ := page.At(c.Path); content.Equal(stored, c.Before) {
				page.Replace(c.Path, c.After)
				merged = append(merged, c.Path)
			} else {
				conflicts = append(conflicts, c.Path)
			}
		}
	}
	if len(merged) == 0 && len(violations) == 0 {
		return nil, &ConflictsError{Paths: conflicts}
	}
	if len(merged) > 0 {
		// The whole content, which no Field definitions at head may refuse,
		// changed or not (N3).
		violations = append(violations, defs.Violations(page.Decoded())...)
	}
	for _, v := range violations {
		if v.Path == "" {
			return nil, &BrokenError{fmt.Errorf("%s at %s is not the page's content", contentPath, head)}
		}
	}
	if len(violations) > 0 {
		return nil, &ViolationsError{Violations: violations}
	}

	return &plan{
		kinds: kinds,
		commit: github.NewCommit{
			Branch: branch,
			Parent: head,
			Files: []github.File{
				{Path: contentPath, Contents: page.Format()},
				{Path: "package.json", Contents: bumped},
			},
		},
		page:      d.Page,
		merged:    merged,
		version:   version,
		conflicts: conflicts,
	}, nil
}

// lastPublish returns the page's last Publish: the newest of the App's
// commits from head back that change the page's content file, at the
// version of its package.json. It returns false when there is none among
// the commits that change it last.
func (p *Publisher) lastPublish(ctx context.Context, repo Repository, head, contentPath string) (Published, bool, error) {
	bot, err := p.bot(ctx)
	if err != nil {
		return Published{}, false, err
	}
	commits, err := repo.Commits(ctx, head, contentPath)
	if err != nil {
		return Published{}, false, err
	}
	for _, c := range commits {
		if c.Author != bot {
			continue
		}
		pkg, err := readFile(ctx, repo, "package.json", c.SHA)
		if err != nil {
			return Published{}, false, err
		}
		v, ok := release.VersionOf(pkg)
		return Published{SHA: c.SHA, Version: v}, ok, nil
	}
	return Published{}, false, nil
}

// readFile returns nil for a file that is not there.
func readFile(ctx context.Context, repo Repository, path, ref string) ([]byte, error) {
	b, err := repo.File(ctx, path, ref)
	if errors.Is(err, github.ErrNotFound) {
		return nil, nil
	}
	if b == nil && err == nil {
		b = []byte{}
	}
	return b, err
}

// message is the commit message: the paths of the Changes that merged, and the
// attempt's identifier last, in a trailer as Git reads them.
func message(page string, paths []string, attempt uuid.UUID) string {
	var b strings.Builder
	fmt.Fprintf(&b, "content: publish %s\n\nChanged:\n", page)
	for _, path := range paths {
		fmt.Fprintf(&b, "- %s\n", path)
	}
	fmt.Fprintf(&b, "\n%s: %s", trailer, attempt)
	return b.String()
}

const (
	trailer = "Edity-Publication"
	// oldTrailer named the Client. Commits made before trailer have it.
	oldTrailer = "Edity-Client"
)

// A Message is what the commit message of a Publish says.
type Message struct {
	Page string
	// Changed are the paths of the Changes that merged.
	Changed []string
	// Attempt is the identifier in the Edity-Publication trailer, or nil in an
	// old message, which names the Client instead. Anyone can write one in a
	// commit of their own, so it tells nothing by itself.
	Attempt *uuid.UUID
}

// ParseMessage reads the commit message of a Publish, as Publish writes it or
// used to. It returns false for any other message.
func ParseMessage(m string) (Message, bool) {
	headline, rest, _ := strings.Cut(m, "\n\n")
	page, ok := strings.CutPrefix(headline, "content: publish ")
	if !ok || !pageName.MatchString(page) {
		return Message{}, false
	}
	list, last, _ := cutLast(strings.TrimRight(rest, "\n"), "\n\n")
	name, value, ok := strings.Cut(last, ": ")
	if !ok || value == "" || strings.Contains(value, "\n") {
		return Message{}, false
	}
	msg := Message{Page: page}
	switch name {
	case trailer:
		id, err := uuid.Parse(value)
		if err != nil {
			return Message{}, false
		}
		msg.Attempt = &id
	case oldTrailer:
	default:
		return Message{}, false
	}
	list, ok = strings.CutPrefix(list, "Changed:\n")
	if !ok {
		return Message{}, false
	}
	for line := range strings.SplitSeq(list, "\n") {
		path, ok := strings.CutPrefix(line, "- ")
		if !ok || path == "" {
			return Message{}, false
		}
		msg.Changed = append(msg.Changed, path)
	}
	return msg, true
}

// cutLast is strings.Cut at the last sep.
func cutLast(s, sep string) (before, after string, found bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}
