package main

import (
	"encoding/json"
	"flag"
	"slices"
	"strings"
	"testing"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/database"
	"github.com/RMYPG/edity-server/internal/postgrestest"
)

// Each command as the README writes it, in an order that works.
func TestTheDeveloperManagesAccessWithCommands(t *testing.T) {
	db := postgrestest.Migrated(t)
	address := db.URL(database.Command)
	status, made, stderr := cli(t, address, append(setupShop, "-permissions", "view,edit,publish", "-all-sites")...)
	if status != 0 {
		t.Fatalf("setup: %d, %q", status, stderr)
	}
	shop := made["organization"].(string)

	for _, step := range []struct {
		command string
		// want is in the answer, whose keys are in alphabetical order here.
		want string
	}{
		{"grant -organization SHOP -subject carmen -name Carmen -sites shop -permissions view,edit",
			`"sites":[{"organization":"SHOP","paused":false,"permissions":["edit","view"],"site":"shop"}]`},
		{"grant -organization SHOP -subject carmen -all-sites -permissions publish -until 2999-01-31T18:00:00+01:00", `"ends_at":"2999-01-31T`},
		{"revoke -organization SHOP -subject carmen -sites shop -permissions edit", `"permissions":["publish","view"],"site":"shop"}]`},
		{"revoke -organization SHOP -subject carmen -all-sites -permissions all", `"permissions":["view"],"site":"shop"}]`},
		{"appoint -organization SHOP -subject carmen", `"administrator_appointed"`},
		{"remove -organization SHOP -subject carmen", `"sites":[]`},
		{"rename -site shop -to boutique", `"site_renamed"`},
		{"pause -site shop", `"site_paused"`},
		{"resume -site boutique", `"site_resumed"`},
		{"pause -organization SHOP", `"organization_paused"`},
		{"resume -organization SHOP", `"organization_resumed"`},
		{"pause -all-organizations", `{"changes":[{"action":"organization_paused","organization":"SHOP"}]}`},
		{"pause -all-organizations", `{"changes":[]}`},
		{"erase -subject carmen", `"person_erased"`},
		// No command disables anyone yet.
		{"UPDATE actor SET disabled = true FROM member WHERE actor_id = actor.id", ""},
		{"recover -organization SHOP -subject nuria -name Nuria", `"organization_recovered"`},
	} {
		if step.want == "" {
			if _, err := db.Connect(t, database.Command).Exec(t.Context(), step.command); err != nil {
				t.Fatal(err)
			}
			continue
		}
		args := strings.Fields(strings.ReplaceAll(step.command, "SHOP", shop) + " -developer-subject dev")

		if status, answer, stderr := cli(t, address, args...); status != 1 || answer != nil || !strings.Contains(stderr, "a reason is required") {
			t.Errorf("%s, without a reason: exits %d with %v and %q", step.command, status, answer, stderr)
		}
		status, answer, stderr := cli(t, address, append(args, "-reason", "they asked")...)
		text, err := json.Marshal(answer)
		if want := strings.ReplaceAll(step.want, "SHOP", shop); err != nil || status != 0 || !strings.Contains(string(text), want) {
			t.Fatalf("%s: exits %d with %s and %q, want %s", step.command, status, text, stderr, want)
		}
	}

	for args, want := range map[string]string{
		"show":                       `"name":"Ana's shop"`,
		"show -organization " + shop: `"subjects":["nuria"]`,
		"show -subject nuria":        `"role":"administrator"`,
	} {
		status, answer, stderr := cli(t, address, strings.Fields(args)...)
		if text, err := json.Marshal(answer); err != nil || status != 0 || !strings.Contains(string(text), want) || strings.Contains(string(text), "Nuria") {
			t.Errorf("%s: exits %d with %s and %q, want %s and nobody's name", args, status, text, stderr, want)
		}
	}
}

func TestACommandThatChangesAccessSaysWhatIsWrong(t *testing.T) {
	address := postgrestest.Migrated(t).URL(database.Command)
	if status, _, stderr := cli(t, address, append(setupShop, "-permissions", "none")...); status != 0 {
		t.Fatalf("setup: %d, %q", status, stderr)
	}
	const nobody = "00000000-0000-4000-9000-000000000001"
	for args, c := range map[string]struct {
		status int
		want   string
	}{
		"grant -organization shop": {2, "-organization"},
		"grant -organization " + nobody + " -subject ana -sites shop -permissions view -until 2027-01-31": {2, "not a date with its time and time zone"},
		"grant -organization " + nobody + " -subject ana -sites shop":                                     {1, "-permissions is required"},
		"grant -subject ana -sites shop -permissions view":                                                {1, "the Organization's ID is required"},
		"revoke -organization " + nobody + " -subject ana -sites shop":                                    {1, "-permissions is required"},
		"revoke -organization " + nobody + " -subject ana -grant shop -permissions all":                   {2, "-grant"},
		"pause -all-organizations -site shop":                                                             {1, "-all-organizations goes without"},
		"resume -all-organizations":                                                                       {2, "-all-organizations"},
		"show -subject ana -organization " + nobody:                                                       {1, "either which Organization or which Person"},
		"show -organization " + nobody:                                                                    {1, "no Organization has this ID"},
		"show -subject luis":                                                                              {1, "no Person has this account"},
		"remove -organization " + nobody + " -subject ana":                                                {1, "nothing was changed: no Organization has this ID"},
	} {
		words := strings.Fields(args)
		if words[0] != "show" {
			words = append(words, "-developer-subject", "dev", "-reason", "they asked")
		}
		status, answer, stderr := cli(t, address, words...)
		if status != c.status || answer != nil || !strings.Contains(stderr, c.want) {
			t.Errorf("%s: exits %d with %v and %q, want %d and %q", args, status, answer, stderr, c.status, c.want)
		}
	}
}

func TestSitesCanBeNamedInOneFlagOrSeveral(t *testing.T) {
	flags := flag.NewFlagSet("", flag.ContinueOnError)
	var scope access.Scope
	declareScope(flags, &scope, "")

	err := flags.Parse([]string{"-sites", "shop, bakery", "-sites", "annex"})

	if err != nil || !slices.Equal(scope.Sites, []string{"shop", "bakery", "annex"}) {
		t.Errorf("got %q, %v, want the three", scope.Sites, err)
	}
}
