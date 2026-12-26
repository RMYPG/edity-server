package main

import (
	"strings"
	"testing"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/database"
	"github.com/RMYPG/edity-server/internal/postgrestest"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestWhoTellsWhoMadeACommitAndForWhom(t *testing.T) {
	db := postgrestest.Migrated(t)
	command := db.URL(database.Command)
	status, made, stderr := cli(t, command, append(setupShop, "-permissions", "publish")...)
	if status != 0 {
		t.Fatalf("setup: %d, %q", status, stderr)
	}
	pool, err := pgxpool.New(t.Context(), db.URL(database.Runtime))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	server := access.New(pool)
	id := func(name string) uuid.UUID { return uuid.MustParse(made[name].(string)) }
	start := func() uuid.UUID {
		a := access.NewAttempt{
			ID: uuid.New(), Site: id("site"), Actor: access.Actor{ID: id("administrator")},
			Organization: id("organization"), Member: id("member"), Version: "1.0.1", Parent: "p",
		}
		if err := server.StartAttempt(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	const commit, other = "4bc931076ac8583bd8905a4c508c987877afc09d", "f50d2c45e28706d25da874225f0f64770cd1ac12"
	landed, failed, open := start(), start(), start()
	if err := server.AttemptLanded(t.Context(), landed, commit); err != nil {
		t.Fatal(err)
	}
	if err := server.AttemptFailed(t.Context(), failed); err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		args []string
		// state is of a known publisher's attempt, and why of an unknown one.
		state, why string
	}{
		"a commit":                    {[]string{"-commit", commit}, "landed", ""},
		"a commit and its identifier": {[]string{"-commit", commit, "-publication", landed.String()}, "landed", ""},
		// The link counts, whatever a message says.
		"a commit with another's identifier": {[]string{"-commit", commit, "-publication", open.String()}, "landed", ""},
		"an identifier":                      {[]string{"-publication", landed.String()}, "landed", ""},
		"one that failed":                    {[]string{"-publication", failed.String()}, "failed", ""},
		"one that is open":                   {[]string{"-publication", open.String()}, "open", ""},
		"an identifier without a record":     {[]string{"-publication", uuid.New().String()}, "", "no Publish has a record of this identifier"},
		"a commit without one":               {[]string{"-commit", other, "-publication", uuid.New().String()}, "", "no Publish has a record of this identifier"},
		"a commit without a link":            {[]string{"-commit", other}, "", "no Publish is linked to this commit"},
		"a false identifier":                 {[]string{"-commit", other, "-publication", landed.String()}, "", "this commit is not its own"},
		"the identifier of an open one":      {[]string{"-commit", other, "-publication", open.String()}, "", "still open"},
	} {
		status, got, stderr := cli(t, command, append([]string{"who"}, c.args...)...)
		if status != 0 {
			t.Errorf("%s: exits %d with %q", name, status, stderr)
			continue
		}
		if c.why != "" {
			if why, _ := got["why"].(string); got["publisher"] != "unknown publisher" || !strings.Contains(why, c.why) || got["publish"] != nil {
				t.Errorf("%s: %v, want an unknown publisher, because %q", name, got, c.why)
			}
			continue
		}
		p, _ := got["publish"].(map[string]any)
		if got["publisher"] != "known" || p["state"] != c.state || p["person"] != made["administrator"] || p["organization"] != made["organization"] ||
			p["site"] != "shop" || (p["commit"] == commit) != (c.state == "landed") {
			t.Errorf("%s: %v, want Ana for her shop, %s", name, got, c.state)
		}
	}

	for want, args := range map[string][]string{
		"say which -commit or which -publication": {"who"},
		"it takes the full sha":                   {"who", "-commit", commit[:7]},
	} {
		if status, got, stderr := cli(t, command, args...); status != 1 || got != nil || !strings.Contains(stderr, want) {
			t.Errorf("%q: exits %d with %v and %q, want %q", args, status, got, stderr, want)
		}
	}
	if status, _, stderr := cli(t, "postgres://edity_command@/edity?host=/nowhere", "who", "-commit", commit); status != 1 || !strings.Contains(stderr, "looking for the attempt") {
		t.Errorf("without a database: exits %d with %q, want 1", status, stderr)
	}
}
