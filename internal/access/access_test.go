package access_test

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/database"
	"github.com/RMYPG/edity-server/internal/fields"
	"github.com/RMYPG/edity-server/internal/postgrestest"
)

const (
	yes = access.Reason("")

	view    = access.View
	edit    = access.Edit
	publish = access.Publish

	paused  = access.Paused
	denied  = access.PermissionDenied
	expired = access.Expired
	none    = access.NoAccess
)

func TestGrantsAddUp(t *testing.T) {
	for name, c := range map[string]struct {
		// give gives m Grants on site.
		give                func(w *world, org, m, site uuid.UUID)
		view, edit, publish access.Reason
	}{
		"none":        {func(*world, uuid.UUID, uuid.UUID, uuid.UUID) {}, none, none, none},
		"one Site":    {func(w *world, o, m, s uuid.UUID) { w.grant(o, m, s, never, view, edit) }, yes, yes, denied},
		"all Sites":   {func(w *world, o, m, s uuid.UUID) { w.grantAll(o, m, never, view, edit) }, yes, yes, denied},
		"another one": {func(w *world, o, m, s uuid.UUID) { w.grant(o, m, w.site(o), never, view, edit, publish) }, none, none, none},
		"any combination": {func(w *world, o, m, s uuid.UUID) { w.grant(o, m, s, never, publish) },
			denied, denied, yes},
		"two on one Site": {func(w *world, o, m, s uuid.UUID) {
			w.grant(o, m, s, never, view)
			w.grant(o, m, s, never, edit)
		}, yes, yes, denied},
		"one Site and all Sites": {func(w *world, o, m, s uuid.UUID) {
			w.grant(o, m, s, never, publish)
			w.grantAll(o, m, never, view, edit)
		}, yes, yes, yes},
		"until tomorrow": {func(w *world, o, m, s uuid.UUID) { w.grant(o, m, s, tomorrow, view, edit, publish) }, yes, yes, yes},
		"until yesterday": {func(w *world, o, m, s uuid.UUID) { w.grant(o, m, s, yesterday, view, edit, publish) },
			expired, expired, expired},
		"all Sites until yesterday": {func(w *world, o, m, s uuid.UUID) { w.grantAll(o, m, yesterday, view, edit) },
			expired, expired, expired},
		// They still have access, only not for this.
		"publishing until yesterday": {func(w *world, o, m, s uuid.UUID) {
			w.grantAll(o, m, never, view, edit)
			w.grantAll(o, m, yesterday, publish)
		}, yes, yes, denied},
		"the same, ended and lasting": {func(w *world, o, m, s uuid.UUID) {
			w.grant(o, m, s, yesterday, view)
			w.grantAll(o, m, never, view)
		}, yes, denied, denied},
		"a Grant without Permissions": {func(w *world, o, m, s uuid.UUID) { w.grant(o, m, s, never) }, none, none, none},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			owner, ana := w.organization(), w.person()
			site := w.site(owner)
			c.give(w, owner, w.member(owner, ana), site)

			w.want(ana, site, c.view, c.edit, c.publish)
		})
	}
}

func TestACapIsTheMostACollaboratorsPeopleMayDo(t *testing.T) {
	for name, c := range map[string]struct {
		limit               []access.Action
		ends                *time.Time
		view, edit, publish access.Reason
	}{
		"a cap":           {[]access.Action{view, edit}, never, yes, yes, denied},
		"an empty cap":    {nil, never, none, none, none},
		"until tomorrow":  {[]access.Action{view, edit, publish}, tomorrow, yes, yes, yes},
		"until yesterday": {[]access.Action{view, edit, publish}, yesterday, expired, expired, expired},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			agency, luis, carmen := w.organization(), w.person(), w.person()
			site := w.site(w.organization())
			w.collaborate(agency, site, c.limit...)
			w.exec("UPDATE site_organization SET ends_at = $1 WHERE organization_id = $2", c.ends, agency)
			w.grant(agency, w.member(agency, luis), site, never, view, edit, publish)
			w.grantAll(agency, w.member(agency, carmen), never, view, edit, publish)
			own := w.site(agency)

			w.want(luis, site, c.view, c.edit, c.publish)
			w.want(carmen, site, c.view, c.edit, c.publish)
			// An Owner has no cap.
			w.want(carmen, own, yes, yes, yes)
		})
	}
}

