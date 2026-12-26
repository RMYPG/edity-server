package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/config"
)

func init() {
	commands["setup"] = command{
		summary: "Create an Organization with its first Administrator, its Site and their Grant",
		prepare: prepareSetup,
	}
}

func prepareSetup(flags *flag.FlagSet) runFunc {
	var s access.Setup
	account := func(who string, a *access.Account) {
		flags.StringVar(&a.Subject, who+"-subject", "", "the ID of the "+who+"'s account at EDITY_ZITADEL_ISSUER")
		flags.StringVar(&a.Name, who+"-name", "", "the "+who+"'s name, if they are new to Edity")
	}
	account("developer", &s.Developer)
	account("administrator", &s.Administrator)
	flags.StringVar(&s.Organization, "organization", "", "the Organization's name")
	flags.StringVar(&s.Site, "site", "", "the Site's address name, which no other Site can ever take")
	permissions := flags.String("permissions", "", `what the Administrator may do, such as "view,edit,publish", or "none"`)
	flags.BoolVar(&s.AllSites, "all-sites", false, "give the Permissions on every Site of the Organization, the ones to come included")
	flags.StringVar(&s.Reason, "reason", "", "why, kept in the history for good: no names or addresses")

	return func(ctx context.Context, getenv func(string) string, out io.Writer) (err error) {
		if s.Permissions, err = parsePermissions(*permissions); err != nil {
			return err
		}
		issuer, err := config.Issuer(getenv)
		if err != nil {
			return err
		}
		s.Developer.Issuer, s.Administrator.Issuer = issuer, issuer
		a, pool, err := openAccess(ctx, getenv)
		if err != nil {
			return err
		}
		defer pool.Close()
		made, err := a.SetUp(ctx, s)
		if err != nil {
			return err
		}
		return answer(out, made)
	}
}

// parsePermissions reads a list with commas. None has to be said, so that a
// forgotten flag doesn't leave someone without access.
func parsePermissions(text string) ([]access.Action, error) {
	switch text {
	case "":
		return nil, fmt.Errorf(`-permissions is required: a list such as "view,edit,publish", or "none"`)
	case "none":
		return nil, nil
	}
	var permissions []access.Action
	for p := range strings.SplitSeq(text, ",") {
		permissions = append(permissions, access.Action(strings.TrimSpace(p)))
	}
	return permissions, nil
}
