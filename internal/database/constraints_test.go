package database_test

import (
	"errors"
	"testing"

	"github.com/RMYPG/edity-server/internal/database"
	"github.com/RMYPG/edity-server/internal/postgrestest"
	"github.com/jackc/pgx/v5/pgconn"
)

// Two Organizations, each with a Person as its Member and a Site of its own:
// 1 is the shop and 2 the agency, which also collaborates on the shop's Site.
// The shop's Site was called "old" before.
const world = `
INSERT INTO organization(id, name) VALUES (u(1), 'Shop'), (u(2), 'Agency');
INSERT INTO actor(id, kind) VALUES (u(11), 'person'), (u(12), 'person');
INSERT INTO person(id, display_name) VALUES (u(11), 'Ana'), (u(12), 'Luis');
INSERT INTO identity_account(id, issuer, subject, person_id) VALUES (u(21), 'https://issuer.example', 'ana', u(11));
INSERT INTO member(organization_id, id, actor_id) VALUES (u(1), u(31), u(11)), (u(2), u(32), u(12));
INSERT INTO site(id, slug, owner_id) VALUES (u(41), 'shop', u(1)), (u(42), 'agency', u(2));
INSERT INTO site_slug(slug, site_id) VALUES ('shop', u(41)), ('old', u(41)), ('agency', u(42));
INSERT INTO site_organization(organization_id, site_id, role) VALUES
	(u(1), u(41), 'owner'), (u(2), u(42), 'owner'), (u(2), u(41), 'collaborator');
INSERT INTO site_access(id, organization_id, site_id, member_id, given_by) VALUES (u(51), u(1), u(41), u(31), u(11));
`

func TestTheDatabaseRefuses(t *testing.T) {
	db := postgrestest.Migrated(t)
	exec(t, db.Connect(t, database.Owner), `CREATE FUNCTION u(n int) RETURNS uuid LANGUAGE sql IMMUTABLE
		AS $$ SELECT ('00000000-0000-4000-9000-' || lpad(n::text, 12, '0'))::uuid $$`)
	conn := db.Connect(t, database.Command)
	exec(t, conn, world)

	for name, c := range map[string]struct{ sql, constraint string }{
		"a Site without an Owner": {
			`INSERT INTO site(id, slug, owner_id) VALUES (u(43), 'new', u(1)); INSERT INTO site_slug VALUES ('new', u(43))`,
			"site_owner_id_id_owner_role_fkey"},
		"a Collaborator named as the Owner": {
			`UPDATE site SET owner_id = u(2) WHERE id = u(41)`, "site_owner_id_id_owner_role_fkey"},
		"a second Owner": {
			`INSERT INTO site_organization(organization_id, site_id, role) VALUES (u(1), u(42), 'owner')`, "one_owner"},
		"an Owner until a date": {
			`UPDATE site_organization SET ends_at = now() WHERE site_id = u(42)`, "site_organization_check"},
		"a cap on an Owner": {
			`INSERT INTO permission_cap(organization_id, site_id, permission) VALUES (u(1), u(41), 'view')`,
			"permission_cap_organization_id_site_id_role_fkey"},
		"a Grant to another Organization's Member": {
			`INSERT INTO site_access(id, organization_id, site_id, member_id, given_by) VALUES (u(52), u(1), u(41), u(32), u(11))`,
			"site_access_organization_id_member_id_fkey"},
		"a Grant on a Site the Organization has no part in": {
			`INSERT INTO site_access(id, organization_id, site_id, member_id, given_by) VALUES (u(52), u(1), u(42), u(31), u(11))`,
			"site_access_organization_id_site_id_fkey"},
		"a Grant on all Sites to another Organization's Member": {
			`INSERT INTO organization_access(id, organization_id, member_id, given_by) VALUES (u(52), u(1), u(32), u(11))`,
			"organization_access_organization_id_member_id_fkey"},
		"a Grant that ends before it is given": {
			`INSERT INTO site_access(id, organization_id, site_id, member_id, given_by, ends_at) VALUES (u(52), u(1), u(41), u(31), u(11), '2020-01-01')`,
			"site_access_check"},
		"a Grant of an unknown Permission": {
			`INSERT INTO grant_permission VALUES (u(51), 'merge')`, "grant_permission_permission_fkey"},
		"another Site's name": {
			`UPDATE site SET slug = 'agency' WHERE id = u(41)`, "site_slug_key"},
		"another Site's old name": {
			`INSERT INTO site_slug VALUES ('old', u(42))`, "site_slug_pkey"},
		"renaming a Site to another's old name": {
			`UPDATE site SET slug = 'old' WHERE id = u(42)`, "site_slug_id_fkey"},
		"an unknown kind of Actor": {
			`INSERT INTO actor(id, kind) VALUES (u(13), 'robot')`, "actor_kind_fkey"},
		"a Person whose Actor is the system": {
			`INSERT INTO person(id, display_name) VALUES ('00000000-0000-4000-8000-000000000001', 'System')`, "person_id_kind_fkey"},
		"an email address as a name": {
			`UPDATE person SET display_name = 'ana@example.com' WHERE id = u(11)`, "person_display_name_check"},
		"a Person without a name who wasn't erased": {
			`UPDATE person SET display_name = NULL WHERE id = u(11)`, "person_check"},
		"one account for two Persons": {
			`INSERT INTO identity_account(id, issuer, subject, person_id) VALUES (u(22), 'https://issuer.example', 'ana', u(12))`,
			"identity_account_issuer_subject_key"},
		"a Person who is a Member twice": {
			`INSERT INTO member(organization_id, id, actor_id) VALUES (u(1), u(33), u(11))`, "member_organization_id_actor_id_key"},
		"a change by the Developer without a reason": {
			`INSERT INTO access_event(action, actor_id, before_state, after_state, developer, reason) VALUES ('x', u(11), '{}', '{}', true, ' ')`,
			"access_event_check"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := conn.Exec(t.Context(), c.sql)

			var refused *pgconn.PgError
			if !errors.As(err, &refused) || refused.ConstraintName != c.constraint {
				t.Errorf("got %v, want the constraint %s to refuse it", err, c.constraint)
			}
		})
	}
}