func TestACapIsForOneCollaboratorOnOneSite(t *testing.T) {
	w := newWorld(t)
	agency, other, luis := w.organization(), w.organization(), w.person()
	capped, free := w.site(w.organization()), w.site(w.organization())
	w.collaborate(agency, capped, view)
	w.collaborate(agency, free, view, edit, publish)
	w.collaborate(other, capped, view, edit, publish)
	w.grantAll(agency, w.member(agency, luis), never, view, edit, publish)

	w.want(luis, capped, yes, denied, denied)
	w.want(luis, free, yes, yes, yes)
}

func TestACapDoesNotGive(t *testing.T) {
	w := newWorld(t)
	agency, luis := w.organization(), w.person()
	site := w.site(w.organization())
	w.collaborate(agency, site, view, edit, publish)
	w.grantAll(agency, w.member(agency, luis), never, view)

	w.want(luis, site, yes, denied, denied)
}

func TestRightsOfTwoOrganizationsAreNeverCombined(t *testing.T) {
	w := newWorld(t)
	shop, agency, ana := w.organization(), w.organization(), w.person()
	site := w.site(shop)
	w.collaborate(agency, site, view, edit, publish)
	// Publishing text takes both, and each Organization gives one.
	w.grant(shop, w.member(shop, ana), site, never, view, edit)
	inAgency := w.member(agency, ana)
	w.grant(agency, inAgency, site, never, publish)
	change := access.Changes{Site: site, Kinds: []fields.Kind{fields.Field}}

	d, err := w.Check(t.Context(), access.Actor{ID: ana}, publish, change)
	if err != nil || d.Allowed || d.Reason != denied {
		t.Errorf("got %+v, %v, want permission_denied", d, err)
	}

	w.grantAll(agency, inAgency, never, edit)
	d, err = w.Check(t.Context(), access.Actor{ID: ana}, publish, change)
	if err != nil || !d.Allowed || *d.OrganizationID != agency || *d.MemberID != inAgency {
		t.Errorf("got %+v, %v, want a yes for the agency %v and its Member %v", d, err, agency, inAgency)
	}
}

func TestTheAnswerNamesTheOrganizationThatApplied(t *testing.T) {
	w := newWorld(t)
	low, high := w.ordered()
	ana := w.person()
	site := w.site(high)
	w.collaborate(low, site, view, edit)
	w.grantAll(low, w.member(low, ana), never, view, edit, publish)
	w.grantAll(high, w.member(high, ana), never, view, publish)

	for action, want := range map[access.Action]uuid.UUID{
		view:    low, // Both qualify.
		edit:    low,
		publish: high, // The cap stops the other.
	} {
		d, err := w.Check(t.Context(), access.Actor{ID: ana}, action, access.Site{ID: site})
		if err != nil || !d.Allowed || *d.OrganizationID != want {
			t.Errorf("%s: got %+v, %v, want a yes for %v", action, d, err, want)
		}
	}
	w.want(ana, site, yes, yes, yes)

	// What one Organization's pause stops, the other still allows.
	w.exec("UPDATE organization SET paused_at = now() WHERE id = $1", low)
	w.want(ana, site, yes, paused, yes)
}

func TestWhatWorkingForOneOrganizationAllowsIsNothingOnTheSitesOfAnother(t *testing.T) {
	w := newWorld(t)
	shop, bakery, ana := w.organization(), w.organization(), w.person()
	shopSite, bakerySite := w.site(shop), w.site(bakery)
	w.grantAll(shop, w.member(shop, ana), never, view, edit, publish)
	w.member(bakery, ana)

	w.want(ana, shopSite, yes, yes, yes)
	w.want(ana, bakerySite, none, none, none)
}

