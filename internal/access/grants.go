package access

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
)

// Scope is where Permissions are given or removed: some Sites, by address
// name, or all of an Organization's, the ones to come included.
type Scope struct {
	Sites    []string
	AllSites bool
}

func (s Scope) check() error {
	if (len(s.Sites) > 0) == s.AllSites {
		return errors.New("say either which Sites or all of them")
	}
	return nil
}

func checkPermissions(permissions []Action) error {
	var errs []error
	for _, p := range permissions {
		if !p.known() {
			errs = append(errs, fmt.Errorf("%q is not a Permission", p))
		}
	}
	return errors.Join(errs...)
}

// Giving is Permissions to give to a Person of an Organization.
type Giving struct {
	Organization uuid.UUID
	// Person joins the Organization if they are not a Member, and is created
	// if they are new to Edity.
	Person Account
	Scope
	Permissions []Action
	// EndsAt is when they end, or nil for never.
	EndsAt *time.Time
}

// Give gives Permissions, as a Grant for each Site or one for all of them.
// They add to those the Person has. A Collaborator's can go beyond the Owner's
// cap, and then have no effect until it allows them.
func (a *Access) Give(ctx context.Context, o Order, g Giving) (Done, error) {
	invalid := errors.Join(checkOrganization(g.Organization), g.Person.check("Person"), g.check(), checkPermissions(g.Permissions))
	if len(g.Permissions) == 0 {
		invalid = errors.Join(invalid, errors.New("there are no Permissions to give"))
	}
	return a.carryOut(ctx, o, invalid, func(w *work) error {
		if err := w.openOrganization(ctx, g.Organization); err != nil {
			return err
		}
		if g.EndsAt != nil {
			var ahead bool
			if err := w.tx.QueryRow(ctx, "SELECT $1::timestamptz > clock_timestamp()", g.EndsAt).Scan(&ahead); err != nil {
				return err
			}
			if !ahead {
				return fmt.Errorf("the end date, %s, has passed", g.EndsAt.Format(time.RFC3339))
			}
		}
		sites, err := w.sites(ctx, g.Sites)
		if err != nil {
			return err
		}
		for _, site := range sites {
			if err := w.takesPart(ctx, g.Organization, site); err != nil {
				return err
			}
		}
		var person uuid.UUID
		record := func(e event) error { return w.record(ctx, e) }
		if err := ensurePerson(ctx, w.tx, &person, "Person", g.Person, record); err != nil {
			return err
		}
		member, _, err := w.member(ctx, g.Organization, person)
		if errors.Is(err, ErrNoMember) {
			member, err = w.join(ctx, g.Organization, person, "member")
		}
		if err != nil {
			return err
		}
		give := func(site *uuid.UUID) error {
			made := grant{
				organization: g.Organization, member: member, site: site, givenBy: w.developer,
				permissions: g.Permissions, endsAt: g.EndsAt,
			}
			id, err := made.give(ctx, w.tx)
			if err != nil {
				return err
			}
			return w.record(ctx, event{
				action: grantGiven, organization: &g.Organization, affected: &person, site: site, object: &id,
				after: map[string]any{"permissions": made.permissions, "all_sites": site == nil, "ends_at": g.EndsAt},
			})
		}
		if g.AllSites {
			if err := give(nil); err != nil {
				return err
			}
		}
		for _, site := range sites {
			if err := give(&site.id); err != nil {
				return err
			}
		}
		return w.showAccess(ctx, person)
	})
}

// Taking is Permissions to take from a Member.
type Taking struct {
	Organization uuid.UUID
	Person       Account
	// Scope takes them from every Grant the Member has there. All Sites are
	// the Grants on all Sites, and not those on single ones.
	Scope
	// Grant takes them from this Grant alone, instead of a Scope.
	Grant *uuid.UUID
	// Permissions are the ones to take, unless Everything is.
	Permissions []Action
	Everything  bool
}

func (t Taking) check() error {
	errs := []error{checkOrganization(t.Organization), t.Person.check("Person"), checkPermissions(t.Permissions)}
	if t.Grant == nil {
		errs = append(errs, t.Scope.check())
	} else if len(t.Sites) > 0 || t.AllSites {
		errs = append(errs, errors.New("say either which Grant or which Sites"))
	}
	if (len(t.Permissions) > 0) == t.Everything {
		errs = append(errs, errors.New("say either which Permissions to take or all of them"))
	}
	return errors.Join(errs...)
}

