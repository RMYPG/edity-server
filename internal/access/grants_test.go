package access_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
)

func (o *office) give(g access.Giving) access.Done {
	o.t.Helper()
	return o.must(o.dev.Give(o.t.Context(), asked, g))
}

func (o *office) take(t access.Taking) access.Done {
	o.t.Helper()
	return o.must(o.dev.Take(o.t.Context(), asked, t))
}

// newSite adds a Site of owner's, by its name.
func (o *office) newSite(owner uuid.UUID, name string) uuid.UUID {
	o.t.Helper()
	id := o.site(owner)
	o.exec("INSERT INTO site_slug(slug, site_id) VALUES ($1, $2)", name, id)
	o.exec("UPDATE site SET slug = $1 WHERE id = $2", name, id)
	return id
}

// has fails the test unless the command answered with these Sites, each as
// "name: permissions".
func has(t *testing.T, done access.Done, sites ...string) {
	t.Helper()
	got := []string{}
	for _, s := range done.Access.Sites {
		line := s.Site + ": " + strings.Join(s.Permissions, " ")
		if len(s.Expired) > 0 {
			line += ", expired " + strings.Join(s.Expired, " ")
		}
		if s.Paused {
			line += ", paused"
		}
		got = append(got, line)
	}
	if !slices.Equal(got, sites) {
		t.Errorf("they still have %q, want %q", got, sites)
	}
}

func TestGiveOnChosenSitesOrOnAll(t *testing.T) {
	o := newOffice(t)
	shop := o.shop.OrganizationID
	annex, cellar := o.newSite(shop, "annex"), o.newSite(shop, "cellar")

	done := o.give(access.Giving{
		Organization: shop, Person: account("nuria"), Scope: on("shop", "annex", "shop"),
		Permissions: []access.Action{edit, view, edit}, EndsAt: tomorrow,
	})

	nuria := done.Access.Person
	has(t, done, "annex: edit view", "shop: edit view")
	o.want(nuria, o.shop.SiteID, yes, yes, denied)
	o.want(nuria, annex, yes, yes, denied)
	o.want(nuria, cellar, none, none, none)
	// One Grant for each Site named, and not two for the one named twice.
	if grants := done.Access.Memberships[0].Grants; len(grants) != 2 || !grants[0].EndsAt.Equal(tomorrow.Truncate(time.Microsecond)) {
		t.Errorf("got the Grants %+v, want 2 until %v", grants, tomorrow)
	}

	done = o.give(access.Giving{Organization: shop, Person: access.Account{Issuer: issuer, Subject: "nuria"}, Scope: everywhere, Permissions: []access.Action{publish}})
	has(t, done, "annex: edit publish view", "cellar: publish", "shop: edit publish view")
	o.want(nuria, o.newSite(shop, "yard"), denied, denied, yes)
}

func TestGiveChangesNothingWhenItIsRefused(t *testing.T) {
	o := newOffice(t)
	o.exec("UPDATE site SET retired_at = now() WHERE id = $1", o.newSite(o.shop.OrganizationID, "retired"))
	closed := o.organization()
	o.exec("UPDATE organization SET closed_at = now() WHERE id = $1", closed)
	before := contents(t, o.sql)
	for name, c := range map[string]struct {
		change func(*access.Giving)
		want   string
	}{
		"no Organization":         {func(g *access.Giving) { g.Organization = uuid.Nil() }, "the Organization's ID is required"},
		"an unknown Organization": {func(g *access.Giving) { g.Organization = uuid.New() }, access.ErrNoOrganization.Error()},
		"a closed Organization":   {func(g *access.Giving) { g.Organization = closed }, "this Organization is closed"},
		"no Permissions":          {func(g *access.Giving) { g.Permissions = nil }, "no Permissions to give"},
		"an unknown Permission":   {func(g *access.Giving) { g.Permissions = []access.Action{view, "merge"} }, `"merge" is not a Permission`},
		"no Sites":                {func(g *access.Giving) { g.Scope = access.Scope{} }, "either which Sites or all"},
		"some Sites and all":      {func(g *access.Giving) { g.AllSites = true }, "either which Sites or all"},
		"an unknown Site":         {func(g *access.Giving) { g.Sites = []string{"shop", "shpo"} }, `"shpo": no Site has this address name`},
		"another's Site":          {func(g *access.Giving) { g.Sites = []string{"shop", "bakery"} }, `"bakery": the Organization takes no part`},
		"a retired Site":          {func(g *access.Giving) { g.Sites = []string{"retired"} }, `"retired": this Site is retired`},
		"an address":              {func(g *access.Giving) { g.Person.Subject = "nuria@example.com" }, "the Person's subject is an address"},
		"someone new, unnamed":    {func(g *access.Giving) { g.Person.Name = "" }, "the Person is new to Edity and needs a name"},
		"someone disabled":        {func(g *access.Giving) { g.Person = account("eva") }, "the Person is disabled"},
		"an end in the past":      {func(g *access.Giving) { g.EndsAt = yesterday }, "has passed"},
		"an end that is now":      {func(g *access.Giving) { g.EndsAt = new(time.Now()) }, "has passed"},
	} {
		g := access.Giving{
			Organization: o.shop.OrganizationID, Person: account("nuria"), Scope: on("shop"), Permissions: []access.Action{view},
		}
		c.change(&g)
		done, err := o.dev.Give(t.Context(), asked, g)
		o.refused(name, before, done, err, c.want)
	}
}