func TestANewSiteIsCoveredByGrantsOnAllSites(t *testing.T) {
	w := newWorld(t)
	shop, ana, luis := w.organization(), w.person(), w.person()
	w.grantAll(shop, w.member(shop, ana), never, view, edit)
	w.grant(shop, w.member(shop, luis), w.site(shop), never, view, edit)
	count := func() (n int) {
		if err := w.sql.QueryRow(t.Context(), "SELECT (SELECT count(*) FROM site_access) + (SELECT count(*) FROM organization_access)").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()

	site := w.site(shop)

	w.want(ana, site, yes, yes, denied)
	w.want(luis, site, none, none, none)
	if after := count(); after != before {
		t.Errorf("there are %d Grants, and were %d before the Site", after, before)
	}
}

func TestPausesStopEditingAndPublishingOnly(t *testing.T) {
	for name, c := range map[string]struct {
		pause string
		// For the Owner's Member and for the Collaborator's, who may both do
		// everything.
		owner, collaborator access.Reason
	}{
		"the Site":         {"UPDATE site SET paused_at = now() WHERE id = $1 AND $2::uuid <> $3", paused, paused},
		"the Owner":        {"UPDATE organization SET paused_at = now() WHERE id = $2 AND $1::uuid <> $3", paused, paused},
		"the Collaborator": {"UPDATE organization SET paused_at = now() WHERE id = $3 AND $1::uuid <> $2", yes, paused},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			shop, agency, ana, luis, carmen := w.organization(), w.organization(), w.person(), w.person(), w.person()
			site := w.site(shop)
			w.collaborate(agency, site, view, edit, publish)
			w.grantAll(shop, w.member(shop, ana), never, view, edit, publish)
			w.grantAll(agency, w.member(agency, luis), never, view, edit, publish)
			w.grant(shop, w.member(shop, carmen), site, never, view)

			w.exec(c.pause, site, shop, agency)

			w.want(ana, site, yes, c.owner, c.owner)
			w.want(luis, site, yes, c.collaborator, c.collaborator)
			// The pause is not all that stops her.
			w.want(carmen, site, yes, denied, denied)

			w.exec("UPDATE site SET paused_at = NULL")
			w.exec("UPDATE organization SET paused_at = NULL")
			w.want(ana, site, yes, yes, yes)
			w.want(luis, site, yes, yes, yes)
		})
	}
}

func TestNobodyHasAccessToWhatIsClosed(t *testing.T) {
	for name, c := range map[string]struct {
		close               string
		owner, collaborator access.Reason
	}{
		"the Site is retired":        {"UPDATE site SET retired_at = now() WHERE id = $1 AND $2::uuid <> $3", none, none},
		"the Owner is closed":        {"UPDATE organization SET closed_at = now() WHERE id = $2 AND $1::uuid <> $3", none, none},
		"the Collaborator is closed": {"UPDATE organization SET closed_at = now() WHERE id = $3 AND $1::uuid <> $2", yes, none},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			shop, agency, ana, luis := w.organization(), w.organization(), w.person(), w.person()
			site := w.site(shop)
			w.collaborate(agency, site, view, edit, publish)
			w.grantAll(shop, w.member(shop, ana), never, view, edit, publish)
			w.grantAll(agency, w.member(agency, luis), never, view, edit, publish)

			w.exec(c.close, site, shop, agency)

			w.want(ana, site, c.owner, c.owner, c.owner)
			w.want(luis, site, c.collaborator, c.collaborator, c.collaborator)
		})
	}
}

// allowed is a world with a Person who may do everything on a Site.
func allowed(t *testing.T) (w *world, person, site uuid.UUID) {
	t.Helper()
	w = newWorld(t)
	shop := w.organization()
	person, site = w.person(), w.site(shop)
	w.grantAll(shop, w.member(shop, person), never, view, edit, publish)
	w.want(person, site, yes, yes, yes)
	return w, person, site
}

