package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/config"
)

// orderFunc makes one change of access. account is an account at
// EDITY_ZITADEL_ISSUER.
type orderFunc func(ctx context.Context, a *access.Access, o access.Order, account accountFunc) (access.Done, error)

type accountFunc func(personFlags) access.Account

// prepareOrder declares the flags every command that changes access has, who
// makes the change and why, and runs order with them.
func prepareOrder(flags *flag.FlagSet, order orderFunc) runFunc {
	developer := flags.String("developer-subject", "", "the ID of your own account at EDITY_ZITADEL_ISSUER, whose Person setup created")
	reason := flags.String("reason", "", "why, kept in the history for good: no names or addresses")

	return func(ctx context.Context, getenv func(string) string, out io.Writer) error {
		issuer, err := config.Issuer(getenv)
		if err != nil {
			return err
		}
		a, pool, err := openAccess(ctx, getenv)
		if err != nil {
			return err
		}
		defer pool.Close()
		o := access.Order{Developer: access.Account{Issuer: issuer, Subject: *developer}, Reason: *reason}
		done, err := order(ctx, a, o, func(p personFlags) access.Account {
			return access.Account{Issuer: issuer, Subject: *p.subject, Name: *p.name}
		})
		if err != nil {
			return err
		}
		if err := answer(out, done); err != nil {
			return fmt.Errorf("the change was made, but its answer was lost: %w", err)
		}
		return nil
	}
}

// personFlags name the Person a command is about.
type personFlags struct{ subject, name *string }

func declarePerson(flags *flag.FlagSet) personFlags {
	return personFlags{flags.String("subject", "", "the ID of the Person's account at EDITY_ZITADEL_ISSUER"), new("")}
}

// declareNewPerson is for a command that creates the Person if there is none.
func declareNewPerson(flags *flag.FlagSet) personFlags {
	p := declarePerson(flags)
	p.name = flags.String("name", "", "the Person's name, if they are new to Edity")
	return p
}

// declareOrganization reads an identifier, because two Organizations can have
// the same name.
func declareOrganization(flags *flag.FlagSet) *uuid.UUID {
	id := new(uuid.UUID)
	flags.Func("organization", "the Organization's ID, as setup and show print it", func(text string) (err error) {
		*id, err = uuid.Parse(text)
		return err
	})
	return id
}

// declareScope reads the Sites a command gives or takes Permissions on.
func declareScope(flags *flag.FlagSet, scope *access.Scope, allSites string) {
	flags.Func("sites", `the Sites' address names, such as "shop,bakery"`, func(text string) error {
		scope.Sites = append(scope.Sites, splitList(text)...)
		return nil
	})
	flags.BoolVar(&scope.AllSites, "all-sites", false, allSites)
}

// splitList reads a list with commas.
func splitList(text string) (items []string) {
	for item := range strings.SplitSeq(text, ",") {
		items = append(items, strings.TrimSpace(item))
	}
	return items
}

func splitPermissions(text string) (permissions []access.Action) {
	for _, p := range splitList(text) {
		permissions = append(permissions, access.Action(p))
	}
	return permissions
}