func TestTakeShowsWhatOtherGrantsStillGive(t *testing.T) {
	o := newOffice(t)
	shop, carmen := o.shop.OrganizationID, account("carmen")
	o.give(access.Giving{Organization: shop, Person: carmen, Scope: on("shop"), Permissions: []access.Action{edit}, EndsAt: tomorrow})
	o.give(access.Giving{Organization: shop, Person: carmen, Scope: everywhere, Permissions: []access.Action{edit}})
	const bakery = "bakery: edit publish view"

	// One of the three Grants that let her edit.
	done := o.take(access.Taking{Organization: shop, Person: carmen, Grant: &o.carmenOnShop, Everything: true})
	has(t, done, bakery, "shop: edit")
	o.want(o.carmen, o.shop.SiteID, denied, yes, denied)

	// Every one on the Site, but not the one on all Sites.
	done = o.take(access.Taking{Organization: shop, Person: carmen, Scope: on("shop"), Permissions: []access.Action{edit}})
	has(t, done, bakery, "shop: edit")

	done = o.take(access.Taking{Organization: shop, Person: carmen, Scope: everywhere, Permissions: []access.Action{edit}})
	has(t, done, bakery)
	o.want(o.carmen, o.shop.SiteID, none, none, none)
	// She is still a Member, as the answer says.
	if m := done.Access.Memberships; len(m) != 2 || !slices.ContainsFunc(m, func(m access.Membership) bool {
		return m.Organization == shop && m.Member == o.carmenInShop && len(m.Grants) == 0
	}) {
		t.Errorf("got the memberships %+v, want one in the shop without Grants", m)
	}
}

func TestTakeLeavesTheOtherPermissionsAndPeopleAlone(t *testing.T) {
	o := newOffice(t)
	annex := o.newSite(o.shop.OrganizationID, "annex")
	o.give(access.Giving{Organization: o.shop.OrganizationID, Person: account("carmen"), Scope: on("annex"), Permissions: []access.Action{view, edit}})

	o.take(access.Taking{Organization: o.shop.OrganizationID, Person: account("carmen"), Scope: on("shop"), Permissions: []access.Action{edit, publish}})

	o.want(o.carmen, o.shop.SiteID, yes, denied, denied)
	o.want(o.carmen, annex, yes, yes, denied)
	o.want(o.carmen, o.bakery.SiteID, yes, yes, yes)
	o.want(o.ana, o.shop.SiteID, yes, yes, yes)

	// Everything takes a Permission this server doesn't know too.
	o.exec("INSERT INTO organization_grant_permission(grant_id, permission) SELECT $1, name FROM permission ON CONFLICT DO NOTHING", o.shop.GrantID)
	done := o.take(access.Taking{Organization: o.shop.OrganizationID, Person: account("ana"), Scope: everywhere, Everything: true})
	has(t, done)
}

