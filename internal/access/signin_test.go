package access_test

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/database"
	"github.com/jackc/pgx/v5"
)

func (w *world) signIn(subject, name string) access.Login {
	w.t.Helper()
	in, err := w.SignIn(w.t.Context(), access.Account{Issuer: issuer, Subject: subject, Name: name})
	if err != nil {
		w.t.Fatal(err)
	}
	return in
}

func (w *world) name(in access.Login) string {
	w.t.Helper()
	name, err := w.SignedIn(w.t.Context(), in)
	if err != nil {
		w.t.Fatal(err)
	}
	return name
}

// count is the one number that sql selects.
func (w *world) count(sql string, args ...any) (n int) {
	w.t.Helper()
	if err := w.sql.QueryRow(w.t.Context(), sql, args...).Scan(&n); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func TestTheFirstSignInCreatesThePersonWithoutAccess(t *testing.T) {
	w := newWorld(t)
	site := w.site(w.organization())

	in := w.signIn("2200", " Ana García ")

	if got := w.name(in); got != "Ana García" {
		t.Errorf("name = %q, want Ana García", got)
	}
	found, err := w.FindPerson(t.Context(), issuer, "2200")
	if err != nil || found != in.PersonID {
		t.Errorf("FindPerson = %v, %v, want %v", found, err, in.PersonID)
	}
	w.want(in.PersonID, site, none, none, none)

	rows, _ := w.sql.Query(t.Context(), `SELECT action, actor_id, affected, developer, reason IS NULL AND acting_org IS NULL
		AND site_id IS NULL AND before_state = '{}' AND after_state = '{}' AS bare FROM access_event`)
	type event struct {
		Action          string
		ActorID         uuid.UUID
		Affected        uuid.UUID
		Developer, Bare bool
	}
	events, err := pgx.CollectRows(rows, pgx.RowToStructByName[event])
	if want := []event{{"person_created", in.PersonID, in.PersonID, false, true}}; err != nil || !slices.Equal(events, want) {
		t.Errorf("history = %+v, %v, want %+v", events, err, want)
	}
}

func TestAnAccountIsKnownByItsIssuerAndSubjectAlone(t *testing.T) {
	w := newWorld(t)
	first := w.signIn("2200", "Ana García")

	if again := w.signIn("2200", "Ana Pérez"); again != first {
		t.Errorf("the same account under a new name = %+v, want %+v", again, first)
	}
	if got := w.name(first); got != "Ana Pérez" {
		t.Errorf("name = %q, want the one of the last login", got)
	}
	if other := w.signIn("2201", "Ana Pérez"); other.PersonID == first.PersonID {
		t.Error("another subject with the same name is the same Person")
	}
	elsewhere, err := w.SignIn(t.Context(), access.Account{Issuer: "https://other.example.com", Subject: "2200", Name: "Ana Pérez"})
	if err != nil || elsewhere.PersonID == first.PersonID {
		t.Errorf("another issuer's account with the same subject = %+v, %v, want another Person", elsewhere, err)
	}
	if got := w.count("SELECT count(*) FROM access_event"); got != 3 {
		t.Errorf("%d events, want one for each Person", got)
	}
}

func TestTwoFirstSignInsAtTheSameMomentAreOnePerson(t *testing.T) {
	w := newWorld(t)
	const browsers = 8
	logins, errs := make([]access.Login, browsers), make([]error, browsers)
	start := make(chan struct{})
	var all sync.WaitGroup
	for i := range browsers {
		all.Go(func() {
			<-start
			logins[i], errs[i] = w.SignIn(t.Context(), access.Account{Issuer: issuer, Subject: "2200", Name: "Ana García"})
		})
	}
	close(start)
	all.Wait()

	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if got := slices.Compact(logins); len(got) != 1 {
		t.Errorf("the sign-ins are %+v, want one Login", got)
	}
	if got := w.count("SELECT count(*) FROM identity_account WHERE subject = '2200'"); got != 1 {
		t.Errorf("%d accounts, want 1", got)
	}
	if got := w.count("SELECT count(*) FROM access_event"); got != 1 {
		t.Errorf("%d events, want 1", got)
	}
}

func TestANameNobodyShouldSeeIsRefusedAndChangesNothing(t *testing.T) {
	w := newWorld(t)
	in := w.signIn("2200", "Ana García")
	for name, refused := range map[string]string{
		"empty":              "",
		"spaces":             " \t\u00a0\u3000",
		"an address":         "ana@example.com",
		"with an address":    "Ana <ana@example.com>",
		"a wide at sign":     "ana\uff20example.com",
		"a small at sign":    "ana\ufe6bexample.com",
		"a blank letter":     "\u3164",
		"blank letters":      "\u115f\u1160",
		"a blank one inside": "Ana\u3164García",
		"two lines":          "Ana\nGarcía",
		"a null character":   "Ana\x00",
		"turned around":      "Ana \u202eaícraG",
		"only joiners":       "\u200d\u200c",
		"only a zero width":  "\u200b",
		"only punctuation":   "...",
		"not UTF-8":          "Ana \xff",
		"a private use rune": "Ana \ue000",
	} {
		for _, subject := range []string{"2200", "new"} {
			if _, err := w.SignIn(t.Context(), access.Account{Issuer: issuer, Subject: subject, Name: refused}); !errors.Is(err, access.ErrUnfitName) {
				t.Errorf("%s, %s: got %v, want ErrUnfitName", name, subject, err)
			}
		}
	}
	if got := w.name(in); got != "Ana García" {
		t.Errorf("name = %q, want it unchanged", got)
	}
	if _, err := w.FindPerson(t.Context(), issuer, "new"); !errors.Is(err, access.ErrNoPerson) {
		t.Errorf("a refused name left a Person: %v", err)
	}
	for _, fit := range []string{"李小龍", "Renée O'Connor-Smith", "علی\u200cرضا", "Ana 2", "नि\u200dशा"} {
		if got := w.name(w.signIn("2200", fit)); got != fit {
			t.Errorf("name = %q, want %q", got, fit)
		}
	}
}

func TestAPersonDisabledOrErasedSignsInToNothing(t *testing.T) {
	for name, end := range map[string]string{
		"disabled": "UPDATE actor SET disabled = true WHERE id = $1",
		"erased":   "UPDATE person SET display_name = NULL, deleted_at = now() WHERE id = $1",
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			org := w.organization()
			site := w.site(org)
			before := w.signIn("2200", "Ana García")
			w.grant(org, w.member(org, before.PersonID), site, never, view, edit, publish)
			w.want(before.PersonID, site, yes, yes, yes)
			w.exec(end, before.PersonID)

			after := w.signIn("2200", "Ana Pérez")

			if after != before {
				t.Errorf("signing in again = %+v, want the same Person %+v", after, before)
			}
			w.want(after.PersonID, site, none, none, none)
			if got := w.name(after); name == "erased" && got != "" {
				t.Errorf("the erased Person is called %q again", got)
			}
		})
	}
}