func TestSomeoneWhoIsNoLongerThereIsRefused(t *testing.T) {
	for name, change := range map[string]string{
		"disabled": "UPDATE actor SET disabled = true WHERE id = $1",
		"erased":   "UPDATE person SET display_name = NULL, deleted_at = now() WHERE id = $1",
		"removed":  "DELETE FROM member WHERE actor_id = $1",
	} {
		t.Run(name, func(t *testing.T) {
			w, ana, site := allowed(t)
			w.exec(change, ana)
			w.want(ana, site, none, none, none)
		})
	}
}

func TestWhatTheServerDoesNotKnowIsRefused(t *testing.T) {
	w, ana, site := allowed(t)
	shop := w.organization()
	robot, system := uuid.New(), uuid.MustParse("00000000-0000-4000-8000-000000000001")
	// A newer server's tables, with rows this one doesn't know the meaning of.
	tables, err := os.ReadFile("../database/testdata/tables.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, later, ok := strings.Cut(string(tables), "-- 2. Invitations")
	if !ok {
		t.Fatal("tables.sql has not its later blocks")
	}
	if _, err := w.db.Connect(t, database.Owner).Exec(t.Context(), "-- "+later); err != nil {
		t.Fatal(err)
	}
	var inShop uuid.UUID
	if err := w.sql.QueryRow(t.Context(), "SELECT id FROM member WHERE actor_id = $1", ana).Scan(&inShop); err != nil {
		t.Fatal(err)
	}
	w.exec("INSERT INTO organization_grant_permission SELECT id, 'merge' FROM organization_access")
	w.exec("INSERT INTO actor(id, kind) VALUES ($1, 'automation')", robot)
	robotSite := w.site(shop)
	w.grantAll(shop, w.member(shop, robot), never, view, edit, publish)
	w.grantAll(shop, w.member(shop, system), never, view, edit, publish)

	person, credential := access.Actor{ID: ana}, uuid.New()
	for name, c := range map[string]struct {
		actor  access.Actor
		action access.Action
		target access.Target
		want   access.Reason
	}{
		"a Permission of a newer server": {person, "merge", access.Site{ID: site}, denied},
		"no Permission":                  {person, "", access.Site{ID: site}, denied},
		"an automation":                  {access.Actor{ID: robot}, view, access.Site{ID: robotSite}, none},
		"the system":                     {access.Actor{ID: system}, view, access.Site{ID: robotSite}, none},
		"nobody":                         {access.Actor{}, view, access.Site{ID: site}, none},
		"an Actor with a credential":     {access.Actor{ID: ana, CredentialID: &credential}, view, access.Site{ID: site}, none},
		"no target":                      {person, view, nil, none},
		"an unknown Site":                {person, view, access.Site{ID: uuid.New()}, none},
		"no Changes":                     {person, publish, access.Changes{Site: site}, denied},
		"a Change to what can't be edited": {person, publish,
			access.Changes{Site: site, Kinds: []fields.Kind{fields.Field, fields.NotEditable}}, denied},
		"a Change to a new kind of Field": {person, publish,
			access.Changes{Site: site, Kinds: []fields.Kind{fields.List, fields.List + 1}}, denied},
	} {
		d, err := w.Check(t.Context(), c.actor, c.action, c.target)
		if err != nil || d.Allowed || d.Reason != c.want || d.OrganizationID != nil {
			t.Errorf("%s: got %+v, %v, want %s", name, d, err, c.want)
		}
	}
	for name, c := range map[string]struct {
		actor  access.Actor
		action access.Action
	}{
		"a Permission of a newer server": {person, "merge"},
		"an automation":                  {access.Actor{ID: robot}, view},
		"an Actor with a credential":     {access.Actor{ID: ana, CredentialID: &credential}, view},
	} {
		if sites, err := w.Sites(t.Context(), c.actor, c.action); err != nil || len(sites) > 0 {
			t.Errorf("%s: Sites gave %+v, %v, want none", name, sites, err)
		}
	}
	for name, actor := range map[string]access.Actor{
		"an automation":              {ID: robot},
		"an Actor with a credential": {ID: ana, CredentialID: &credential},
	} {
		d, err := w.CheckAll(t.Context(), actor, site)
		if err != nil || len(d.Allowed()) > 0 || d.View.Reason != none || d.Edit.Reason != none || d.Publish.Reason != none {
			t.Errorf("%s: CheckAll gave %+v, %v, want none", name, d, err)
		}
	}
	// What it knows, it still allows.
	w.want(ana, site, yes, yes, yes)
	d, err := w.Check(t.Context(), person, publish, access.Changes{Site: site, Kinds: []fields.Kind{fields.Field, fields.List}})
	if err != nil || !d.Allowed {
		t.Errorf("publishing text and Lists: got %+v, %v, want a yes", d, err)
	}
}

func TestPublishingAChangeTakesEditingToo(t *testing.T) {
	w := newWorld(t)
	shop, ana := w.organization(), w.person()
	site := w.site(shop)
	w.grantAll(shop, w.member(shop, ana), never, view, publish)

	w.want(ana, site, yes, denied, yes)
	d, err := w.Check(t.Context(), access.Actor{ID: ana}, publish, access.Changes{Site: site, Kinds: []fields.Kind{fields.List}})
	if err != nil || d.Reason != denied {
		t.Errorf("got %+v, %v, want permission_denied", d, err)
	}
}

func TestSitesListsEachSiteByName(t *testing.T) {
	w := newWorld(t)
	shop, agency, ana := w.organization(), w.organization(), w.person()
	w.grantAll(shop, w.member(shop, ana), never, view)
	inAgency := w.member(agency, ana)
	w.site(w.organization())
	var want []access.SiteRef
	// Names in the opposite order of identifiers.
	ids := []uuid.UUID{w.site(shop), w.site(shop), w.site(agency)}
	owners := map[uuid.UUID]uuid.UUID{ids[0]: shop, ids[1]: shop, ids[2]: agency}
	w.grant(agency, inAgency, ids[2], never, view)
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(b.String(), a.String()) })
	for i, slug := range []string{"a", "b", "c"} {
		w.exec("INSERT INTO site_slug(slug, site_id) VALUES ($1, $2)", slug, ids[i])
		w.exec("UPDATE site SET slug = $1 WHERE id = $2", slug, ids[i])
		want = append(want, access.SiteRef{ID: ids[i], Slug: slug, OrganizationID: owners[ids[i]]})
	}

	got, err := w.Sites(t.Context(), access.Actor{ID: ana}, view)

	if err != nil || !slices.Equal(got, want) {
		t.Errorf("got %+v, %v, want %+v", got, err, want)
	}
}

