package main

import (
	"context"
	"flag"

	"github.com/RMYPG/edity-server/internal/access"
)

func init() {
	commands["recover"] = command{
		summary: "Give an Administrator to an Organization that has none left who can act",
		prepare: func(flags *flag.FlagSet) runFunc {
			organization, person := declareOrganization(flags), declareNewPerson(flags)
			return prepareOrder(flags, func(ctx context.Context, a *access.Access, o access.Order, account accountFunc) (access.Done, error) {
				return a.Recover(ctx, o, *organization, account(person))
			})
		},
	}
}