func TestALoginEndsWithItsEpochOrItsAccount(t *testing.T) {
	w := newWorld(t)
	in, other := w.signIn("2200", "Ana García"), w.signIn("3300", "Luis Pérez")
	wantSignedOut := func(why string, in access.Login) {
		t.Helper()
		if name, err := w.SignedIn(t.Context(), in); !errors.Is(err, access.ErrSignedOut) || name != "" {
			t.Errorf("%s: SignedIn = %q, %v, want ErrSignedOut", why, name, err)
		}
	}
	wantSignedOut("nobody's", access.Login{})
	wantSignedOut("another's account", access.Login{PersonID: in.PersonID, AccountID: other.AccountID})

	w.exec("UPDATE person SET session_epoch = session_epoch + 1 WHERE id = $1", in.PersonID)
	wantSignedOut("signed out everywhere", in)
	again := w.signIn("2200", "Ana García")
	if got := w.name(again); got != "Ana García" {
		t.Errorf("after signing in again the name is %q", got)
	}

	w.exec("UPDATE identity_account SET person_id = $1 WHERE id = $2", other.PersonID, in.AccountID)
	wantSignedOut("the account became another Person's", again)
	w.exec("DELETE FROM identity_account WHERE id = $1", other.AccountID)
	wantSignedOut("the account is gone", other)
}

func TestSigningInWithoutADatabaseIsNoAnswer(t *testing.T) {
	w := newWorld(t)
	in := w.signIn("2200", "Ana García")
	// Another change holds the lock, for longer than a sign-in waits.
	tx, err := w.sql.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	w.exec("SELECT pg_advisory_xact_lock($1)", int64(access.ChangeLock))
	w.WaitAtMost(100 * time.Millisecond)
	if got, err := w.SignIn(t.Context(), access.Account{Issuer: issuer, Subject: "new", Name: "Luis Pérez"}); err == nil || got != (access.Login{}) {
		t.Errorf("behind another change: SignIn = %+v, %v, want an error", got, err)
	}
	// Whoever is known has nothing to wait for.
	if again := w.signIn("2200", "Ana Pérez"); again != in || w.name(in) != "Ana Pérez" {
		t.Errorf("behind another change, a known account = %+v, called %q", again, w.name(in))
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}

	down := open(t, "postgres://"+database.Runtime+"@127.0.0.1:1/edity")
	down.WaitAtMost(100 * time.Millisecond)
	if got, err := down.SignIn(t.Context(), access.Account{Issuer: issuer, Subject: "2200", Name: "Ana"}); err == nil || errors.Is(err, access.ErrUnfitName) || got != (access.Login{}) {
		t.Errorf("SignIn = %+v, %v, want an error", got, err)
	}
	if _, err := down.SignedIn(t.Context(), in); err == nil || errors.Is(err, access.ErrSignedOut) {
		t.Errorf("SignedIn = %v, want an error that is not ErrSignedOut", err)
	}
}
