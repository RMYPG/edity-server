package main

import (
	"context"
	"flag"

	"github.com/RMYPG/edity-server/internal/access"
)

func init() {
	commands["resume"] = command{
		summary: "End the pause of a Site or an Organization, with every Grant as it was",
		prepare: func(flags *flag.FlagSet) runFunc {
			p := declarePausable(flags)
			return prepareOrder(flags, func(ctx context.Context, a *access.Access, o access.Order, _ accountFunc) (access.Done, error) {
				return a.Resume(ctx, o, p())
			})
		},
	}
}
