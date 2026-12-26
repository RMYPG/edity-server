package main

import (
	"context"
	"flag"

	"github.com/RMYPG/edity-server/internal/access"
)

func init() {
	commands["rename"] = command{
		summary: "Give a Site another address name, and keep the one it had for it alone",
		prepare: func(flags *flag.FlagSet) runFunc {
			site := flags.String("site", "", "the Site's address name, or one it had")
			to := flags.String("to", "", "the new one, which no other Site can ever take")
			return prepareOrder(flags, func(ctx context.Context, a *access.Access, o access.Order, _ accountFunc) (access.Done, error) {
				return a.Rename(ctx, o, *site, *to)
			})
		},
	}
}
