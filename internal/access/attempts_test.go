package access_test

import (
	"errors"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/database"
	"github.com/RMYPG/edity-server/internal/postgrestest"
)

const sha = "4bc931076ac8583bd8905a4c508c987877afc09d"

// byAna is an attempt of Ana's on the shop.
func (o *office) byAna() access.NewAttempt {
	return access.NewAttempt{
		ID: uuid.New(), Site: o.shop.SiteID, Actor: access.Actor{ID: o.ana}, Organization: o.shop.OrganizationID,
		Member: o.shop.MemberID, Version: "1.0.1", Parent: "the parent",
	}
}

func TestAnAttemptEndsOnceAndOneWay(t *testing.T) {
	o := newOffice(t)
	server := open(t, o.db.URL(database.Runtime))
	start := func() uuid.UUID {
		t.Helper()
		a := o.byAna()
		if err := server.StartAttempt(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	landed, failed, second, unknown := start(), start(), start(), uuid.New()
	for _, c := range []struct {
		what string
		err  error
		want error
	}{
		{"landing", server.AttemptLanded(t.Context(), landed, sha), nil},
		{"landing again", server.AttemptLanded(t.Context(), landed, sha), nil},
		{"landing elsewhere", server.AttemptLanded(t.Context(), landed, "f"+sha[1:]), access.ErrSettled},
		{"failing once landed", server.AttemptFailed(t.Context(), landed), access.ErrSettled},
		{"failing", server.AttemptFailed(t.Context(), failed), nil},
		{"failing again", server.AttemptFailed(t.Context(), failed), nil},
		{"landing once failed", server.AttemptLanded(t.Context(), failed, "f"+sha[1:]), access.ErrSettled},
		{"landing without a record", server.AttemptLanded(t.Context(), unknown, sha), access.ErrSettled},
		{"failing without a record", server.AttemptFailed(t.Context(), unknown), access.ErrSettled},
	} {
		if !errors.Is(c.err, c.want) {
			t.Errorf("%s: %v, want %v", c.what, c.err, c.want)
		}
	}
	// A commit is one attempt's alone.
	if err := server.AttemptLanded(t.Context(), second, sha); err == nil {
		t.Error("a second attempt took the first one's commit")
	}
	for id, want := range map[uuid.UUID]access.AttemptState{landed: access.Landed, failed: access.Failed, second: access.Open} {
		if got, err := o.dev.FindAttempt(t.Context(), id); err != nil || got.State != want || (got.Commit != nil) != (want == access.Landed) {
			t.Errorf("the attempt is %+v, %v, want it %s", got, err, want)
		}
	}
	if got, err := o.dev.AttemptOf(t.Context(), sha); err != nil || got.ID != landed || got.Person != o.ana || got.Organization != o.shop.OrganizationID || *got.Member != o.shop.MemberID {
		t.Errorf("the commit was made by %+v, %v, want Ana for her shop", got, err)
	}
	if _, err := o.dev.FindAttempt(t.Context(), unknown); !errors.Is(err, access.ErrNoAttempt) {
		t.Errorf("an identifier without a record: %v, want ErrNoAttempt", err)
	}
}

func TestOpenAttemptsAreThoseThatStartedAWhileAgo(t *testing.T) {
	o := newOffice(t)
	server := open(t, o.db.URL(database.Runtime))
	var ids []uuid.UUID
	for range 4 {
		a := o.byAna()
		ids = append(ids, a.ID)
		if err := server.StartAttempt(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(server.AttemptLanded(t.Context(), ids[0], sha), server.AttemptFailed(t.Context(), ids[1])); err != nil {
		t.Fatal(err)
	}
	o.exec("UPDATE publication SET started_at = started_at - interval '1 hour' WHERE id <> $1", ids[3])
	o.must(o.dev.Rename(t.Context(), asked, "shop", "boutique"))

	got, err := server.OpenAttempts(t.Context(), time.Minute)

	if err != nil || len(got) != 1 || got[0].ID != ids[2] || got[0].Parent != "the parent" ||
		!slices.Equal(got[0].Slugs, []string{"boutique", "shop"}) || time.Since(got[0].Started) < 59*time.Minute {
		t.Errorf("OpenAttempts = %+v, %v, want the third alone", got, err)
	}
}

func TestAnAttemptIsRecordedWithItsEventOrNotAtAll(t *testing.T) {
	o := newOffice(t)
	server := open(t, o.db.URL(database.Runtime))
	before := contents(t, o.sql)
	a := o.byAna()
	a.Site = uuid.New()
	if err := server.StartAttempt(t.Context(), a); err == nil {
		t.Error("it was recorded for no Site")
	}
	if after := contents(t, o.sql); !slices.Equal(before, after) {
		t.Errorf("a refused attempt left %q", after)
	}
}

func TestStartAttemptTellsWhenItCanNotKnow(t *testing.T) {
	o := newOffice(t)
	a := o.byAna()
	if err := openLossy(t, o.db.URL(database.Runtime)).StartAttempt(t.Context(), a); !errors.Is(err, access.ErrUnknownOutcome) {
		t.Errorf("got %v, want ErrUnknownOutcome", err)
	}
}

// A Publish doesn't wait for a change of access.
func TestAnAttemptWaitsForNoChange(t *testing.T) {
	o := newOffice(t)
	tx, err := o.db.Connect(t, postgrestest.Superuser).Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), "SELECT pg_advisory_xact_lock($1)", int64(0x6564697479_02)); err != nil {
		t.Fatal(err)
	}
	server := open(t, o.db.URL(database.Runtime))
	server.WaitAtMost(2 * time.Second)
	if err := server.StartAttempt(t.Context(), o.byAna()); err != nil {
		t.Errorf("StartAttempt: %v", err)
	}
}
