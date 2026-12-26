package main

import (
	"context"
	"flag"

	"github.com/RMYPG/edity-server/internal/access"
)

func init() {
	commands["appoint"] = command{
		summary: "Make a Person an Administrator of an Organization, a Member already or not",
		prepare: func(flags *flag.FlagSet) runFunc {
			organization, person := declareOrganization(flags), declareNewPerson(flags)
			return prepareOrder(flags, func(ctx context.Context, a *access.Access, o access.Order, account accountFunc) (access.Done, error) {
				return a.Appoint(ctx, o, *organization, account(person))
			})
		},
	}
}
