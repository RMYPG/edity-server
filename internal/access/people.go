package access

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"uuid"

	"github.com/jackc/pgx/v5"
)

const administrator = "administrator"

// RemoveMember takes someone out of an Organization, with everything they were
// given there. What they have in others stays. It refuses to remove the last
// Administrator.
func (a *Access) RemoveMember(ctx context.Context, o Order, organization uuid.UUID, person Account) (Done, error) {
	return a.carryOut(ctx, o, errors.Join(checkOrganization(organization), person.check("Person")), func(w *work) error {
		m, err := w.membership(ctx, organization, person)
		if err != nil {
			return err
		}
		if err := w.leave(ctx, m); err != nil {
			return err
		}
		return w.showAccess(ctx, m.Person)
	})
}

// Erase leaves nothing of a Person but their identifier, which keeps their
// past actions: no name, no account and no membership. Whoever signs in with
// that account later is someone new to Edity, without access.
//
// It refuses while an Organization would be left without an Administrator.
func (a *Access) Erase(ctx context.Context, o Order, person Account) (Done, error) {
	return a.carryOut(ctx, o, person.check("Person"), func(w *work) error {
		id, _, err := findPerson(ctx, w.tx, person.Issuer, person.Subject)
		if err != nil {
			return err
		}
		if id == w.developer {
			return errors.New("this is the Developer making the change, who the history needs for the next one")
		}
		memberships, err := readMemberships(ctx, w.tx, &id, nil)
		if err != nil {
			return err
		}
		// Every Organization that needs another Administrator is named at once.
		var refused error
		for _, m := range memberships {
			refused = errors.Join(refused, w.leave(ctx, m))
		}
		if refused != nil {
			return refused
		}
		if _, err := w.tx.Exec(ctx, "DELETE FROM identity_account WHERE person_id = $1", id); err != nil {
			return err
		}
		// The epoch ends the sessions they have.
		if _, err := w.tx.Exec(ctx, `UPDATE person SET display_name = NULL, deleted_at = clock_timestamp(),
			session_epoch = session_epoch + 1 WHERE id = $1`, id); err != nil {
			return err
		}
		if _, err := w.tx.Exec(ctx, "UPDATE actor SET disabled = true WHERE id = $1", id); err != nil {
			return err
		}
		if err := w.record(ctx, event{action: personErased, affected: &id}); err != nil {
			return err
		}
		return w.showAccess(ctx, id)
	})
}

// Appoint makes someone an Administrator of an Organization, a Member or not.
// It gives them no Permission on its Sites. They are created if they are new to
// Edity.
func (a *Access) Appoint(ctx context.Context, o Order, organization uuid.UUID, person Account) (Done, error) {
	return a.carryOut(ctx, o, errors.Join(checkOrganization(organization), person.check("Administrator")), func(w *work) error {
		if err := w.openOrganization(ctx, organization); err != nil {
			return err
		}
		id, _, err := w.appoint(ctx, organization, person)
		if err != nil {
			return err
		}
		return w.showAccess(ctx, id)
	})
}

// Recover gives an Administrator to an Organization that has none left who can
// act, because they were disabled or erased. Those stay as Members, so that
// enabling one again doesn't bring back an Administrator who was replaced. It
// is refused while there is one, whom Appoint and RemoveMember replace.
func (a *Access) Recover(ctx context.Context, o Order, organization uuid.UUID, person Account) (Done, error) {
	return a.carryOut(ctx, o, errors.Join(checkOrganization(organization), person.check("Administrator")), func(w *work) error {
		if err := w.openOrganization(ctx, organization); err != nil {
			return err
		}
		left, err := w.administrators(ctx, organization)
		if err != nil {
			return err
		}
		if len(left) > 0 {
			return errors.New("this Organization has an Administrator: to replace them, appoint another and then remove them")
		}
		id, member, err := w.appoint(ctx, organization, person)
		if err != nil {
			return err
		}
		members, err := readMemberships(ctx, w.tx, nil, &organization)
		if err != nil {
			return err
		}
		for _, m := range members {
			if m.Role != administrator || m.Person == id {
				continue
			}
			if err := w.setRole(ctx, m, administratorReplaced, "member"); err != nil {
				return err
			}
		}
		if err := w.record(ctx, event{action: organizationRecovered, organization: &organization, affected: &id, object: &member}); err != nil {
			return err
		}
		return w.showAccess(ctx, id)
	})
}

