package access_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/database"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// office is a world the Developer's commands filled, and those commands. What
// they do is checked through the server's own Access.
//
//   - Ana's shop has the Site shop. Ana, its Administrator, may do everything on
//     all its Sites, and Carmen may view and edit shop.
//   - Luis's bakery has the Site bakery, where Luis and Carmen may do
//     everything. He is its Administrator.
//   - The attic has the Site attic, which is paused. Eva, its Administrator, was
//     disabled.
type office struct {
	*world
	dev                      *access.Access
	shop, bakery, attic      access.SetupResult
	ana, luis, carmen, eva   uuid.UUID
	carmenInShop, inBakery   uuid.UUID
	carmenOnShop, onBakeries uuid.UUID
}

func account(subject string) access.Account {
	return access.Account{Issuer: issuer, Subject: subject, Name: strings.ToUpper(subject[:1]) + subject[1:]}
}

func because(reason string) access.Order {
	return access.Order{Developer: access.Account{Issuer: issuer, Subject: "dev"}, Reason: reason}
}

// asked is an Order like any other.
var asked = because("they asked")

func newOffice(t *testing.T) *office {
	t.Helper()
	w := newWorld(t)
	o := &office{world: w, dev: open(t, w.db.URL(database.Command))}
	setUp := func(administrator, site string) access.SetupResult {
		made, err := o.dev.SetUp(t.Context(), access.Setup{
			Developer: account("dev"), Administrator: account(administrator), Organization: site, Site: site,
			Permissions: []access.Action{view, edit, publish}, AllSites: true, Reason: "a new Site",
		})
		if err != nil {
			t.Fatal(err)
		}
		return made
	}
	o.shop, o.bakery, o.attic = setUp("ana", "shop"), setUp("luis", "bakery"), setUp("eva", "attic")
	o.ana, o.luis, o.eva = o.shop.AdministratorID, o.bakery.AdministratorID, o.attic.AdministratorID
	given := o.must(o.dev.Give(t.Context(), asked, access.Giving{
		Organization: o.shop.OrganizationID, Person: account("carmen"), Scope: on("shop"), Permissions: []access.Action{view, edit},
	}))
	o.carmen, o.carmenInShop, o.carmenOnShop = given.Access.Person, *given.Changes[1].Object, *given.Changes[2].Object
	given = o.must(o.dev.Give(t.Context(), asked, access.Giving{
		Organization: o.bakery.OrganizationID, Person: account("carmen"), Scope: everywhere, Permissions: []access.Action{view, edit, publish},
	}))
	o.inBakery, o.onBakeries = *given.Changes[0].Object, *given.Changes[1].Object
	o.must(o.dev.Pause(t.Context(), asked, access.Pausable{Site: "attic"}))
	w.exec("UPDATE actor SET disabled = true WHERE id = $1", o.eva)
	return o
}

func on(sites ...string) access.Scope { return access.Scope{Sites: sites} }

var everywhere = access.Scope{AllSites: true}

func (o *office) must(done access.Done, err error) access.Done {
	o.t.Helper()
	if err != nil {
		o.t.Fatal(err)
	}
	return done
}

// refused fails the test unless err says want and the database is as before.
func (o *office) refused(name string, before []string, done access.Done, err error, want string) {
	o.t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) || done.Changes != nil || done.Access != nil {
		o.t.Errorf("%s: got %+v, %v, want %q", name, done, err, want)
	}
	if after := contents(o.t, o.sql); !slices.Equal(after, before) {
		o.t.Fatalf("%s: it left\n%s\nand before it was\n%s", name, strings.Join(after, "\n"), strings.Join(before, "\n"))
	}
}

type run func(ctx context.Context, a *access.Access, o access.Order) (access.Done, error)

