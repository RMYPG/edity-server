package main

import (
	"context"
	"flag"

	"github.com/RMYPG/edity-server/internal/access"
)

func init() {
	commands["erase"] = command{
		summary: "Erase a Person's name, accounts and access for good, and keep their past actions without a name",
		prepare: func(flags *flag.FlagSet) runFunc {
			person := declarePerson(flags)
			return prepareOrder(flags, func(ctx context.Context, a *access.Access, o access.Order, account accountFunc) (access.Done, error) {
				return a.Erase(ctx, o, account(person))
			})
		},
	}
}
