package access_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/database"
	"github.com/RMYPG/edity-server/internal/postgrestest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const issuer = "https://issuer.example"

func shop() access.Setup {
	return access.Setup{
		Developer:     access.Account{Issuer: issuer, Subject: "dev", Name: "Dev"},
		Administrator: access.Account{Issuer: issuer, Subject: "ana", Name: "Ana"},
		Organization:  "Ana's shop",
		Site:          "shop",
		Permissions:   []access.Action{publish, view, edit},
		Reason:        "their first Site",
	}
}

// commands returns the Access of the Developer's commands on an empty,
// migrated database, and a connection to look at it.
func commands(t *testing.T) (*access.Access, *pgx.Conn) {
	t.Helper()
	db := postgrestest.Migrated(t)
	return open(t, db.URL(database.Command)), db.Connect(t, database.Command)
}

// contents lists the rows a change of access can add, table by table.
func contents(t *testing.T, conn *pgx.Conn) (rows []string) {
	t.Helper()
	for _, table := range []string{
		"actor", "person", "identity_account", "organization", "member", "site", "site_slug", "site_organization",
		"site_access", "grant_permission", "organization_access", "organization_grant_permission", "access_event",
	} {
		found, err := conn.Query(t.Context(), "SELECT '"+table+" ' || to_jsonb(r)::text FROM "+table+" r")
		if err != nil {
			t.Fatal(err)
		}
		lines, err := pgx.CollectRows(found, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(lines)
		rows = append(rows, lines...)
	}
	return rows
}

func TestSetUpGivesAWorkingSite(t *testing.T) {
	a, _ := commands(t)

	made, err := a.SetUp(t.Context(), shop())
	if err != nil {
		t.Fatal(err)
	}

	ana, err := a.FindPerson(t.Context(), issuer, "ana")
	if err != nil || ana != made.AdministratorID {
		t.Errorf("Ana is %v, %v, want %v", ana, err, made.AdministratorID)
	}
	site, err := a.FindSite(t.Context(), "shop")
	if err != nil || site != made.SiteID {
		t.Errorf("the Site is %v, %v, want %v", site, err, made.SiteID)
	}
	d, err := a.Check(t.Context(), access.Actor{ID: ana}, publish, access.Site{ID: site})
	if err != nil || !d.Allowed || *d.OrganizationID != made.OrganizationID || *d.MemberID != made.MemberID {
		t.Errorf("may Ana publish: got %+v, %v, want a yes for %v", d, err, made.OrganizationID)
	}
	// Doing it gives the Developer nothing.
	d, err = a.Check(t.Context(), access.Actor{ID: made.DeveloperID}, view, access.Site{ID: site})
	if err != nil || d.Reason != none {
		t.Errorf("may the Developer view: got %+v, %v, want no_access", d, err)
	}
}

func TestSetUpRecordsEachChangeWithTheReasonAndNoNames(t *testing.T) {
	a, conn := commands(t)
	made, err := a.SetUp(t.Context(), shop())
	if err != nil {
		t.Fatal(err)
	}

	rows, err := conn.Query(t.Context(), `SELECT concat_ws(' ', action, acting_org, affected, site_id, object_id, after_state) FROM access_event
		WHERE developer AND actor_id = $1 AND reason = 'their first Site' AND before_state = '{}' ORDER BY seq`, made.DeveloperID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	dev, ana, org, site := made.DeveloperID.String(), made.AdministratorID.String(), made.OrganizationID.String(), made.SiteID.String()
	want := []string{
		"person_created " + dev + " {}",
		"person_created " + ana + " {}",
		"organization_created " + org + " {}",
		"member_added " + org + " " + ana + " " + made.MemberID.String() + ` {"role": "administrator"}`,
		"site_created " + org + " " + site + " {}",
		"grant_given " + org + " " + ana + " " + site + " " + made.GrantID.String() +
			` {"ends_at": null, "all_sites": false, "permissions": ["edit", "publish", "view"]}`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("got the events\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, row := range contents(t, conn) {
		if strings.HasPrefix(row, "access_event") && strings.Contains(row, "Ana") {
			t.Errorf("history names someone: %s", row)
		}
	}
}

func TestSetUpReusesThePersonsItFinds(t *testing.T) {
	a, _ := commands(t)
	first, err := a.SetUp(t.Context(), shop())
	if err != nil {
		t.Fatal(err)
	}

	// The Developer has a business too, and is known by account alone.
	own := shop()
	own.Developer.Name, own.Administrator = "", access.Account{Issuer: issuer, Subject: "dev"}
	own.Site = "studio"
	second, err := a.SetUp(t.Context(), own)

	if err != nil || second.DeveloperID != first.DeveloperID || second.AdministratorID != first.DeveloperID {
		t.Errorf("got %+v, %v, want the Developer %v twice", second, err, first.DeveloperID)
	}
}

func TestSetUpForAllSites(t *testing.T) {
	a, conn := commands(t)
	s := shop()
	s.AllSites = true
	made, err := a.SetUp(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}

	var grants int
	if err := conn.QueryRow(t.Context(), "SELECT count(*) FROM organization_access WHERE id = $1", made.GrantID).Scan(&grants); err != nil || grants != 1 {
		t.Errorf("found %d Grants on all Sites, %v, want 1", grants, err)
	}
	if d, err := a.Check(t.Context(), access.Actor{ID: made.AdministratorID}, edit, access.Site{ID: made.SiteID}); err != nil || !d.Allowed {
		t.Errorf("may they edit: got %+v, %v, want a yes", d, err)
	}
}

func TestSetUpWithoutPermissionsGivesNoGrant(t *testing.T) {
	a, _ := commands(t)
	s := shop()
	s.Permissions = nil
	made, err := a.SetUp(t.Context(), s)
	if err != nil || made.GrantID != nil {
		t.Fatalf("got %+v, %v, want no Grant", made, err)
	}
	if d, err := a.Check(t.Context(), access.Actor{ID: made.AdministratorID}, view, access.Site{ID: made.SiteID}); err != nil || d.Reason != none {
		t.Errorf("may an Administrator without a Grant view: got %+v, %v, want no_access", d, err)
	}
}

func TestSetUpCreatesNothingWhenItIsRefused(t *testing.T) {
	a, conn := commands(t)
	if _, err := a.SetUp(t.Context(), shop()); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(t.Context(), `INSERT INTO site_slug(slug, site_id) SELECT 'before', id FROM site;
		INSERT INTO actor(id, kind, disabled) VALUES ('00000000-0000-4000-9000-000000000001', 'person', true);
		INSERT INTO person(id, display_name) VALUES ('00000000-0000-4000-9000-000000000001', 'Eva');
		INSERT INTO identity_account(id, issuer, subject, person_id)
			VALUES (gen_random_uuid(), '`+issuer+`', 'eva', '00000000-0000-4000-9000-000000000001')`); err != nil {
		t.Fatal(err)
	}
	before := contents(t, conn)

	for name, c := range map[string]struct {
		change func(*access.Setup)
		want   string
	}{
		"no reason":               {func(s *access.Setup) { s.Reason = " " }, "a reason is required"},
		"an address as a reason":  {func(s *access.Setup) { s.Reason = "asked by ana@example.com" }, "the reason holds an @"},
		"no Developer":            {func(s *access.Setup) { s.Developer.Subject = "" }, "the Developer's account needs"},
		"an address as a subject": {func(s *access.Setup) { s.Administrator.Subject = "ana@example.com" }, "the Administrator's subject is an address"},
		"no Organization":         {func(s *access.Setup) { s.Organization = " " }, "the Organization needs a name"},
		"a Site name with spaces": {func(s *access.Setup) { s.Site = "New shop" }, `"New shop" is not lowercase`},
		"an unknown Permission":   {func(s *access.Setup) { s.Permissions = []access.Action{view, "merge"} }, `"merge" is not a Permission`},
		// These get as far as the database, after the new Persons.
		"a Site name in use":       {func(s *access.Setup) { s.Site = "shop" }, access.ErrNameTaken.Error()},
		"a Site name used before":  {func(s *access.Setup) { s.Site = "before" }, access.ErrNameTaken.Error()},
		"an unnamed Administrator": {func(s *access.Setup) { s.Administrator.Name = "" }, "the Administrator is new to Edity and needs a name"},
		"an address as a name":     {func(s *access.Setup) { s.Administrator.Name = "luis@example.com" }, "can't be an address"},
		"a disabled Administrator": {func(s *access.Setup) { s.Administrator.Subject = "eva" }, "the Administrator is disabled"},
	} {
		s := shop()
		s.Developer = access.Account{Issuer: issuer, Subject: "dev2", Name: "Dev Two"}
		s.Administrator = access.Account{Issuer: issuer, Subject: "luis", Name: "Luis"}
		s.Site = "bakery"
		c.change(&s)

		made, err := a.SetUp(t.Context(), s)

		if err == nil || !strings.Contains(err.Error(), c.want) || made != (access.SetupResult{}) {
			t.Errorf("%s: got %+v, %v, want %q", name, made, err, c.want)
		}
		if after := contents(t, conn); !slices.Equal(after, before) {
			t.Fatalf("%s: it left\n%s", name, strings.Join(after, "\n"))
		}
	}
}

// lossy is a connection that breaks when the answer to COMMIT arrives.
type lossy struct {
	net.Conn
	committing atomic.Bool
}

func (c *lossy) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("commit")) {
		c.committing.Store(true)
	}
	return c.Conn.Write(b)
}

func (c *lossy) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if err == nil && c.committing.Load() {
		return 0, net.ErrClosed
	}
	return n, err
}

