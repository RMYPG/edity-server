package access

import (
	"context"
	"errors"
	"fmt"
	"uuid"

	"github.com/jackc/pgx/v5"
)

// Order is who makes a change with the Developer's commands, and why.
type Order struct {
	// Developer is a Person already: SetUp creates them.
	Developer Account
	// Reason is kept in the history.
	Reason string
}

// Done is what a command did.
type Done struct {
	// Changes are the events it left, in order.
	Changes []Change `json:"changes"`
	// Access is what the Person it was about has now, if it was about one.
	Access *PersonAccess `json:"access,omitempty"`
}

// Change is one event, without its details.
type Change struct {
	Action       string     `json:"action"`
	Organization *uuid.UUID `json:"organization,omitempty"`
	Person       *uuid.UUID `json:"person,omitempty"`
	Site         *uuid.UUID `json:"site,omitempty"`
	// Object is the Member or the Grant.
	Object *uuid.UUID `json:"object,omitempty"`
}

var (
	// ErrNoOrganization is an identifier no Organization has.
	ErrNoOrganization = errors.New("no Organization has this ID")
	// ErrNoMember is a Person who doesn't belong to the Organization.
	ErrNoMember = errors.New("they are not a Member of this Organization")
	// ErrLastAdministrator is a change that would leave an Organization with
	// nobody to manage it.
	ErrLastAdministrator = errors.New("they are its last Administrator, so appoint another first")
)

// work is an Order being carried out, in one transaction.
type work struct {
	tx        pgx.Tx
	developer uuid.UUID
	reason    string
	done      Done
}

// carryOut does all of fn for o, or nothing. invalid is what is wrong with the
// command before anything is asked of the database.
func (a *Access) carryOut(ctx context.Context, o Order, invalid error, fn func(*work) error) (Done, error) {
	if err := errors.Join(checkReason(o.Reason), o.Developer.check("Developer"), invalid); err != nil {
		return Done{}, err
	}
	var w work
	err := a.change(ctx, func(tx pgx.Tx) error {
		developer, active, err := findPerson(ctx, tx, o.Developer.Issuer, o.Developer.Subject)
		if err != nil {
			return fmt.Errorf("the Developer: %w", err)
		}
		if !active {
			return errors.New("the Developer is disabled")
		}
		w = work{tx: tx, developer: developer, reason: o.Reason, done: Done{Changes: []Change{}}}
		return fn(&w)
	})
	if errors.Is(err, ErrUnknownOutcome) {
		return Done{}, err
	}
	if err != nil {
		return Done{}, fmt.Errorf("nothing was changed: %w", err)
	}
	return w.done, nil
}

// record appends e to the history, and to what the command answers.
func (w *work) record(ctx context.Context, e event) error {
	e.actor, e.reason = w.developer, w.reason
	w.done.Changes = append(w.done.Changes, Change{e.action, e.organization, e.affected, e.site, e.object})
	return recordDeveloper(ctx, w.tx, e)
}

// showAccess answers with what person has after the changes. It reads before
// they are committed, so that a made change never fails for want of an answer.
func (w *work) showAccess(ctx context.Context, person uuid.UUID) error {
	held, err := readAccess(ctx, w.tx, person)
	w.done.Access = &held
	return err
}

// checkOrganization refuses the identifier of none.
func checkOrganization(id uuid.UUID) error {
	if id == uuid.Nil() {
		return errors.New("the Organization's ID is required")
	}
	return nil
}

// organization fails unless id is an Organization's. closed tells whether it
// is over, when nobody can join it or be given anything.
func (w *work) organization(ctx context.Context, id uuid.UUID) (closed bool, err error) {
	err = w.tx.QueryRow(ctx, "SELECT closed_at IS NOT NULL FROM organization WHERE id = $1", id).Scan(&closed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNoOrganization
	}
	return closed, err
}

func (w *work) openOrganization(ctx context.Context, id uuid.UUID) error {
	closed, err := w.organization(ctx, id)
	if err == nil && closed {
		return errors.New("this Organization is closed")
	}
	return err
}
