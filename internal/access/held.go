package access

import (
	"context"
	"fmt"
	"slices"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
)

// PersonAccess is everything a Person has. It names nobody, because the
// commands print it and logs outlive an erased Person.
type PersonAccess struct {
	Person uuid.UUID `json:"person"`
	// Sites are what they may do, as Check decides it: nothing they were given
	// counts here while it has no effect.
	Sites []SiteAccess `json:"sites"`
	// Limited are the Permissions they were given that the Owner's cap holds
	// back.
	Limited []LimitedAccess `json:"limited_by_owner,omitempty"`
	// Memberships are what they were given, Organization by Organization.
	Memberships []Membership `json:"memberships"`
}

// SiteAccess is what a Person may do on a Site through one Organization.
type SiteAccess struct {
	Site         string    `json:"site"`
	Organization uuid.UUID `json:"organization"`
	Permissions  []string  `json:"permissions"`
	Expired      []string  `json:"expired,omitempty"`
	// Paused stops all of them but view.
	Paused bool `json:"paused"`
}

// LimitedAccess is what a Collaborator's Person was given on a Site beyond the
// cap.
type LimitedAccess struct {
	Site         string    `json:"site"`
	Organization uuid.UUID `json:"organization"`
	Permissions  []string  `json:"permissions"`
}

// Membership is a Person's place in an Organization, with all their Grants.
type Membership struct {
	Organization uuid.UUID `json:"organization"`
	Member       uuid.UUID `json:"member"`
	Person       uuid.UUID `json:"person"`
	// Subjects are the IDs of their accounts, which the commands take. Only
	// Organizations gives them.
	Subjects []string `json:"subjects,omitempty"`
	// Active is false once they are disabled.
	Active bool        `json:"active"`
	Role   string      `json:"role"`
	Grants []HeldGrant `json:"grants" db:"-"`
}

// HeldGrant is a Grant as it was given, whatever effect it has.
type HeldGrant struct {
	ID uuid.UUID `json:"id"`
	// Site is the address name of the one it is for, or nil for all of the
	// Organization's.
	Site        *string    `json:"site,omitempty"`
	AllSites    bool       `json:"all_sites"`
	Permissions []string   `json:"permissions"`
	EndsAt      *time.Time `json:"ends_at"`
	Expired     bool       `json:"expired"`

	siteID               *uuid.UUID
	organization, member uuid.UUID
}

// OrganizationAccess is an Organization with its Sites and its people.
type OrganizationAccess struct {
	ID       uuid.UUID       `json:"id"`
	Name     string          `json:"name"`
	PausedAt *time.Time      `json:"paused_at"`
	ClosedAt *time.Time      `json:"closed_at,omitempty"`
	Sites    []Participation `json:"sites" db:"-"`
	Members  []Membership    `json:"members" db:"-"`
}

// Participation is an Organization's place on a Site.
type Participation struct {
	Site string `json:"site"`
	Role string `json:"role"`
	// Cap is the most a Collaborator's people may do, and nil for an Owner.
	Cap       []string   `json:"cap,omitempty"`
	EndsAt    *time.Time `json:"ends_at,omitempty"`
	PausedAt  *time.Time `json:"paused_at"`
	RetiredAt *time.Time `json:"retired_at,omitempty"`
}

// PersonAccess tells everything the account's Person has, or ErrNoPerson.
func (a *Access) PersonAccess(ctx context.Context, issuer, subject string) (held PersonAccess, err error) {
	err = a.look(ctx, func(ctx context.Context, tx pgx.Tx) error {
		person, _, err := findPerson(ctx, tx, issuer, subject)
		if err != nil {
			return err
		}
		held, err = readAccess(ctx, tx, person)
		return err
	})
	return held, err
}

// Organizations lists the Organization with this id, or all of them if it is
// nil, by name.
func (a *Access) Organizations(ctx context.Context, id *uuid.UUID) (all []OrganizationAccess, err error) {
	err = a.look(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, _ := tx.Query(ctx, `SELECT id, name, paused_at, closed_at FROM organization
			WHERE $1::uuid IS NULL OR id = $1 ORDER BY name, id`, id)
		if all, err = pgx.CollectRows(rows, pgx.RowToStructByPos[OrganizationAccess]); err != nil {
			return err
		}
		if id != nil && len(all) == 0 {
			return ErrNoOrganization
		}
		members, err := readMemberships(ctx, tx, nil, id)
		if err != nil {
			return err
		}
		for i := range all {
			rows, _ := tx.Query(ctx, `SELECT s.slug, p.role,
					CASE p.role WHEN 'collaborator' THEN ARRAY(SELECT permission FROM permission_cap c
						WHERE c.organization_id = p.organization_id AND c.site_id = p.site_id ORDER BY permission) END,
					p.ends_at, s.paused_at, s.retired_at
				FROM site_organization p JOIN site s ON s.id = p.site_id WHERE p.organization_id = $1 ORDER BY s.slug`, all[i].ID)
			if all[i].Sites, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Participation]); err != nil {
				return err
			}
			all[i].Members = []Membership{}
			for _, m := range members {
				if m.Organization == all[i].ID {
					all[i].Members = append(all[i].Members, m)
				}
			}
		}
		return nil
	})
	return all, err
}

