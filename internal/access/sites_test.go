package access_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
)

// relationships lists every row that says who may do what, which a pause and a new
// name leave alone.
func (o *office) relationships() (rows []string) {
	o.t.Helper()
	for _, row := range contents(o.t, o.sql) {
		table, _, _ := strings.Cut(row, " ")
		if !slices.Contains([]string{"access_event", "organization", "site", "site_slug"}, table) {
			rows = append(rows, row)
		}
	}
	return rows
}

func TestPausingAndResumingLeavesEveryGrant(t *testing.T) {
	for name, c := range map[string]struct {
		what func(*office) access.Pausable
		// What stops Carmen at the shop, and at the bakery.
		shop, bakery access.Reason
	}{
		"a Site":          {func(*office) access.Pausable { return access.Pausable{Site: "shop"} }, paused, yes},
		"an Organization": {func(o *office) access.Pausable { return access.Pausable{Organization: o.bakery.OrganizationID} }, yes, paused},
	} {
		t.Run(name, func(t *testing.T) {
			o := newOffice(t)
			before := o.relationships()

			o.must(o.dev.Pause(t.Context(), asked, c.what(o)))

			o.want(o.carmen, o.shop.SiteID, yes, c.shop, denied)
			o.want(o.carmen, o.bakery.SiteID, yes, c.bakery, c.bakery)
			if during := o.relationships(); !slices.Equal(during, before) {
				t.Errorf("the pause left\n%s\nwant\n%s", strings.Join(during, "\n"), strings.Join(before, "\n"))
			}
			whole := contents(t, o.sql)
			done, err := o.dev.Pause(t.Context(), asked, c.what(o))
			o.refused("pausing twice", whole, done, err, "it is paused already, since 20")

			o.must(o.dev.Resume(t.Context(), asked, c.what(o)))

			o.want(o.carmen, o.shop.SiteID, yes, yes, denied)
			o.want(o.carmen, o.bakery.SiteID, yes, yes, yes)
			if after := o.relationships(); !slices.Equal(after, before) {
				t.Errorf("resuming left\n%s\nwant\n%s", strings.Join(after, "\n"), strings.Join(before, "\n"))
			}
			whole = contents(t, o.sql)
			done, err = o.dev.Resume(t.Context(), asked, c.what(o))
			o.refused("resuming twice", whole, done, err, "it is not paused")
		})
	}
}

func TestPauseTakesOneSiteOrOrganization(t *testing.T) {
	o := newOffice(t)
	before := contents(t, o.sql)
	for name, c := range map[string]struct {
		what access.Pausable
		want string
	}{
		"nothing":                 {access.Pausable{}, "either which Site or which Organization"},
		"both":                    {access.Pausable{Site: "shop", Organization: o.shop.OrganizationID}, "either which Site or which Organization"},
		"an unknown Site":         {access.Pausable{Site: "shpo"}, access.ErrNoSite.Error()},
		"an unknown Organization": {access.Pausable{Organization: uuid.New()}, access.ErrNoOrganization.Error()},
	} {
		done, err := o.dev.Pause(t.Context(), asked, c.what)
		o.refused(name, before, done, err, c.want)
	}
}

// As after restoring the database: everything stops, and each Organization is
// resumed on its own.
func TestPauseAll(t *testing.T) {
	o := newOffice(t)
	o.must(o.dev.Pause(t.Context(), asked, access.Pausable{Organization: o.bakery.OrganizationID}))
	before := o.relationships()

	done := o.must(o.dev.PauseAll(t.Context(), asked))

	// The bakery was paused for a reason of its own, and isn't in the answer.
	var now []string
	for _, c := range done.Changes {
		now = append(now, c.Organization.String())
	}
	if want := sorted(o.shop.OrganizationID.String(), o.attic.OrganizationID.String()); !slices.Equal(now, want) {
		t.Errorf("it paused %q, want %q", now, want)
	}
	o.want(o.ana, o.shop.SiteID, yes, paused, paused)
	o.want(o.luis, o.bakery.SiteID, yes, paused, paused)
	if after := o.relationships(); !slices.Equal(after, before) {
		t.Error("it changed who may do what")
	}

	// Again, as when its answer was lost, it works and does nothing.
	whole := contents(t, o.sql)
	if again := o.must(o.dev.PauseAll(t.Context(), asked)); again.Changes == nil || len(again.Changes) > 0 {
		t.Errorf("the second time it changed %+v, want an empty list", again.Changes)
	}
	if after := contents(t, o.sql); !slices.Equal(after, whole) {
		t.Error("the second time it left something")
	}

	// Access can be put right before resuming.
	o.must(o.dev.RemoveMember(t.Context(), asked, o.shop.OrganizationID, account("carmen")))
	o.must(o.dev.Resume(t.Context(), asked, access.Pausable{Organization: o.shop.OrganizationID}))
	o.want(o.ana, o.shop.SiteID, yes, yes, yes)
	o.want(o.carmen, o.shop.SiteID, none, none, none)
	o.want(o.luis, o.bakery.SiteID, yes, paused, paused)
}

func TestARenamedSiteKeepsItsAccessAndItsNames(t *testing.T) {
	o := newOffice(t)
	before := o.relationships()

	o.must(o.dev.Rename(t.Context(), asked, "shop", "boutique"))
	// By a name it had, and back to one it had.
	o.must(o.dev.Rename(t.Context(), asked, "shop", "studio"))
	o.must(o.dev.Rename(t.Context(), asked, "studio", "boutique"))

	o.want(o.ana, o.shop.SiteID, yes, yes, yes)
	o.want(o.carmen, o.shop.SiteID, yes, yes, denied)
	if after := o.relationships(); !slices.Equal(after, before) {
		t.Errorf("renaming left\n%s\nwant\n%s", strings.Join(after, "\n"), strings.Join(before, "\n"))
	}
	for _, name := range []string{"shop", "studio", "boutique"} {
		if id, err := o.FindSite(t.Context(), name); err != nil || id != o.shop.SiteID {
			t.Errorf("%s is %v, %v, want the shop's Site", name, id, err)
		}
	}
	sites, err := o.Sites(t.Context(), access.Actor{ID: o.ana}, view)
	if err != nil || len(sites) != 1 || sites[0].Slug != "boutique" {
		t.Errorf("Ana's Sites are %+v, %v, want boutique", sites, err)
	}

	whole := contents(t, o.sql)
	for _, name := range []string{"shop", "studio", "boutique"} {
		done, err := o.dev.Rename(t.Context(), asked, "bakery", name)
		o.refused("the bakery as "+name, whole, done, err, access.ErrNameTaken.Error())
		s := shop()
		s.Site = name
		if _, err := o.dev.SetUp(t.Context(), s); !errors.Is(err, access.ErrNameTaken) {
			t.Errorf("a new Site as %s: got %v, want ErrNameTaken", name, err)
		}
	}
	for name, c := range map[string]struct{ site, to, want string }{
		"the name it has": {"shop", "boutique", "has this address name already"},
		"no Site's name":  {"shpo", "kiosk", access.ErrNoSite.Error()},
		"a bad name":      {"shop", "The Shop", `"The Shop" is not lowercase`},
		"no name":         {"shop", "", "is not lowercase"},
	} {
		done, err := o.dev.Rename(t.Context(), asked, c.site, c.to)
		o.refused(name, whole, done, err, c.want)
	}
}
