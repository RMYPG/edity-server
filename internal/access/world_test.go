package access_test

import (
	"cmp"
	"reflect"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/database"
	"github.com/RMYPG/edity-server/internal/fields"
	"github.com/RMYPG/edity-server/internal/postgrestest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// world is a database that a test fills with SQL, as the Developer's commands
// may, and the Access of the server on it.
type world struct {
	t *testing.T
	*access.Access
	db  *postgrestest.Database
	sql *pgx.Conn
	// giver is who gave every Grant. They have none.
	giver uuid.UUID
}

func newWorld(t *testing.T) *world {
	t.Helper()
	db := postgrestest.Migrated(t)
	w := &world{t: t, Access: open(t, db.URL(database.Runtime)), db: db, sql: db.Connect(t, database.Command)}
	w.giver = w.person()
	return w
}

// open returns the Access of the database at address.
func open(t *testing.T, address string) *access.Access {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return access.New(pool)
}

func (w *world) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.sql.Exec(w.t.Context(), sql, args...); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
}

func (w *world) person() uuid.UUID {
	w.t.Helper()
	id := uuid.New()
	w.exec("INSERT INTO actor(id, kind) VALUES ($1, 'person')", id)
	w.exec("INSERT INTO person(id, display_name) VALUES ($1, 'Someone')", id)
	return id
}

func (w *world) organization() uuid.UUID {
	w.t.Helper()
	id := uuid.New()
	w.exec("INSERT INTO organization(id, name) VALUES ($1, 'Some business')", id)
	return id
}

func (w *world) site(owner uuid.UUID) uuid.UUID {
	w.t.Helper()
	id := uuid.New()
	tx, err := w.sql.Begin(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	w.exec("INSERT INTO site(id, slug, owner_id) VALUES ($1, $2, $3)", id, id.String(), owner)
	w.exec("INSERT INTO site_slug(slug, site_id) VALUES ($1, $2)", id.String(), id)
	w.exec("INSERT INTO site_organization(organization_id, site_id, role) VALUES ($1, $2, 'owner')", owner, id)
	if err := tx.Commit(w.t.Context()); err != nil {
		w.t.Fatal(err)
	}
	return id
}

// collaborate makes organization a Collaborator on site, with limit as its cap.
func (w *world) collaborate(organization, site uuid.UUID, limit ...access.Action) {
	w.t.Helper()
	w.exec("INSERT INTO site_organization(organization_id, site_id, role) VALUES ($1, $2, 'collaborator')", organization, site)
	w.exec("INSERT INTO permission_cap(organization_id, site_id, permission) SELECT $1, $2, unnest($3::text[])", organization, site, limit)
}

func (w *world) member(organization, person uuid.UUID) uuid.UUID {
	w.t.Helper()
	id := uuid.New()
	w.exec("INSERT INTO member(organization_id, id, actor_id) VALUES ($1, $2, $3)", organization, id, person)
	return id
}

// Grants end at a time, or never.
var (
	never     *time.Time
	yesterday = new(time.Now().Add(-24 * time.Hour))
	tomorrow  = new(time.Now().Add(24 * time.Hour))
)

func (w *world) grant(organization, member, site uuid.UUID, ends *time.Time, permissions ...access.Action) uuid.UUID {
	w.t.Helper()
	id := uuid.New()
	w.exec(`INSERT INTO site_access(id, organization_id, site_id, member_id, given_by, given_at, ends_at)
		VALUES ($1, $2, $3, $4, $5, now() - interval '1 year', $6)`, id, organization, site, member, w.giver, ends)
	w.exec("INSERT INTO grant_permission(grant_id, permission) SELECT $1, unnest($2::text[])", id, permissions)
	return id
}

func (w *world) grantAll(organization, member uuid.UUID, ends *time.Time, permissions ...access.Action) uuid.UUID {
	w.t.Helper()
	id := uuid.New()
	w.exec(`INSERT INTO organization_access(id, organization_id, member_id, given_by, given_at, ends_at)
		VALUES ($1, $2, $3, $4, now() - interval '1 year', $5)`, id, organization, member, w.giver, ends)
	w.exec("INSERT INTO organization_grant_permission(grant_id, permission) SELECT $1, unnest($2::text[])", id, permissions)
	return id
}

// want fails the test unless the Person gets reason for each Action on the
// Site, or "" for a yes. It asks Sites and CheckAll too, which must agree.
func (w *world) want(person, site uuid.UUID, view, edit, publish access.Reason) {
	w.t.Helper()
	actor := access.Actor{ID: person}
	for action, want := range map[access.Action]access.Reason{access.View: view, access.Edit: edit, access.Publish: publish} {
		d, err := w.Check(w.t.Context(), actor, action, access.Site{ID: site})
		if err != nil {
			w.t.Fatal(err)
		}
		if d.Reason != want || d.Allowed != (want == "") || d.Allowed != (d.OrganizationID != nil) || d.Allowed != (d.MemberID != nil) {
			w.t.Errorf("%s: got %+v, want the reason %q", action, d, want)
		}
		sites, err := w.Sites(w.t.Context(), actor, action)
		if err != nil {
			w.t.Fatal(err)
		}
		i := slices.IndexFunc(sites, func(s access.SiteRef) bool { return s.ID == site })
		if (i >= 0) != d.Allowed || i >= 0 && sites[i].OrganizationID != *d.OrganizationID {
			w.t.Errorf("%s: Check says %+v and Sites %+v", action, d, sites)
		}
	}
	all, err := w.CheckAll(w.t.Context(), actor, site)
	if err != nil {
		w.t.Fatal(err)
	}
	var one access.Decisions
	for _, c := range []struct {
		decision *access.Decision
		action   access.Action
		target   access.Target
	}{
		{&one.View, access.View, access.Site{ID: site}},
		{&one.Edit, access.Edit, access.Site{ID: site}},
		{&one.Publish, access.Publish, access.Changes{Site: site, Kinds: []fields.Kind{fields.Field}}},
	} {
		if *c.decision, err = w.Check(w.t.Context(), actor, c.action, c.target); err != nil {
			w.t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(all, one) {
		w.t.Errorf("CheckAll says %+v, and Check %+v", all, one)
	}
}

// ordered returns two Organizations, the lowest identifier first.
func (w *world) ordered() (low, high uuid.UUID) {
	ids := []uuid.UUID{w.organization(), w.organization()}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return cmp.Compare(a.String(), b.String()) })
	return ids[0], ids[1]
}