// Take takes Permissions back. A Grant left with none goes away. It is refused
// where there is nothing to take, so that a mistake doesn't pass for a removal.
// The Person stays a Member.
func (a *Access) Take(ctx context.Context, o Order, t Taking) (Done, error) {
	return a.carryOut(ctx, o, t.check(), func(w *work) error {
		m, err := w.membership(ctx, t.Organization, t.Person)
		if err != nil {
			return err
		}
		sites, err := w.sites(ctx, t.Sites)
		if err != nil {
			return err
		}
		if t.Grant != nil {
			err = w.take(ctx, m, t, "in this Grant", func(g HeldGrant) bool { return g.ID == *t.Grant })
		}
		if t.AllSites {
			err = w.take(ctx, m, t, "on all Sites", func(g HeldGrant) bool { return g.AllSites })
		}
		for _, site := range sites {
			err = errors.Join(err, w.take(ctx, m, t, "on "+site.name, func(g HeldGrant) bool {
				return g.siteID != nil && *g.siteID == site.id
			}))
		}
		if err != nil {
			return err
		}
		return w.showAccess(ctx, m.Person)
	})
}

// take takes t's Permissions from the Grants of m that from accepts. where
// says which those are.
func (w *work) take(ctx context.Context, m Membership, t Taking, where string, from func(HeldGrant) bool) error {
	took := false
	for _, g := range m.Grants {
		if !from(g) {
			continue
		}
		left := slices.DeleteFunc(slices.Clone(g.Permissions), func(p string) bool {
			return t.Everything || slices.Contains(t.Permissions, Action(p))
		})
		if len(left) == len(g.Permissions) && !t.Everything {
			continue
		}
		took = true
		if err := w.reduce(ctx, m, g, left); err != nil {
			return err
		}
	}
	if !took {
		return fmt.Errorf("they were given nothing %s that this would take", where)
	}
	return nil
}

// reduce leaves g with the Permissions in left, or removes it if there are
// none.
func (w *work) reduce(ctx context.Context, m Membership, g HeldGrant, left []string) error {
	state := func(permissions []string) map[string]any {
		return map[string]any{"permissions": permissions, "all_sites": g.AllSites, "ends_at": g.EndsAt}
	}
	e := event{
		action: grantRemoved, organization: &m.Organization, affected: &m.Person, site: g.siteID, object: &g.ID,
		before: state(g.Permissions),
	}
	change, args := "DELETE FROM site_access WHERE id = $1", []any{g.ID}
	if g.AllSites {
		change = "DELETE FROM organization_access WHERE id = $1"
	}
	if len(left) > 0 {
		e.action, e.after = grantChanged, state(left)
		change, args = "DELETE FROM grant_permission WHERE grant_id = $1 AND permission <> ALL($2)", []any{g.ID, left}
		if g.AllSites {
			change = "DELETE FROM organization_grant_permission WHERE grant_id = $1 AND permission <> ALL($2)"
		}
	}
	if _, err := w.tx.Exec(ctx, change, args...); err != nil {
		return err
	}
	return w.record(ctx, e)
}

// namedSite is a Site and the name the Developer called it by.
type namedSite struct {
	id   uuid.UUID
	name string
}

// sites finds each Site by a name it has or had, once.
func (w *work) sites(ctx context.Context, names []string) (found []namedSite, err error) {
	for _, name := range names {
		id, err := findSite(ctx, w.tx, name)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", name, err)
		}
		if !slices.ContainsFunc(found, func(s namedSite) bool { return s.id == id }) {
			found = append(found, namedSite{id, name})
		}
	}
	return found, nil
}

// takesPart refuses a Site that organization has no place on, or that is
// retired: a Grant there would do nothing.
func (w *work) takesPart(ctx context.Context, organization uuid.UUID, site namedSite) error {
	var retired bool
	err := w.tx.QueryRow(ctx, `SELECT retired_at IS NOT NULL FROM site_organization JOIN site ON site.id = site_id
		WHERE organization_id = $1 AND site_id = $2`, organization, site.id).Scan(&retired)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%q: the Organization takes no part in this Site", site.name)
	}
	if err == nil && retired {
		return fmt.Errorf("%q: this Site is retired", site.name)
	}
	return err
}