// look runs fn on one state of the database, which it can't change.
func (a *Access) look(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	return pgx.BeginTxFunc(ctx, a.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly},
		func(tx pgx.Tx) error { return fn(ctx, tx) })
}

func readAccess(ctx context.Context, tx pgx.Tx, person uuid.UUID) (PersonAccess, error) {
	held := PersonAccess{Person: person, Sites: []SiteAccess{}}
	paths, err := readPaths(ctx, tx, person, nil)
	if err != nil {
		return held, err
	}
	for _, p := range paths {
		slices.Sort(p.live)
		slices.Sort(p.ended)
		held.Sites = append(held.Sites, SiteAccess{p.slug, p.organization, p.live, p.ended, p.paused})
	}
	rows, _ := tx.Query(ctx, `SELECT s.slug, g.organization_id, array_agg(DISTINCT permission ORDER BY permission)
		FROM (`+everyGrant+`) g
			CROSS JOIN unnest(g.permissions) AS permission
			JOIN member m ON m.organization_id = g.organization_id AND m.id = g.member_id
			JOIN site_organization p ON p.organization_id = g.organization_id AND p.site_id = coalesce(g.site_id, p.site_id)
			JOIN site s ON s.id = p.site_id
		WHERE m.actor_id = $1 AND p.role = 'collaborator' AND s.retired_at IS NULL
			AND (g.ends_at IS NULL OR g.ends_at > statement_timestamp())
			AND NOT EXISTS (SELECT FROM permission_cap c
				WHERE c.organization_id = p.organization_id AND c.site_id = p.site_id AND c.permission = permission.permission)
		GROUP BY s.slug, g.organization_id ORDER BY s.slug, g.organization_id`, person)
	if held.Limited, err = pgx.CollectRows(rows, pgx.RowToStructByPos[LimitedAccess]); err != nil {
		return held, fmt.Errorf("reading what the Owners limit: %w", err)
	}
	held.Memberships, err = readMemberships(ctx, tx, &person, nil)
	// A log that kept one next to the Person's identifier would still tell who
	// an erased Person was.
	for i := range held.Memberships {
		held.Memberships[i].Subjects = nil
	}
	return held, err
}

// everyGrant is each Grant with its Permissions, on one Site or, where site_id
// is null, on all.
const everyGrant = `
	SELECT id, organization_id, member_id, site_id, ends_at,
		ARRAY(SELECT permission FROM grant_permission WHERE grant_id = site_access.id ORDER BY permission) AS permissions
	FROM site_access
	UNION ALL
	SELECT id, organization_id, member_id, NULL, ends_at,
		ARRAY(SELECT permission FROM organization_grant_permission WHERE grant_id = organization_access.id ORDER BY permission)
	FROM organization_access`

// readMemberships lists the Members who are person, or anyone if it is nil, in
// organization, or in any if it is nil.
func readMemberships(ctx context.Context, tx pgx.Tx, person, organization *uuid.UUID) ([]Membership, error) {
	rows, _ := tx.Query(ctx, `SELECT m.organization_id, m.id, m.actor_id,
			ARRAY(SELECT subject FROM identity_account WHERE person_id = m.actor_id ORDER BY subject),
			NOT a.disabled AND p.deleted_at IS NULL AND p.id IS NOT NULL, m.role
		FROM member m JOIN actor a ON a.id = m.actor_id LEFT JOIN person p ON p.id = a.id
		WHERE ($1::uuid IS NULL OR m.actor_id = $1) AND ($2::uuid IS NULL OR m.organization_id = $2)
		ORDER BY m.organization_id, m.id`, person, organization)
	members, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Membership])
	if err != nil {
		return nil, fmt.Errorf("reading the Members: %w", err)
	}
	rows, _ = tx.Query(ctx, `SELECT g.id, s.slug, g.site_id IS NULL, g.permissions, g.ends_at,
			coalesce(g.ends_at <= statement_timestamp(), false), g.site_id, g.organization_id, g.member_id
		FROM (`+everyGrant+`) g
			JOIN member m ON m.organization_id = g.organization_id AND m.id = g.member_id
			LEFT JOIN site s ON s.id = g.site_id
		WHERE ($1::uuid IS NULL OR m.actor_id = $1) AND ($2::uuid IS NULL OR m.organization_id = $2)
		ORDER BY s.slug NULLS FIRST, g.id`, person, organization)
	grants, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (HeldGrant, error) {
		var g HeldGrant
		err := row.Scan(&g.ID, &g.Site, &g.AllSites, &g.Permissions, &g.EndsAt, &g.Expired, &g.siteID, &g.organization, &g.member)
		return g, err
	})
	if err != nil {
		return nil, fmt.Errorf("reading the Grants: %w", err)
	}
	for i := range members {
		members[i].Grants = []HeldGrant{}
		for _, g := range grants {
			if g.organization == members[i].Organization && g.member == members[i].Member {
				members[i].Grants = append(members[i].Grants, g)
			}
		}
	}
	return members, nil
}
