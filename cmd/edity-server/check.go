package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/config"
)

func init() {
	commands["check"] = command{
		summary: "Tell whether a Person may do something on a Site, why not, and for which Organization",
		prepare: prepareCheck,
	}
}

func prepareCheck(flags *flag.FlagSet) runFunc {
	subject := flags.String("subject", "", "the ID of the Person's account at EDITY_ZITADEL_ISSUER")
	site := flags.String("site", "", "the Site's address name, or one it had")
	action := flags.String("action", "", "view, edit or publish")

	// Both answers are the command's work done, so it exits with 0 for a no
	// too, and otherwise only when there is no answer.
	return func(ctx context.Context, getenv func(string) string, out io.Writer) error {
		issuer, err := config.Issuer(getenv)
		if err != nil {
			return err
		}
		a, pool, err := openAccess(ctx, getenv)
		if err != nil {
			return err
		}
		defer pool.Close()
		person, err := a.FindPerson(ctx, issuer, *subject)
		if err != nil {
			return fmt.Errorf("-subject: %w", err)
		}
		siteID, err := a.FindSite(ctx, *site)
		if err != nil {
			return fmt.Errorf("-site: %w", err)
		}
		d, err := a.Check(ctx, access.Actor{ID: person}, access.Action(*action), access.Site{ID: siteID})
		if err != nil {
			return err
		}
		return answer(out, struct {
			Allowed      bool          `json:"allowed"`
			Reason       access.Reason `json:"reason,omitempty"`
			Organization *uuid.UUID    `json:"organization,omitempty"`
		}{d.Allowed, d.Reason, d.OrganizationID})
	}
}