func TestWithoutAnAnswerTheAnswerIsNo(t *testing.T) {
	w, ana, site := allowed(t)
	empty := postgrestest.Migrated(t)
	if _, err := empty.Connect(t, database.Owner).Exec(t.Context(), "DROP SCHEMA public CASCADE"); err != nil {
		t.Fatal(err)
	}
	for name, a := range map[string]*access.Access{
		"no server":             open(t, "postgres://edity_runtime@/edity?host="+t.TempDir()),
		"no database":           open(t, strings.Replace(empty.URL(database.Runtime), "/test-", "/missing-", 1)),
		"no tables":             open(t, empty.URL(database.Runtime)),
		"a database that hangs": blocked(t, w),
	} {
		t.Run(name, func(t *testing.T) {
			d, err := a.Check(t.Context(), access.Actor{ID: ana}, view, access.Site{ID: site})
			if err == nil || d != (access.Decision{}) {
				t.Errorf("Check gave %+v, %v, want a no and an error", d, err)
			}
			sites, err := a.Sites(t.Context(), access.Actor{ID: ana}, view)
			if err == nil || len(sites) > 0 {
				t.Errorf("Sites gave %+v, %v, want none and an error", sites, err)
			}
		})
	}
}

// blocked returns w's Access while its database can't answer: another
// connection holds the tables until the test ends.
func blocked(t *testing.T, w *world) *access.Access {
	t.Helper()
	conn := w.db.Connect(t, database.Owner)
	if _, err := conn.Exec(t.Context(), "BEGIN; LOCK TABLE member IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	w.WaitAtMost(100 * time.Millisecond)
	return w.Access
}
