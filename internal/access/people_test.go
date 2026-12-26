package access_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
)

func TestRemovingAMemberLeavesTheirOtherOrganizations(t *testing.T) {
	o := newOffice(t)
	done := o.must(o.dev.RemoveMember(t.Context(), asked, o.shop.OrganizationID, account("carmen")))

	has(t, done, "bakery: edit publish view")
	if m := done.Access.Memberships; len(m) != 1 || m[0].Organization != o.bakery.OrganizationID {
		t.Errorf("got the memberships %+v, want the bakery's", m)
	}
	o.want(o.carmen, o.shop.SiteID, none, none, none)
	o.want(o.carmen, o.bakery.SiteID, yes, yes, yes)
	o.want(o.ana, o.shop.SiteID, yes, yes, yes)
}

func TestTheLastAdministratorStays(t *testing.T) {
	// Carmen is a second Administrator of the shop in each, until something
	// else than a command happened to her.
	for name, lost := range map[string]string{
		"the only one":          "UPDATE member SET role = 'member' WHERE actor_id = $1",
		"the other is disabled": "UPDATE actor SET disabled = true WHERE id = $1",
		"the other was erased":  "UPDATE person SET display_name = NULL, deleted_at = now() WHERE id = $1",
	} {
		t.Run(name, func(t *testing.T) {
			o := newOffice(t)
			shop := o.shop.OrganizationID
			o.must(o.dev.Appoint(t.Context(), asked, shop, account("carmen")))
			o.exec(lost, o.carmen)
			before := contents(t, o.sql)

			done, err := o.dev.RemoveMember(t.Context(), asked, shop, account("ana"))
			o.refused("removing her", before, done, err, access.ErrLastAdministrator.Error())
			done, err = o.dev.Erase(t.Context(), asked, account("ana"))
			o.refused("erasing her", before, done, err, shop.String()+": "+access.ErrLastAdministrator.Error())

			// She can go once there is another.
			o.must(o.dev.Appoint(t.Context(), asked, shop, account("nuria")))
			o.must(o.dev.RemoveMember(t.Context(), asked, shop, account("ana")))
		})
	}
}

func TestAnAdministratorWhoIsNotTheLastCanGo(t *testing.T) {
	o := newOffice(t)
	shop := o.shop.OrganizationID
	o.must(o.dev.Appoint(t.Context(), asked, shop, account("carmen")))
	o.must(o.dev.RemoveMember(t.Context(), asked, shop, account("ana")))
	o.want(o.ana, o.shop.SiteID, none, none, none)

	// Eva doesn't count, so taking her out loses nothing, and neither does
	// taking the last one out of an Organization that is closed.
	o.must(o.dev.RemoveMember(t.Context(), asked, o.attic.OrganizationID, account("eva")))
	o.exec("UPDATE organization SET closed_at = now() WHERE id = $1", o.bakery.OrganizationID)
	o.must(o.dev.Erase(t.Context(), asked, account("luis")))
}

func TestAppoint(t *testing.T) {
	o := newOffice(t)
	shop := o.shop.OrganizationID

	// A Member keeps what they were given, and gets nothing more.
	has(t, o.must(o.dev.Appoint(t.Context(), asked, shop, account("carmen"))), "bakery: edit publish view", "shop: edit view")
	done := o.must(o.dev.Appoint(t.Context(), asked, shop, account("nuria")))
	has(t, done)
	if m := done.Access.Memberships; len(m) != 1 || m[0].Role != "administrator" {
		t.Errorf("got the memberships %+v, want an Administrator", m)
	}

	before := contents(t, o.sql)
	for name, c := range map[string]struct {
		organization uuid.UUID
		person       access.Account
		want         string
	}{
		"an Administrator already": {shop, account("ana"), "already an Administrator"},
		"someone disabled":         {shop, account("eva"), "is disabled"},
		"someone new, unnamed":     {shop, access.Account{Issuer: issuer, Subject: "pau"}, "needs a name"},
		"an unknown Organization":  {uuid.New(), account("carmen"), access.ErrNoOrganization.Error()},
	} {
		done, err := o.dev.Appoint(t.Context(), asked, c.organization, c.person)
		o.refused(name, before, done, err, c.want)
	}
}

func TestRecoverIsForAnOrganizationWithoutAnAdministrator(t *testing.T) {
	o := newOffice(t)
	attic := o.attic.OrganizationID
	before := contents(t, o.sql)
	done, err := o.dev.Recover(t.Context(), asked, o.shop.OrganizationID, account("carmen"))
	o.refused("the shop", before, done, err, "this Organization has an Administrator")

	o.must(o.dev.Recover(t.Context(), asked, attic, account("nuria")))

	// Enabling Eva again doesn't make her an Administrator, so Nuria is the last.
	o.exec("UPDATE actor SET disabled = false WHERE id = $1", o.eva)
	o.want(o.eva, o.attic.SiteID, yes, paused, paused)
	before = contents(t, o.sql)
	done, err = o.dev.RemoveMember(t.Context(), asked, attic, account("nuria"))
	o.refused("removing the new one", before, done, err, access.ErrLastAdministrator.Error())
	done, err = o.dev.Recover(t.Context(), asked, attic, account("carmen"))
	o.refused("recovering twice", before, done, err, "this Organization has an Administrator")
}

