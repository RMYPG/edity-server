package main

import (
	"context"
	"errors"
	"flag"
	"time"

	"github.com/RMYPG/edity-server/internal/access"
)

func init() {
	commands["grant"] = command{
		summary: "Give a Person Permissions on some Sites or all, for good or until a date",
		prepare: prepareGrant,
	}
}

func prepareGrant(flags *flag.FlagSet) runFunc {
	var g access.Giving
	organization, person := declareOrganization(flags), declareNewPerson(flags)
	declareScope(flags, &g.Scope, "give them on every Site of the Organization, the ones to come included")
	permissions := flags.String("permissions", "", `what the Person may do, such as "view,edit,publish"`)
	flags.Func("until", `when they end, such as "2027-01-31T18:00:00+01:00" (default never)`, func(text string) error {
		end, err := time.Parse(time.RFC3339, text)
		if err != nil {
			return errors.New("not a date with its time and time zone")
		}
		g.EndsAt = &end
		return nil
	})
	return prepareOrder(flags, func(ctx context.Context, a *access.Access, o access.Order, account accountFunc) (access.Done, error) {
		g.Organization, g.Person = *organization, account(person)
		if *permissions == "" {
			return access.Done{}, errors.New(`-permissions is required: a list such as "view,edit,publish"`)
		}
		g.Permissions = splitPermissions(*permissions)
		return a.Give(ctx, o, g)
	})
}
