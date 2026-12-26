package main

import (
	"context"
	"errors"
	"flag"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
)

func init() {
	commands["revoke"] = command{
		summary: "Remove a Member's Permissions on some Sites, on all or in one Grant, and show what they still have",
		prepare: prepareRevoke,
	}
}

func prepareRevoke(flags *flag.FlagSet) runFunc {
	var t access.Taking
	organization, person := declareOrganization(flags), declarePerson(flags)
	declareScope(flags, &t.Scope, "remove what was given on all Sites at once, and nothing that was given on single ones")
	flags.Func("grant", "the ID of one Grant, as show prints it, instead of Sites", func(text string) error {
		id, err := uuid.Parse(text)
		t.Grant = &id
		return err
	})
	permissions := flags.String("permissions", "", `what to remove, such as "publish", or "all"`)
	return prepareOrder(flags, func(ctx context.Context, a *access.Access, o access.Order, account accountFunc) (access.Done, error) {
		t.Organization, t.Person = *organization, account(person)
		switch *permissions {
		case "":
			return access.Done{}, errors.New(`-permissions is required: a list such as "edit,publish", or "all"`)
		case "all":
			t.Everything = true
		default:
			t.Permissions = splitPermissions(*permissions)
		}
		return a.Take(ctx, o, t)
	})
}