func TestAnErasedPersonLeavesOnlyTheirPastActions(t *testing.T) {
	o := newOffice(t)
	o.exec("INSERT INTO identity_account(id, issuer, subject, person_id) VALUES (gen_random_uuid(), $1, 'carmen2', $2)", issuer, o.carmen)
	// What she did: gave a Grant, and published.
	o.exec("UPDATE organization_access SET given_by = $1 WHERE id = $2", o.carmen, o.shop.GrantID)
	o.exec(`WITH started AS (INSERT INTO access_event(action, actor_id, before_state, after_state) VALUES ('publish_started', $1, '{}', '{}') RETURNING seq)
		INSERT INTO publication(id, site_id, actor_id, acting_org, start_event, version) SELECT gen_random_uuid(), $2, $1, $3, seq, '1.0.1' FROM started`,
		o.carmen, o.shop.SiteID, o.shop.OrganizationID)
	past := func() (events, publications, grants int) {
		if err := o.sql.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM access_event WHERE actor_id = $1),
			(SELECT count(*) FROM publication WHERE actor_id = $1), (SELECT count(*) FROM organization_access WHERE given_by = $1)`,
			o.carmen).Scan(&events, &publications, &grants); err != nil {
			t.Fatal(err)
		}
		return events, publications, grants
	}
	session := func() (epoch int64) {
		if err := o.sql.QueryRow(t.Context(), "SELECT session_epoch FROM person WHERE id = $1", o.carmen).Scan(&epoch); err != nil {
			t.Fatal(err)
		}
		return epoch
	}
	signedIn := session()

	done := o.must(o.dev.Erase(t.Context(), asked, account("carmen")))

	has(t, done)
	if len(done.Access.Memberships) != 0 {
		t.Errorf("they are still in %+v", done.Access.Memberships)
	}
	for _, row := range contents(t, o.sql) {
		if strings.Contains(strings.ToLower(row), "carmen") {
			t.Errorf("this still names them: %s", row)
		}
	}
	if events, publications, grants := past(); events != 1 || publications != 1 || grants != 1 {
		t.Errorf("%d events, %d publications and %d Grants of theirs are left, want 1 of each", events, publications, grants)
	}
	// The session they had is for the same Person, who can do nothing now.
	o.want(o.carmen, o.shop.SiteID, none, none, none)
	o.want(o.carmen, o.bakery.SiteID, none, none, none)
	if session() <= signedIn {
		t.Error("their sessions have the same epoch as before")
	}
	// What they gave others stays.
	o.want(o.ana, o.shop.SiteID, yes, yes, yes)

	before := contents(t, o.sql)
	for _, subject := range []string{"carmen", "carmen2"} {
		done, err := o.dev.Erase(t.Context(), asked, account(subject))
		o.refused("erasing "+subject+" again", before, done, err, access.ErrNoPerson.Error())
	}
	if done, err := o.dev.Appoint(t.Context(), asked, o.shop.OrganizationID, account("carmen")); err != nil || done.Access.Person == o.carmen {
		t.Errorf("the account came back as %+v, %v, want someone new", done.Access, err)
	}
}

func TestEraseNamesEveryOrganizationThatNeedsAnAdministrator(t *testing.T) {
	o := newOffice(t)
	o.must(o.dev.Appoint(t.Context(), asked, o.shop.OrganizationID, account("luis")))
	o.must(o.dev.RemoveMember(t.Context(), asked, o.shop.OrganizationID, account("ana")))
	before := contents(t, o.sql)

	done, err := o.dev.Erase(t.Context(), asked, account("luis"))

	o.refused("Luis", before, done, err, o.shop.OrganizationID.String())
	o.refused("Luis", before, done, err, o.bakery.OrganizationID.String())
	done, err = o.dev.Erase(t.Context(), asked, account("dev"))
	o.refused("the Developer", before, done, err, "this is the Developer making the change")
}

func TestShowListsOrganizationsAndPeopleWithoutTheirNames(t *testing.T) {
	o := newOffice(t)

	all, err := o.dev.Organizations(t.Context(), nil)

	var got []string
	for _, org := range all {
		for _, s := range org.Sites {
			got = append(got, org.Name+" "+s.Role+" "+s.Site)
		}
		for _, m := range org.Members {
			if m.Person == o.eva && m.Active || m.Person != o.eva && !m.Active {
				t.Errorf("%v is active: %v", m.Subjects, m.Active)
			}
			got = append(got, org.Name+" "+m.Role+" "+strings.Join(m.Subjects, " ")+" "+strings.Join(m.Grants[0].Permissions, " "))
		}
	}
	slices.Sort(got)
	want := []string{
		"attic administrator eva edit publish view", "attic owner attic",
		"bakery administrator luis edit publish view", "bakery member carmen edit publish view", "bakery owner bakery",
		"shop administrator ana edit publish view", "shop member carmen edit view", "shop owner shop",
	}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("got %v\n%s\nwant\n%s", err, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	one, err := o.dev.Organizations(t.Context(), &o.bakery.OrganizationID)
	if err != nil || len(one) != 1 || one[0].Name != "bakery" || len(one[0].Members) != 2 {
		t.Errorf("got %+v, %v, want the bakery with two Members", one, err)
	}
	held, err := o.dev.PersonAccess(t.Context(), issuer, "carmen")
	if err != nil || len(held.Memberships) != 2 || held.Memberships[0].Subjects != nil || held.Memberships[1].Subjects != nil {
		t.Errorf("got %+v, %v, want two memberships without her account", held.Memberships, err)
	}
	if _, err := o.dev.Organizations(t.Context(), new(uuid.New())); !errors.Is(err, access.ErrNoOrganization) {
		t.Errorf("got %v, want ErrNoOrganization", err)
	}
	if _, err := o.dev.PersonAccess(t.Context(), issuer, "nobody"); !errors.Is(err, access.ErrNoPerson) {
		t.Errorf("got %v, want ErrNoPerson", err)
	}
}
