package access

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// changeLock is the advisory lock that lets one change of access run at a
// time, so that what a change checked still holds when it is made.
const changeLock = 0x6564697479_02

// ErrUnknownOutcome is a change whose confirmation was lost on the way: it
// happened in full or not at all, and only looking tells which.
var ErrUnknownOutcome = errors.New("the database didn't confirm the change, so look whether it was made before trying again")

// change runs fn in a transaction, after every other change. All of it
// happens, or nothing does: nothing on any error but ErrUnknownOutcome.
func (a *Access) change(ctx context.Context, fn func(pgx.Tx) error) error {
	return a.transact(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", int64(changeLock)); err != nil {
			return err
		}
		return fn(tx)
	})
}

// transact is change for what changes nobody's access, and so waits for
// nothing.
func (a *Access) transact(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := a.db.Begin(ctx)
	if err != nil {
		return err
	}
	// After a commit it does nothing.
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	err = tx.Commit(ctx)
	// An ERROR is the database refusing, as a deferred constraint does. Any
	// other failure can come after it committed.
	var refused *pgconn.PgError
	if err == nil || errors.Is(err, pgx.ErrTxCommitRollback) || errors.As(err, &refused) && refused.SeverityUnlocalized == "ERROR" {
		return err
	}
	return fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
}

// The actions of events, one for each kind of change.
const (
	personCreated       = "person_created"
	organizationCreated = "organization_created"
	memberAdded         = "member_added"
	siteCreated         = "site_created"
	grantGiven          = "grant_given"

	grantChanged           = "grant_changed"
	grantRemoved           = "grant_removed"
	memberRemoved          = "member_removed"
	administratorAppointed = "administrator_appointed"
	administratorReplaced  = "administrator_replaced"
	organizationRecovered  = "organization_recovered"
	organizationPaused     = "organization_paused"
	organizationResumed    = "organization_resumed"
	sitePaused             = "site_paused"
	siteResumed            = "site_resumed"
	siteRenamed            = "site_renamed"
	personErased           = "person_erased"
)

// event is a line of history: what one change did. It identifies everyone and
// everything, and names nobody.
type event struct {
	action string
	// actor made the change, for organization.
	actor        uuid.UUID
	organization *uuid.UUID
	// affected is the Actor whose access changed, if any.
	affected *uuid.UUID
	site     *uuid.UUID
	// object is the row that changed, when nothing above is it.
	object        *uuid.UUID
	before, after map[string]any
	// reason is the Developer's.
	reason string
}

// recordDeveloper appends e, a change the Developer made.
func recordDeveloper(ctx context.Context, tx pgx.Tx, e event) error {
	state := func(m map[string]any) map[string]any {
		if m == nil {
			return map[string]any{}
		}
		return m
	}
	_, err := tx.Exec(ctx, `INSERT INTO access_event
		(action, actor_id, acting_org, affected, site_id, object_id, before_state, after_state, developer, reason)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, true, $9)`,
		e.action, e.actor, e.organization, e.affected, e.site, e.object, state(e.before), state(e.after), e.reason)
	return err
}

// checkReason refuses to change anything without a reason. History keeps it
// for good, so it can't hold an address.
func checkReason(reason string) error {
	if strings.TrimSpace(reason) == "" {
		return errors.New("a reason is required")
	}
	if strings.Contains(reason, "@") {
		return errors.New("the reason holds an @: history keeps no names or addresses")
	}
	return nil
}

// Account is a Person's account at an OpenID Connect provider. Issuer and
// Subject alone tell whose it is.
type Account struct {
	Issuer  string
	Subject string
	// Name is what the Person is called when they are first seen.
	Name string
}

// check refuses an account that nobody could sign in with. who says whose it
// is.
func (a Account) check(who string) error {
	if a.Issuer == "" || a.Subject == "" {
		return fmt.Errorf("the %s's account needs an issuer and a subject", who)
	}
	if strings.Contains(a.Subject, "@") {
		return fmt.Errorf("the %s's subject is an address, not the account's ID", who)
	}
	return nil
}

// ErrNoPerson is an account that is no Person's.
var ErrNoPerson = errors.New("no Person has this account")

// ErrNoSite is a name no Site has or ever had.
var ErrNoSite = errors.New("no Site has this address name")

// querier is the pool or a transaction.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// FindPerson returns the Person whose account it is, or ErrNoPerson.
func (a *Access) FindPerson(ctx context.Context, issuer, subject string) (uuid.UUID, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	id, _, err := findPerson(ctx, a.db, issuer, subject)
	return id, err
}

// findPerson also tells whether the Person is still one who can do anything:
// neither disabled nor erased.
func findPerson(ctx context.Context, db querier, issuer, subject string) (id uuid.UUID, active bool, err error) {
	err = db.QueryRow(ctx, `SELECT person.id, NOT disabled AND deleted_at IS NULL FROM identity_account
		JOIN person ON person.id = person_id JOIN actor ON actor.id = person_id
		WHERE issuer = $1 AND subject = $2`, issuer, subject).Scan(&id, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.UUID{}, false, ErrNoPerson
	}
	if err != nil {
		return uuid.UUID{}, false, fmt.Errorf("looking for the Person: %w", err)
	}
	return id, active, nil
}

// FindSite returns the Site that has slug as its address name, or had it
// before a rename, or ErrNoSite.
func (a *Access) FindSite(ctx context.Context, slug string) (uuid.UUID, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	return findSite(ctx, a.db, slug)
}

func findSite(ctx context.Context, db querier, slug string) (uuid.UUID, error) {
	var id uuid.UUID
	err := db.QueryRow(ctx, "SELECT site_id FROM site_slug WHERE slug = $1", slug).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.UUID{}, ErrNoSite
	}
	if err != nil {
		return uuid.UUID{}, fmt.Errorf("looking for the Site: %w", err)
	}
	return id, nil
}

// createPerson adds a Person with one account and no access.
func createPerson(ctx context.Context, tx pgx.Tx, account Account) (uuid.UUID, error) {
	id := uuid.New()
	if _, err := tx.Exec(ctx, "INSERT INTO actor(id, kind) VALUES ($1, 'person')", id); err != nil {
		return id, err
	}
	if _, err := tx.Exec(ctx, "INSERT INTO person(id, display_name) VALUES ($1, $2)", id, account.Name); err != nil {
		return id, err
	}
	_, err := tx.Exec(ctx, "INSERT INTO identity_account(id, issuer, subject, person_id) VALUES ($1, $2, $3, $4)",
		uuid.New(), account.Issuer, account.Subject, id)
	return id, err
}

// ensurePerson sets id to the account's Person, who is created, and recorded,
// if there is none. It refuses one who can't do anything any more.
func ensurePerson(ctx context.Context, tx pgx.Tx, id *uuid.UUID, who string, account Account, record func(event) error) error {
	found, active, err := findPerson(ctx, tx, account.Issuer, account.Subject)
	if err == nil && !active {
		return fmt.Errorf("the %s is disabled or erased", who)
	}
	if !errors.Is(err, ErrNoPerson) {
		*id = found
		return err
	}
	if strings.TrimSpace(account.Name) == "" || strings.Contains(account.Name, "@") {
		return fmt.Errorf("the %s is new to Edity and needs a name, which can't be an address", who)
	}
	if *id, err = createPerson(ctx, tx, account); err != nil {
		return err
	}
	return record(event{action: personCreated, affected: id})
}
