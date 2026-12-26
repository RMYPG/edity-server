package main

import (
	"context"
	"flag"

	"github.com/RMYPG/edity-server/internal/access"
)

func init() {
	commands["remove"] = command{
		summary: "Take a Member out of an Organization, and show what access they still have",
		prepare: func(flags *flag.FlagSet) runFunc {
			organization, person := declareOrganization(flags), declarePerson(flags)
			return prepareOrder(flags, func(ctx context.Context, a *access.Access, o access.Order, account accountFunc) (access.Done, error) {
				return a.RemoveMember(ctx, o, *organization, account(person))
			})
		},
	}
}