// everyCommand is one use of each command that works in an office.
func everyCommand(o *office) map[string]run {
	shop, carmen := o.shop.OrganizationID, account("carmen")
	return map[string]run{
		"grant": func(ctx context.Context, a *access.Access, order access.Order) (access.Done, error) {
			return a.Give(ctx, order, access.Giving{Organization: shop, Person: carmen, Scope: on("shop"), Permissions: []access.Action{publish}, EndsAt: tomorrow})
		},
		"grant on all Sites": func(ctx context.Context, a *access.Access, order access.Order) (access.Done, error) {
			return a.Give(ctx, order, access.Giving{Organization: shop, Person: account("new"), Scope: everywhere, Permissions: []access.Action{view}})
		},
		"revoke": func(ctx context.Context, a *access.Access, order access.Order) (access.Done, error) {
			return a.Take(ctx, order, access.Taking{Organization: shop, Person: carmen, Scope: on("shop"), Permissions: []access.Action{edit}})
		},
		"revoke on all Sites": func(ctx context.Context, a *access.Access, order access.Order) (access.Done, error) {
			return a.Take(ctx, order, access.Taking{Organization: o.bakery.OrganizationID, Person: carmen, Scope: everywhere, Everything: true})
		},
		"remove": func(ctx context.Context, a *access.Access, order access.Order) (access.Done, error) {
			return a.RemoveMember(ctx, order, shop, carmen)
		},
		"appoint": func(ctx context.Context, a *access.Access, order access.Order) (access.Done, error) {
			return a.Appoint(ctx, order, shop, carmen)
		},
		"recover": func(ctx context.Context, a *access.Access, order access.Order) (access.Done, error) {
			return a.Recover(ctx, order, o.attic.OrganizationID, carmen)
		},
		"pause a Site": func(ctx context.Context, a *access.Access, order access.Order) (access.Done, error) {
			return a.Pause(ctx, order, access.Pausable{Site: "shop"})
		},
		"pause an Organization": func(ctx context.Context, a *access.Access, order access.Order) (access.Done, error) {
			return a.Pause(ctx, order, access.Pausable{Organization: shop})
		},
		"pause every Organization": func(ctx context.Context, a *access.Access, order access.Order) (access.Done, error) {
			return a.PauseAll(ctx, order)
		},
		"resume": func(ctx context.Context, a *access.Access, order access.Order) (access.Done, error) {
			return a.Resume(ctx, order, access.Pausable{Site: "attic"})
		},
		"rename": func(ctx context.Context, a *access.Access, order access.Order) (access.Done, error) {
			return a.Rename(ctx, order, "shop", "boutique")
		},
		"erase": func(ctx context.Context, a *access.Access, order access.Order) (access.Done, error) {
			return a.Erase(ctx, order, carmen)
		},
	}
}

