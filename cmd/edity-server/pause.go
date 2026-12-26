package main

import (
	"context"
	"errors"
	"flag"

	"github.com/RMYPG/edity-server/internal/access"
)

func init() {
	commands["pause"] = command{
		summary: "Stop editing and publishing on a Site, for an Organization or for all of them, and keep every Grant",
		prepare: preparePause,
	}
}

func preparePause(flags *flag.FlagSet) runFunc {
	p := declarePausable(flags)
	all := flags.Bool("all-organizations", false, "pause every Organization, as after restoring the database")
	return prepareOrder(flags, func(ctx context.Context, a *access.Access, o access.Order, _ accountFunc) (access.Done, error) {
		if !*all {
			return a.Pause(ctx, o, p())
		}
		if p() != (access.Pausable{}) {
			return access.Done{}, errors.New("-all-organizations goes without -site and -organization")
		}
		return a.PauseAll(ctx, o)
	})
}

func declarePausable(flags *flag.FlagSet) func() access.Pausable {
	organization := declareOrganization(flags)
	site := flags.String("site", "", "the Site's address name, instead of an Organization")
	return func() access.Pausable { return access.Pausable{Site: *site, Organization: *organization} }
}