func TestTakeChangesNothingWhenItIsRefused(t *testing.T) {
	o := newOffice(t)
	o.newSite(o.shop.OrganizationID, "annex")
	before := contents(t, o.sql)
	for name, c := range map[string]struct {
		change func(*access.Taking)
		want   string
	}{
		"no Organization":           {func(g *access.Taking) { g.Organization = uuid.Nil() }, "the Organization's ID is required"},
		"an unknown Organization":   {func(g *access.Taking) { g.Organization = uuid.New() }, access.ErrNoOrganization.Error()},
		"an unknown Person":         {func(g *access.Taking) { g.Person.Subject = "nuria" }, access.ErrNoPerson.Error()},
		"someone who is no Member":  {func(g *access.Taking) { g.Person.Subject = "luis" }, access.ErrNoMember.Error()},
		"no Permissions":            {func(g *access.Taking) { g.Permissions = nil }, "either which Permissions to take or all"},
		"some Permissions and all":  {func(g *access.Taking) { g.Everything = true }, "either which Permissions to take or all"},
		"a mistyped Permission":     {func(g *access.Taking) { g.Permissions = []access.Action{edit, "veiw"} }, `"veiw" is not a Permission`},
		"nowhere":                   {func(g *access.Taking) { g.Scope = access.Scope{} }, "either which Sites or all"},
		"a Grant and a Site":        {func(g *access.Taking) { g.Grant = &o.carmenOnShop }, "either which Grant or which Sites"},
		"a Permission not given":    {func(g *access.Taking) { g.Permissions = []access.Action{publish} }, "nothing on shop that this would take"},
		"a Site with nothing given": {func(g *access.Taking) { g.Sites = []string{"shop", "annex"} }, "nothing on annex that this would take"},
		"all Sites, given on one":   {func(g *access.Taking) { g.Scope = everywhere }, "nothing on all Sites that this would take"},
		"her Grant in another Organization": {func(g *access.Taking) { g.Scope, g.Grant = access.Scope{}, &o.onBakeries },
			"nothing in this Grant that this would take"},
	} {
		g := access.Taking{
			Organization: o.shop.OrganizationID, Person: account("carmen"), Scope: on("shop"), Permissions: []access.Action{edit},
		}
		c.change(&g)
		done, err := o.dev.Take(t.Context(), asked, g)
		o.refused(name, before, done, err, c.want)
	}
}

func TestACollaboratorsGrantsAreShownWithTheirCap(t *testing.T) {
	o := newOffice(t)
	bakery := o.bakery.OrganizationID
	o.collaborate(bakery, o.shop.SiteID, view, edit)

	// Luis was given everything on all the bakery's Sites, and now shares one.
	done := o.give(access.Giving{Organization: bakery, Person: account("luis"), Scope: on("shop"), Permissions: []access.Action{publish}})

	has(t, done, "bakery: edit publish view", "shop: edit view")
	o.want(o.luis, o.shop.SiteID, yes, yes, denied)
	limited, _ := json.Marshal(done.Access.Limited)
	if want := `[{"site":"shop","organization":"` + bakery.String() + `","permissions":["publish"]}]`; string(limited) != want {
		t.Errorf("the Owner limits %s, want %s", limited, want)
	}
	all, err := o.dev.Organizations(t.Context(), &bakery)
	if err != nil || len(all) != 1 || len(all[0].Sites) != 2 || !slices.Equal(all[0].Sites[1].Cap, []string{"edit", "view"}) || all[0].Sites[0].Cap != nil {
		t.Errorf("got %+v, %v, want the cap on shop", all, err)
	}
}

func TestWhatEndedIsShownAsExpiredAndCanBeRemoved(t *testing.T) {
	o := newOffice(t)
	member := o.member(o.shop.OrganizationID, o.luis)
	o.grant(o.shop.OrganizationID, member, o.shop.SiteID, yesterday, view, edit)
	o.grant(o.shop.OrganizationID, member, o.shop.SiteID, tomorrow, view)

	held, err := o.dev.PersonAccess(t.Context(), issuer, "luis")
	if err != nil {
		t.Fatal(err)
	}
	has(t, access.Done{Access: &held}, "bakery: edit publish view", "shop: view, expired edit")

	done := o.take(access.Taking{Organization: o.shop.OrganizationID, Person: account("luis"), Scope: on("shop"), Permissions: []access.Action{edit}})
	has(t, done, "bakery: edit publish view", "shop: view")
}