func TestEveryCommandLeavesEventsOfWhatChanged(t *testing.T) {
	// Each as action, Organization, Person, Site, object, before and after.
	// "TIME" is any time, "ID" any new identifier.
	want := func(o *office) map[string][]string {
		shop, bakery, attic := o.shop.OrganizationID.String(), o.bakery.OrganizationID.String(), o.attic.OrganizationID.String()
		site, carmen := o.shop.SiteID.String(), o.carmen.String()
		inShop, inBakery, onShop, onBakeries := o.carmenInShop.String(), o.inBakery.String(), o.carmenOnShop.String(), o.onBakeries.String()
		held := func(all string, permissions string) string {
			return `{"ends_at": null, "all_sites": ` + all + `, "permissions": [` + permissions + `]}`
		}
		offShop := "grant_removed|" + shop + "|" + carmen + "|" + site + "|" + onShop + "|" + held("false", `"edit", "view"`) + "|{}"
		offBakeries := "grant_removed|" + bakery + "|" + carmen + "|-|" + onBakeries + "|" + held("true", `"edit", "publish", "view"`) + "|{}"
		outOfShop := "member_removed|" + shop + "|" + carmen + "|-|" + inShop + `|{"role": "member"}|{}`
		outOfBakery := "member_removed|" + bakery + "|" + carmen + "|-|" + inBakery + `|{"role": "member"}|{}`
		pausing := `|-|-|-|{"paused_at": null}|{"paused_at": "TIME"}`
		return map[string][]string{
			"grant": {"grant_given|" + shop + "|" + carmen + "|" + site + `|ID|{}|{"ends_at": "TIME", "all_sites": false, "permissions": ["publish"]}`},
			"grant on all Sites": {
				"person_created|-|ID|-|-|{}|{}", "member_added|" + shop + `|ID|-|ID|{}|{"role": "member"}`,
				"grant_given|" + shop + "|ID|-|ID|{}|" + held("true", `"view"`),
			},
			"revoke": {"grant_changed|" + shop + "|" + carmen + "|" + site + "|" + onShop + "|" +
				held("false", `"edit", "view"`) + "|" + held("false", `"view"`)},
			"revoke on all Sites": {offBakeries},
			"remove":              {offShop, outOfShop},
			"appoint": {"administrator_appointed|" + shop + "|" + carmen + "|-|" + inShop +
				`|{"role": "member"}|{"role": "administrator"}`},
			"recover": {
				"member_added|" + attic + "|" + carmen + `|-|ID|{}|{"role": "administrator"}`,
				"administrator_replaced|" + attic + "|" + o.eva.String() + "|-|" + o.attic.MemberID.String() +
					`|{"role": "administrator"}|{"role": "member"}`,
				"organization_recovered|" + attic + "|" + carmen + "|-|ID|{}|{}",
			},
			"pause a Site":             {"site_paused|" + shop + "|-|" + site + `|-|{"paused_at": null}|{"paused_at": "TIME"}`},
			"pause an Organization":    {"organization_paused|" + shop + pausing},
			"pause every Organization": sorted("organization_paused|"+shop+pausing, "organization_paused|"+bakery+pausing, "organization_paused|"+attic+pausing),
			"resume":                   {"site_resumed|" + attic + "|-|" + o.attic.SiteID.String() + `|-|{"paused_at": "TIME"}|{"paused_at": null}`},
			"rename":                   {"site_renamed|" + shop + "|-|" + site + `|-|{"slug": "shop"}|{"slug": "boutique"}`},
			"erase":                    {offShop, outOfShop, offBakeries, outOfBakery, "person_erased|-|" + carmen + "|-|-|{}|{}"},
		}
	}
	for name := range everyCommand(&office{}) {
		t.Run(name, func(t *testing.T) {
			o := newOffice(t)
			known := strings.Join(contents(t, o.sql), "\n")
			var last int64
			if err := o.sql.QueryRow(t.Context(), "SELECT max(seq) FROM access_event").Scan(&last); err != nil {
				t.Fatal(err)
			}

			done := o.must(everyCommand(o)[name](t.Context(), o.dev, because("the reason of "+name)))

			rows, err := o.sql.Query(t.Context(), `SELECT action, acting_org, affected, site_id, object_id, before_state::text, after_state::text,
				developer AND actor_id = $1 AND reason = $2 FROM access_event WHERE seq > $3 ORDER BY seq`,
				o.shop.DeveloperID, "the reason of "+name, last)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			var changes []access.Change
			for rows.Next() {
				var c access.Change
				var before, after string
				var signed bool
				if err := rows.Scan(&c.Action, &c.Organization, &c.Person, &c.Site, &c.Object, &before, &after, &signed); err != nil {
					t.Fatal(err)
				}
				if !signed {
					t.Errorf("%s doesn't say who did it and why", c.Action)
				}
				changes = append(changes, c)
				line := []string{c.Action}
				for _, id := range []*uuid.UUID{c.Organization, c.Person, c.Site, c.Object} {
					switch {
					case id == nil:
						line = append(line, "-")
					case !strings.Contains(known, id.String()):
						line = append(line, "ID")
					default:
						line = append(line, id.String())
					}
				}
				got = append(got, strings.Join(append(line, withoutTimes(t, before), withoutTimes(t, after)), "|"))
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			wanted := want(o)[name]
			if name == "erase" {
				// Its Organizations come in the order of their identifiers.
				slices.Sort(got)
				slices.Sort(wanted)
			}
			if !slices.Equal(got, wanted) {
				t.Errorf("got the events\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(wanted, "\n"))
			}
			answered, _ := json.Marshal(done.Changes)
			recorded, _ := json.Marshal(changes)
			if string(answered) != string(recorded) {
				t.Errorf("it answered\n%s\nand recorded\n%s", answered, recorded)
			}
		})
	}
}

func sorted(lines ...string) []string {
	slices.Sort(lines)
	return lines
}

// withoutTimes writes TIME for each time in an event's state.
func withoutTimes(t *testing.T, state string) string {
	t.Helper()
	var values map[string]any
	if err := json.Unmarshal([]byte(state), &values); err != nil {
		t.Fatal(err)
	}
	for _, v := range values {
		if text, ok := v.(string); ok {
			if _, err := time.Parse(time.RFC3339, text); err == nil {
				state = strings.ReplaceAll(state, text, "TIME")
			}
		}
	}
	return state
}

func TestNoCommandWorksWithoutAReasonOrADeveloper(t *testing.T) {
	o := newOffice(t)
	o.exec("INSERT INTO identity_account(id, issuer, subject, person_id) VALUES (gen_random_uuid(), $1, 'eva2', $2)", issuer, o.eva)
	before := contents(t, o.sql)
	for name, command := range everyCommand(o) {
		for _, c := range []struct{ developer, reason, want string }{
			{"dev", "", "a reason is required"},
			{"dev", " \n\t", "a reason is required"},
			{"dev", "asked by ana@example.com", "the reason holds an @"},
			{"", "they asked", "the Developer's account needs"},
			{"nobody", "they asked", "the Developer: no Person has this account"},
			{"eva2", "they asked", "the Developer is disabled"},
		} {
			done, err := command(t.Context(), o.dev, access.Order{Developer: access.Account{Issuer: issuer, Subject: c.developer}, Reason: c.reason})
			o.refused(name+" as "+c.developer+" because "+c.reason, before, done, err, c.want)
		}
	}
}

func TestACommandNeverSaysNothingWasChangedWhenItCanNotKnow(t *testing.T) {
	for name := range everyCommand(&office{}) {
		t.Run(name, func(t *testing.T) {
			o := newOffice(t)
			before := contents(t, o.sql)

			done, err := everyCommand(o)[name](t.Context(), openLossy(t, o.db.URL(database.Command)), asked)

			if !errors.Is(err, access.ErrUnknownOutcome) || strings.Contains(err.Error(), "nothing was changed") || done.Changes != nil {
				t.Errorf("got %+v, %v, want ErrUnknownOutcome alone", done, err)
			}
			if after := contents(t, o.sql); slices.Equal(after, before) {
				t.Error("nothing was changed, so this test lost the answer too early")
			}
		})
	}
}

// inLine starts the commands at once and keeps them waiting for each other's
// turn until all have started.
func (o *office) inLine(commands ...run) (errs []error) {
	o.t.Helper()
	o.exec("SELECT pg_advisory_lock($1)", access.ChangeLock)
	results := make([]chan error, len(commands))
	for i, command := range commands {
		results[i] = make(chan error, 1)
		go func() {
			_, err := command(o.t.Context(), o.dev, asked)
			results[i] <- err
		}()
	}
	for waiting := 0; waiting < len(commands); time.Sleep(time.Millisecond) {
		if err := o.sql.QueryRow(o.t.Context(), `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&waiting); err != nil {
			o.t.Fatal(err)
		}
	}
	o.exec("SELECT pg_advisory_unlock($1)", access.ChangeLock)
	for _, result := range results {
		errs = append(errs, <-result)
	}
	return errs
}

func TestTwoCommandsAtOnceCanNotTakeTheLastTwoAdministrators(t *testing.T) {
	remove := func(o *office, subject string) run {
		return func(ctx context.Context, a *access.Access, order access.Order) (access.Done, error) {
			return a.RemoveMember(ctx, order, o.shop.OrganizationID, account(subject))
		}
	}
	erase := func(_ *office, subject string) run {
		return func(ctx context.Context, a *access.Access, order access.Order) (access.Done, error) {
			return a.Erase(ctx, order, account(subject))
		}
	}
	for name, c := range map[string]struct {
		ana, carmen func(*office, string) run
	}{
		"both removed":            {remove, remove},
		"both erased":             {erase, erase},
		"one removed, one erased": {remove, erase},
	} {
		t.Run(name, func(t *testing.T) {
			o := newOffice(t)
			o.must(o.dev.Appoint(t.Context(), asked, o.shop.OrganizationID, account("carmen")))

			errs := o.inLine(c.ana(o, "ana"), c.carmen(o, "carmen"))

			if (errs[0] == nil) == (errs[1] == nil) || !errors.Is(errors.Join(errs...), access.ErrLastAdministrator) {
				t.Errorf("got %v and %v, want one to work and one ErrLastAdministrator", errs[0], errs[1])
			}
			var left int
			if err := o.sql.QueryRow(t.Context(), "SELECT count(*) FROM member WHERE organization_id = $1 AND role = 'administrator'",
				o.shop.OrganizationID).Scan(&left); err != nil || left != 1 {
				t.Errorf("%d Administrators are left, %v, want 1", left, err)
			}
		})
	}
}

// commits records what the database answered to each COMMIT.
type commits struct{ errs []error }

type committing struct{}

func (c *commits) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, committing{}, q.SQL == "commit")
}

func (c *commits) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryEndData) {
	if ctx.Value(committing{}) == true {
		c.errs = append(c.errs, q.Err)
	}
}

// The rename is refused by a constraint that waits for COMMIT. That is a
// refusal like any other: it is known that nothing was changed.
func TestARenameToAnothersOldNameIsRefusedAtCommit(t *testing.T) {
	o := newOffice(t)
	o.must(o.dev.Rename(t.Context(), asked, "shop", "boutique"))
	cfg, err := pgxpool.ParseConfig(o.db.URL(database.Command))
	if err != nil {
		t.Fatal(err)
	}
	var seen commits
	cfg.ConnConfig.Tracer = &seen
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	before := contents(t, o.sql)

	done, err := access.New(pool).Rename(t.Context(), asked, "bakery", "shop")

	o.refused("shop", before, done, err, "nothing was changed: "+access.ErrNameTaken.Error())
	if !errors.Is(err, access.ErrNameTaken) || errors.Is(err, access.ErrUnknownOutcome) {
		t.Errorf("got %v, want ErrNameTaken", err)
	}
	var refused *pgconn.PgError
	if len(seen.errs) != 1 || !errors.As(seen.errs[0], &refused) || refused.ConstraintName != "site_slug_id_fkey" {
		t.Errorf("COMMIT answered %v, want a refusal by site_slug_id_fkey", seen.errs)
	}
}