func (w *work) appoint(ctx context.Context, organization uuid.UUID, account Account) (person, member uuid.UUID, err error) {
	record := func(e event) error { return w.record(ctx, e) }
	if err := ensurePerson(ctx, w.tx, &person, "Administrator", account, record); err != nil {
		return person, member, err
	}
	member, role, err := w.member(ctx, organization, person)
	if errors.Is(err, ErrNoMember) {
		member, err = w.join(ctx, organization, person, administrator)
		return person, member, err
	}
	if err == nil && role == administrator {
		err = errors.New("they are already an Administrator of this Organization")
	}
	if err != nil {
		return person, member, err
	}
	return person, member, w.setRole(ctx, Membership{Organization: organization, Member: member, Person: person, Role: role},
		administratorAppointed, administrator)
}

// member returns someone's place in an Organization, or ErrNoMember.
func (w *work) member(ctx context.Context, organization, person uuid.UUID) (id uuid.UUID, role string, err error) {
	err = w.tx.QueryRow(ctx, "SELECT id, role FROM member WHERE organization_id = $1 AND actor_id = $2", organization, person).Scan(&id, &role)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNoMember
	}
	return id, role, err
}

// membership is member for an account, with the Grants. The Person can be
// disabled and the Organization closed, since removing access always works.
func (w *work) membership(ctx context.Context, organization uuid.UUID, account Account) (Membership, error) {
	if _, err := w.organization(ctx, organization); err != nil {
		return Membership{}, err
	}
	person, _, err := findPerson(ctx, w.tx, account.Issuer, account.Subject)
	if err != nil {
		return Membership{}, err
	}
	found, err := readMemberships(ctx, w.tx, &person, &organization)
	if err != nil {
		return Membership{}, err
	}
	if len(found) == 0 {
		return Membership{}, ErrNoMember
	}
	return found[0], nil
}

// join makes person a Member.
func (w *work) join(ctx context.Context, organization, person uuid.UUID, role string) (uuid.UUID, error) {
	id := uuid.New()
	if _, err := w.tx.Exec(ctx, "INSERT INTO member(organization_id, id, actor_id, role) VALUES ($1, $2, $3, $4)",
		organization, id, person, role); err != nil {
		return id, err
	}
	return id, w.record(ctx, event{
		action: memberAdded, organization: &organization, affected: &person, object: &id,
		after: map[string]any{"role": role},
	})
}

// setRole changes m's role, as action.
func (w *work) setRole(ctx context.Context, m Membership, action, role string) error {
	if _, err := w.tx.Exec(ctx, "UPDATE member SET role = $3 WHERE organization_id = $1 AND id = $2", m.Organization, m.Member, role); err != nil {
		return err
	}
	return w.record(ctx, event{
		action: action, organization: &m.Organization, affected: &m.Person, object: &m.Member,
		before: map[string]any{"role": m.Role}, after: map[string]any{"role": role},
	})
}

// leave removes m and every Grant it holds, unless m is the last Administrator
// of an open Organization.
func (w *work) leave(ctx context.Context, m Membership) error {
	closed, err := w.organization(ctx, m.Organization)
	if err != nil {
		return err
	}
	left, err := w.administrators(ctx, m.Organization)
	if err != nil {
		return err
	}
	if !closed && slices.Equal(left, []uuid.UUID{m.Person}) {
		return fmt.Errorf("the Organization %s: %w", m.Organization, ErrLastAdministrator)
	}
	for _, g := range m.Grants {
		if err := w.reduce(ctx, m, g, nil); err != nil {
			return err
		}
	}
	if _, err := w.tx.Exec(ctx, "DELETE FROM member WHERE organization_id = $1 AND id = $2", m.Organization, m.Member); err != nil {
		return err
	}
	return w.record(ctx, event{
		action: memberRemoved, organization: &m.Organization, affected: &m.Person, object: &m.Member,
		before: map[string]any{"role": m.Role},
	})
}

// administrators lists who can manage an Organization: only enabled People who
// weren't erased. No other change runs until this one ends, so the answer holds.
func (w *work) administrators(ctx context.Context, organization uuid.UUID) ([]uuid.UUID, error) {
	rows, _ := w.tx.Query(ctx, `SELECT m.actor_id FROM member m JOIN actor a ON a.id = m.actor_id JOIN person p ON p.id = a.id
		WHERE m.organization_id = $1 AND m.role = 'administrator' AND NOT a.disabled AND p.deleted_at IS NULL`, organization)
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}
