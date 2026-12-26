package access

import (
	"context"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
)

const publishStarted = "publish_started"

// NewAttempt is one try at committing a Publish.
type NewAttempt struct {
	// ID is random, and new for each try. It is all the commit says of who
	// made it.
	ID uuid.UUID
	// Site is the Site's identifier, not its address name.
	Site  uuid.UUID
	Actor Actor
	// Organization is the one the Actor publishes for, and Member their place
	// in it.
	Organization, Member uuid.UUID
	// Version is the version the commit is to become, for people to read.
	Version string
	// Parent is the commit it is to go on.
	Parent string
}

// StartAttempt records t and its event, or nothing. It comes before GitHub is
// asked for the commit, so that no commit is ever without a record. After
// ErrUnknownOutcome the record may be there.
func (a *Access) StartAttempt(ctx context.Context, t NewAttempt) error {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	return a.transact(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `WITH started AS (
				INSERT INTO access_event(action, actor_id, acting_org, member_id, credential_id, site_id, object_id, before_state, after_state)
				VALUES ($1, $2, $3, $4, $5, $6, $7, '{}', $8) RETURNING seq
			)
			INSERT INTO publication(id, site_id, actor_id, acting_org, member_id, credential_id, start_event, version)
			SELECT $7, $6, $2, $3, $4, $5, seq, $9 FROM started`,
			publishStarted, t.Actor.ID, t.Organization, t.Member, t.Actor.CredentialID, t.Site, t.ID,
			map[string]any{"version": t.Version, "parent": t.Parent}, t.Version)
		return err
	})
}

// ErrSettled is an attempt that has ended otherwise already, or that has no
// record.
var ErrSettled = errors.New("the attempt has no open record")

// AttemptLanded links the attempt id to sha, the commit it made. Saying it
// twice is no error.
func (a *Access) AttemptLanded(ctx context.Context, id uuid.UUID, sha string) error {
	return a.settle(ctx, `UPDATE publication SET commit_sha = $2, landed_at = coalesce(landed_at, clock_timestamp())
		WHERE id = $1 AND failed_at IS NULL AND (commit_sha IS NULL OR commit_sha = $2)`, id, sha)
}

// AttemptFailed ends the attempt id, which made no commit and can't make one
// any more. Saying it twice is no error.
func (a *Access) AttemptFailed(ctx context.Context, id uuid.UUID) error {
	return a.settle(ctx, `UPDATE publication SET failed_at = coalesce(failed_at, clock_timestamp())
		WHERE id = $1 AND landed_at IS NULL`, id)
}

func (a *Access) settle(ctx context.Context, sql string, args ...any) error {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	tag, err := a.db.Exec(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("recording how the attempt ended: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrSettled
	}
	return nil
}

// OpenAttempt is an attempt nobody knows the end of.
type OpenAttempt struct {
	ID uuid.UUID
	// Slugs are the address names its Site has or had, today's first.
	Slugs   []string
	Parent  string
	Started time.Time
}

// OpenAttempts lists the open attempts that started longer than age ago,
// oldest first.
func (a *Access) OpenAttempts(ctx context.Context, age time.Duration) ([]OpenAttempt, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	rows, _ := a.db.Query(ctx, `SELECT p.id,
			ARRAY(SELECT n.slug FROM site_slug n WHERE n.site_id = s.id ORDER BY n.slug <> s.slug, n.slug),
			coalesce(e.after_state->>'parent', ''), p.started_at
		FROM publication p JOIN site s ON s.id = p.site_id JOIN access_event e ON e.seq = p.start_event
		WHERE p.landed_at IS NULL AND p.failed_at IS NULL AND p.started_at < clock_timestamp() - $1::interval
		ORDER BY p.started_at, p.id`, age)
	open, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (OpenAttempt, error) {
		var o OpenAttempt
		err := row.Scan(&o.ID, &o.Slugs, &o.Parent, &o.Started)
		return o, err
	})
	if err != nil {
		return nil, fmt.Errorf("looking for open attempts: %w", err)
	}
	return open, nil
}

// AttemptState is how an attempt ended, if it did.
type AttemptState string

// The states of an attempt.
const (
	// Landed is one that made its commit.
	Landed AttemptState = "landed"
	// Failed is one that made none and never will.
	Failed AttemptState = "failed"
	// Open is one GitHub did not tell the end of.
	Open AttemptState = "open"
)

// Attempt is who tried to publish, and what came of it. It names nobody.
type Attempt struct {
	ID    uuid.UUID    `json:"publication"`
	State AttemptState `json:"state"`
	// Commit is the full sha, once landed.
	Commit       *string    `json:"commit,omitempty"`
	Person       uuid.UUID  `json:"person"`
	Organization uuid.UUID  `json:"organization"`
	Member       *uuid.UUID `json:"member,omitempty"`
	// Site is its address name today.
	Site    string    `json:"site"`
	Version string    `json:"version"`
	Started time.Time `json:"started"`
}

// ErrNoAttempt is a commit or an identifier without a record. Whoever made the
// commit is unknown.
var ErrNoAttempt = errors.New("no Publish has a record of it")

// FindAttempt returns the attempt with this identifier, or ErrNoAttempt.
func (a *Access) FindAttempt(ctx context.Context, id uuid.UUID) (Attempt, error) {
	return a.findAttempt(ctx, "p.id = $1", id)
}

// AttemptOf returns the attempt that made the commit sha, or ErrNoAttempt.
func (a *Access) AttemptOf(ctx context.Context, sha string) (Attempt, error) {
	return a.findAttempt(ctx, "p.commit_sha = $1 AND p.landed_at IS NOT NULL", sha)
}

func (a *Access) findAttempt(ctx context.Context, where string, arg any) (Attempt, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	rows, _ := a.db.Query(ctx, `SELECT p.id, CASE WHEN p.landed_at IS NOT NULL THEN 'landed' WHEN p.failed_at IS NOT NULL THEN 'failed' ELSE 'open' END,
			p.commit_sha, p.actor_id, p.acting_org, p.member_id, s.slug, p.version, p.started_at
		FROM publication p JOIN site s ON s.id = p.site_id WHERE `+where, arg)
	t, err := pgx.CollectExactlyOneRow(rows, func(row pgx.CollectableRow) (Attempt, error) {
		var t Attempt
		err := row.Scan(&t.ID, &t.State, &t.Commit, &t.Person, &t.Organization, &t.Member, &t.Site, &t.Version, &t.Started)
		t.Started = t.Started.UTC()
		return t, err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Attempt{}, ErrNoAttempt
	}
	if err != nil {
		return Attempt{}, fmt.Errorf("looking for the attempt: %w", err)
	}
	return t, nil
}
