package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"strings"
	"testing"

	"github.com/RMYPG/edity-server/internal/database"
	"github.com/RMYPG/edity-server/internal/postgrestest"
)

// cli runs a command against a database, as role, and returns what it answered.
func cli(t *testing.T, address string, args ...string) (status int, answer map[string]any, stderr string) {
	t.Helper()
	env := map[string]string{"EDITY_DATABASE_URL": address, "EDITY_ZITADEL_ISSUER": "https://issuer.example"}
	var out, errs bytes.Buffer
	status = runCommand(args, func(name string) string { return env[name] }, &out, &errs)
	if out.Len() > 0 {
		if err := json.Unmarshal(out.Bytes(), &answer); err != nil {
			t.Fatalf("%q answered %q: %v", args, out.String(), err)
		}
	}
	return status, answer, errs.String()
}

var setupShop = []string{
	"setup", "-reason", "their first Site", "-developer-subject", "dev", "-developer-name", "Dev",
	"-administrator-subject", "ana", "-administrator-name", "Ana", "-organization", "Ana's shop", "-site", "shop",
}

// From an empty database to an answer, as the Developer goes.
func TestFromSetupToAnAnswer(t *testing.T) {
	db := postgrestest.New(t)
	command := db.URL(database.Command)

	if status, _, stderr := cli(t, command, "check", "-subject", "ana", "-site", "shop", "-action", "view"); status != 1 {
		t.Errorf("check before the migrations exits %d, %q, want 1", status, stderr)
	}
	status, migrated, stderr := cli(t, db.URL(database.Owner), "migrate")
	if applied, _ := migrated["applied"].([]any); status != 0 || len(applied) != 3 {
		t.Fatalf("migrate: %d, %v, %q", status, migrated, stderr)
	}
	status, made, stderr := cli(t, command, append(setupShop, "-permissions", "view, edit")...)
	if status != 0 {
		t.Fatalf("setup: %d, %q", status, stderr)
	}

	for action, want := range map[string]map[string]any{
		"edit":    {"allowed": true, "organization": made["organization"]},
		"publish": {"allowed": false, "reason": "permission_denied"},
		"merge":   {"allowed": false, "reason": "permission_denied"},
	} {
		status, got, stderr := cli(t, command, "check", "-subject", "ana", "-site", "shop", "-action", action)
		if status != 0 || len(got) != len(want) || got["allowed"] != want["allowed"] || got["reason"] != want["reason"] || got["organization"] != want["organization"] {
			t.Errorf("may Ana %s: %d, %v, %q, want %v", action, status, got, stderr, want)
		}
	}
}

func TestACommandSaysWhatIsWrong(t *testing.T) {
	address := postgrestest.Migrated(t).URL(database.Command)
	if status, _, stderr := cli(t, address, append(setupShop, "-permissions", "none")...); status != 0 {
		t.Fatalf("setup: %d, %q", status, stderr)
	}
	for name, c := range map[string]struct {
		address string
		args    []string
		status  int
		want    string
	}{
		"an unknown command":   {address, []string{"serve"}, 2, `no command "serve"`},
		"an unknown flag":      {address, []string{"check", "-user", "ana"}, 2, "-user"},
		"an argument":          {address, []string{"migrate", "now"}, 2, `"now" is not a flag`},
		"no database":          {"", []string{"migrate"}, 1, "EDITY_DATABASE_URL: not set"},
		"no answer":            {"postgres://edity_command@/edity?host=/nowhere", []string{"check", "-subject", "ana", "-site", "shop", "-action", "view"}, 1, "looking for the Person"},
		"an unknown Person":    {address, []string{"check", "-subject", "luis", "-site", "shop", "-action", "view"}, 1, "no Person has this account"},
		"an unknown Site":      {address, []string{"check", "-subject", "ana", "-site", "bakery", "-action", "view"}, 1, "no Site has this address name"},
		"Permissions left out": {address, setupShop, 1, "-permissions is required"},
		"no reason":            {address, []string{"setup", "-permissions", "none"}, 1, "a reason is required"},
		"the wrong role":       {address, []string{"migrate"}, 1, "only edity_owner migrates"},
	} {
		status, answer, stderr := cli(t, c.address, c.args...)
		if status != c.status || answer != nil || !strings.Contains(stderr, c.want) {
			t.Errorf("%s: exits %d with %v and %q, want %d and %q", name, status, answer, stderr, c.status, c.want)
		}
	}
}

func TestHelpListsTheCommands(t *testing.T) {
	status, _, stderr := cli(t, "", "help")
	for name := range commands {
		if status != 0 || !strings.Contains(stderr, "\n  "+name+" ") {
			t.Errorf("help exits %d without %s:\n%s", status, name, stderr)
		}
		if status, _, stderr := cli(t, "", name, "-h"); status != 0 || !strings.Contains(stderr, "Usage of edity-server "+name) {
			t.Errorf("%s -h exits %d with %q", name, status, stderr)
		}
	}
}

func TestNoFlagOfAnyCommandCanBeGivenTwice(t *testing.T) {
	values := map[string]string{"until": "2999-01-31T18:00:00+01:00", "all-sites": "true", "all-organizations": "true"}
	for name, c := range commands {
		flags := flag.NewFlagSet(name, flag.ContinueOnError)
		c.prepare(flags)
		flags.VisitAll(func(f *flag.Flag) {
			value, ok := values[f.Name]
			if !ok {
				// Every other flag takes an identifier, or any text.
				value = "00000000-0000-4000-9000-000000000001"
			}
			given := "-" + f.Name + "=" + value
			status, answer, stderr := cli(t, "", name, given, given)
			if status != 2 || answer != nil || !strings.Contains(stderr, "-"+f.Name+": it was given twice") {
				t.Errorf("%s %s twice: exits %d with %v and %q, want 2", name, given, status, answer, stderr)
			}
		})
	}
}