// openLossy is open on a connection that never brings the answer to COMMIT.
func openLossy(t *testing.T, address string) *access.Access {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(address)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := new(net.Dialer).DialContext(ctx, network, address)
		return &lossy{Conn: conn}, err
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return access.New(pool)
}

func TestSetUpNeverSaysNothingHappenedWhenItCanNotKnow(t *testing.T) {
	db := postgrestest.Migrated(t)

	_, err := openLossy(t, db.URL(database.Command)).SetUp(t.Context(), shop())

	if !errors.Is(err, access.ErrUnknownOutcome) || strings.Contains(err.Error(), "nothing was set up") {
		t.Errorf("got %v, want ErrUnknownOutcome alone", err)
	}
	if _, err := open(t, db.URL(database.Command)).FindSite(t.Context(), "shop"); err != nil {
		t.Errorf("the Site was set up all the same, and looking for it gives %v", err)
	}
}

func TestSetUpsAtTheSameTimeCanNotShareAName(t *testing.T) {
	a, _ := commands(t)
	errs := make(chan error)
	const runs = 4
	for range runs {
		go func() {
			_, err := a.SetUp(t.Context(), shop())
			errs <- err
		}()
	}
	worked := 0
	for range runs {
		if err := <-errs; err == nil {
			worked++
		} else if !errors.Is(err, access.ErrNameTaken) {
			t.Error(err)
		}
	}
	if worked != 1 {
		t.Errorf("%d of them worked, want 1", worked)
	}
}

func TestASiteIsFoundByTheNamesItHad(t *testing.T) {
	w := newWorld(t)
	site := w.site(w.organization())
	w.exec("INSERT INTO site_slug(slug, site_id) VALUES ('renamed', $1)", site)
	w.exec("UPDATE site SET slug = 'renamed' WHERE id = $1", site)

	for _, name := range []string{"renamed", site.String()} {
		if got, err := w.FindSite(t.Context(), name); err != nil || got != site {
			t.Errorf("%s: got %v, %v, want %v", name, got, err, site)
		}
	}
	if _, err := w.FindSite(t.Context(), "other"); !errors.Is(err, access.ErrNoSite) {
		t.Errorf("got %v, want ErrNoSite", err)
	}
	if _, err := w.FindPerson(t.Context(), issuer, "nobody"); !errors.Is(err, access.ErrNoPerson) {
		t.Errorf("got %v, want ErrNoPerson", err)
	}
}
