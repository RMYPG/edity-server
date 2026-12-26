package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/config"
)

func init() {
	commands["show"] = command{
		summary: "List every Organization with its Sites and Members, or one of them, or what one Person has",
		prepare: prepareShow,
	}
}

func prepareShow(flags *flag.FlagSet) runFunc {
	organization := declareOrganization(flags)
	subject := flags.String("subject", "", "the ID of a Person's account at EDITY_ZITADEL_ISSUER, to show only what they have")

	return func(ctx context.Context, getenv func(string) string, out io.Writer) error {
		var one *uuid.UUID
		if *organization != uuid.Nil() {
			one = organization
		}
		if one != nil && *subject != "" {
			return errors.New("say either which Organization or which Person")
		}
		issuer, err := config.Issuer(getenv)
		if err != nil {
			return err
		}
		a, pool, err := openAccess(ctx, getenv)
		if err != nil {
			return err
		}
		defer pool.Close()
		if *subject != "" {
			held, err := a.PersonAccess(ctx, issuer, *subject)
			if err != nil {
				return fmt.Errorf("-subject: %w", err)
			}
			return answer(out, held)
		}
		all, err := a.Organizations(ctx, one)
		if err != nil {
			return err
		}
		return answer(out, struct {
			Organizations []access.OrganizationAccess `json:"organizations"`
		}{all})
	}
}
