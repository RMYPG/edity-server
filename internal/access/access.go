// Package access decides what an Actor may do on a Site, from Edity's own
// database, and changes who may do what. Everything else asks it: nothing
// outside this package reads Members, Grants or caps.
//
// The terms are in the glossary, and the rules in the spec, both in
// RMYPG/edity.
package access

import (
	"context"
	"fmt"
	"slices"
	"time"
	"uuid"

	"github.com/RMYPG/edity-server/internal/fields"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// answerTimeout is how long the database may take to answer a question. Past
// it, the answer is no.
const answerTimeout = 5 * time.Second

// Access answers from the database behind it, which it reads afresh each time.
type Access struct {
	db      *pgxpool.Pool
	timeout time.Duration
}

// New returns the Access of the database behind db. It connects when first
// asked.
func New(db *pgxpool.Pool) *Access { return &Access{db: db, timeout: answerTimeout} }

// Actor is who asks to do something.
type Actor struct {
	// ID is the Actor's, and a Person's is the same.
	ID uuid.UUID
	// CredentialID is the access token the Actor uses, if any. No credential is
	// understood yet, so an Actor with one is refused.
	CredentialID *uuid.UUID
}

// Action is something an Actor does on a Site. Each needs the Permission of
// the same name.
type Action string

// The Actions this server knows. It refuses any other, even one the database
// has a Permission for, since a newer server gave that one its meaning.
const (
	View    Action = "view"
	Edit    Action = "edit"
	Publish Action = "publish"
)

func (a Action) known() bool { return a == View || a == Edit || a == Publish }

// pausable tells whether a pause stops the Action. Only viewing goes on.
func (a Action) pausable() bool { return a != View }

// Target is what an Action is done on: a Site or Changes.
type Target interface{ accessTarget() }

// Site is a whole Site, by its identifier.
type Site struct{ ID uuid.UUID }

// Changes are validated Changes to the content of a Site. They need, besides
// the Action's own Permission, that of each kind of Field they touch.
type Changes struct {
	Site uuid.UUID
	// Kinds are what the Changes touch, with every kind inside a List's Items.
	Kinds []fields.Kind
}

func (Site) accessTarget()    {}
func (Changes) accessTarget() {}

// needs lists what an Actor must hold, all through one Organization, to do
// action on target. It returns false for anything this server doesn't
// understand.
func needs(action Action, target Target) (site uuid.UUID, permissions []Action, ok bool) {
	ok = action.known()
	permissions = []Action{action}
	switch target := target.(type) {
	case Site:
		return target.ID, permissions, ok
	case Changes:
		for _, kind := range target.Kinds {
			switch kind {
			case fields.Field, fields.List:
				permissions = append(permissions, Edit)
			default:
				ok = false
			}
		}
		return target.Site, permissions, ok && len(target.Kinds) > 0
	default:
		return uuid.UUID{}, nil, false
	}
}

// Reason is why an Actor was refused, as the API's refusals carry it.
type Reason string

// The Reasons, first the one that is given when several apply.
const (
	// Paused is a pause that is all that stops the Actor.
	Paused Reason = "paused"
	// PermissionDenied is an Actor with access to the Site, but not for this.
	PermissionDenied Reason = "permission_denied"
	// Expired is access that ended on its date.
	Expired Reason = "expired"
	// NoAccess is none at all: removed, never given, or the Site or the
	// Organization is closed.
	NoAccess Reason = "no_access"
)

// Decision is the answer to whether an Actor may do an Action. Its zero value
// is no.
type Decision struct {
	Allowed bool
	// Reason is why not, and empty when Allowed.
	Reason Reason
	// OrganizationID is the Organization the Actor does it for, and MemberID
	// the Actor's place in it. Nil unless Allowed.
	OrganizationID *uuid.UUID
	MemberID       *uuid.UUID
}

// SiteRef is a Site an Actor may do something on.
type SiteRef struct {
	ID uuid.UUID
	// Slug is the Site's address name today.
	Slug string
	// OrganizationID is the Organization the Actor does it for.
	OrganizationID uuid.UUID
}

// Check tells whether actor may do action on target, and for which
// Organization. With several, it is the one with the lowest identifier.
//
// With an error the database gave no answer. The Decision is then a no without
// a Reason, to be reported as a failure of the server, not as a refusal.
func (a *Access) Check(ctx context.Context, actor Actor, action Action, target Target) (Decision, error) {
	site, permissions, understood := needs(action, target)
	if actor.CredentialID != nil {
		return Decision{Reason: NoAccess}, nil
	}
	paths, err := a.paths(ctx, actor, &site)
	if err != nil {
		return Decision{}, err
	}
	return decide(paths, action, permissions, understood), nil
}

// Sites lists the Sites actor may do action on, by address name, with the same
// answer Check gives for each. An error means what it means for Check.
func (a *Access) Sites(ctx context.Context, actor Actor, action Action) ([]SiteRef, error) {
	if actor.CredentialID != nil {
		return nil, nil
	}
	paths, err := a.paths(ctx, actor, nil)
	if err != nil {
		return nil, err
	}
	var sites []SiteRef
	for len(paths) > 0 {
		site := paths[0].site
		n := slices.IndexFunc(paths, func(p path) bool { return p.site != site })
		if n < 0 {
			n = len(paths)
		}
		if d := decide(paths[:n], action, []Action{action}, action.known()); d.Allowed {
			sites = append(sites, SiteRef{ID: site, Slug: paths[0].slug, OrganizationID: *d.OrganizationID})
		}
		paths = paths[n:]
	}
	return sites, nil
}

// path is one way an Actor reaches a Site: as a Member of one Organization
// that takes part in it. Its Grants there are already added up and cut to the
// cap.
type path struct {
	organization, member, site uuid.UUID
	slug                       string
	// paused is a pause of the Site, of its Owner or of this Organization.
	paused bool
	// live are the Permissions held now, and ended those whose date passed.
	live, ended []string
}

// allows tells whether everything in permissions is held now through p.
func (p path) allows(permissions []Action) bool {
	return !slices.ContainsFunc(permissions, func(a Action) bool { return !slices.Contains(p.live, string(a)) })
}

// decide answers from every path of one Actor to one Site, in the order of
// their Organizations. No path adds to another.
func decide(paths []path, action Action, permissions []Action, understood bool) Decision {
	reason := NoAccess
	var paused, live bool
	for _, p := range paths {
		if understood && p.allows(permissions) {
			if !p.paused || !action.pausable() {
				return Decision{Allowed: true, OrganizationID: &p.organization, MemberID: &p.member}
			}
			paused = true
		}
		live = live || len(p.live) > 0
		if len(p.ended) > 0 {
			reason = Expired
		}
	}
	switch {
	case paused:
		reason = Paused
	case live:
		reason = PermissionDenied
	}
	return Decision{Reason: reason}
}

// pathsQuery reads every path of the Actor $1 to the Site $2, or to every Site
// if it is null, that has a Permission, held now or ended. Only a live Person
// has any, and only through an open Organization to a Site that is open and
// whose Owner is. No other kind of Actor has a row in person, which the
// database sees to. Statements rather than transactions have the time here, so
// that a long one can't stretch a Grant.
const pathsQuery = `
WITH path AS (
	SELECT m.organization_id, m.id AS member_id, s.id AS site_id, s.slug, p.role,
		s.paused_at IS NOT NULL OR owner.paused_at IS NOT NULL OR o.paused_at IS NOT NULL AS paused,
		p.ends_at IS NULL OR p.ends_at > statement_timestamp() AS live
	FROM actor a
	JOIN person ON person.id = a.id AND person.deleted_at IS NULL
	JOIN member m ON m.actor_id = a.id
	JOIN organization o ON o.id = m.organization_id AND o.closed_at IS NULL
	JOIN site_organization p ON p.organization_id = o.id
	JOIN site s ON s.id = p.site_id AND s.retired_at IS NULL
	JOIN organization owner ON owner.id = s.owner_id AND owner.closed_at IS NULL
	WHERE a.id = $1 AND NOT a.disabled AND ($2::uuid IS NULL OR s.id = $2)
), given AS (
	SELECT path.*, permission, ends_at FROM path
		JOIN site_access USING (organization_id, site_id, member_id)
		JOIN grant_permission ON grant_id = site_access.id
	UNION ALL
	SELECT path.*, permission, ends_at FROM path
		JOIN organization_access USING (organization_id, member_id)
		JOIN organization_grant_permission ON grant_id = organization_access.id
), held AS (
	SELECT organization_id, member_id, site_id, slug, paused, permission,
		bool_or(live AND (ends_at IS NULL OR ends_at > statement_timestamp())) AS live
	FROM given
	WHERE role = 'owner' OR EXISTS (SELECT FROM permission_cap c
		WHERE c.organization_id = given.organization_id AND c.site_id = given.site_id AND c.permission = given.permission)
	GROUP BY organization_id, member_id, site_id, slug, paused, permission
)
SELECT organization_id, member_id, site_id, slug, paused,
	coalesce(array_agg(permission) FILTER (WHERE live), '{}'),
	coalesce(array_agg(permission) FILTER (WHERE NOT live), '{}')
FROM held
GROUP BY organization_id, member_id, site_id, slug, paused
ORDER BY slug, site_id, organization_id, member_id`

func (a *Access) paths(ctx context.Context, actor Actor, site *uuid.UUID) ([]path, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	return readPaths(ctx, a.db, actor.ID, site)
}

func readPaths(ctx context.Context, db querier, actor uuid.UUID, site *uuid.UUID) ([]path, error) {
	// Query's own error comes back from CollectRows.
	rows, _ := db.Query(ctx, pathsQuery, actor, site)
	paths, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (path, error) {
		var p path
		err := row.Scan(&p.organization, &p.member, &p.site, &p.slug, &p.paused, &p.live, &p.ended)
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("the database gave no answer about access: %w", err)
	}
	return paths, nil
}
