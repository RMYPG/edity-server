package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/github"
)

func init() {
	commands["who"] = command{
		summary: "Tell who made a Publish's commit, and for which Organization",
		prepare: prepareWho,
	}
}

// whoAnswer is what the who command prints. It exits with 0 for an unknown
// publisher too, and otherwise only when there is no answer.
type whoAnswer struct {
	// Publisher is "known" or "unknown publisher".
	Publisher string `json:"publisher"`
	// Why is why the publisher is unknown.
	Why     string          `json:"why,omitempty"`
	Publish *access.Attempt `json:"publish,omitempty"`
}

func prepareWho(flags *flag.FlagSet) runFunc {
	commit := flags.String("commit", "", "the full sha of a commit on a Site's main")
	var publication uuid.UUID
	flags.Func("publication", "the identifier in a commit's Edity-Publication trailer", func(text string) (err error) {
		publication, err = uuid.Parse(text)
		return err
	})

	return func(ctx context.Context, getenv func(string) string, out io.Writer) error {
		if *commit == "" && publication == uuid.Nil() {
			return errors.New("say which -commit or which -publication")
		}
		if *commit != "" && !github.IsSHA(*commit) {
			return errors.New("-commit: it takes the full sha, of 40 lowercase hexadecimal digits")
		}
		a, pool, err := openAccess(ctx, getenv)
		if err != nil {
			return err
		}
		defer pool.Close()
		found, err := whoMade(ctx, a, *commit, publication)
		if err != nil {
			return err
		}
		return answer(out, found)
	}
}

// whoMade answers for commit by the link the server made, and never by the
// identifier the commit carries, which anyone can write in a commit of theirs.
// The identifier only tells why there is no link.
func whoMade(ctx context.Context, a *access.Access, commit string, publication uuid.UUID) (whoAnswer, error) {
	if commit != "" {
		t, err := a.AttemptOf(ctx, commit)
		if err == nil {
			return whoAnswer{Publisher: "known", Publish: &t}, nil
		}
		if !errors.Is(err, access.ErrNoAttempt) {
			return whoAnswer{}, err
		}
		if publication == uuid.Nil() {
			return unknownPublisher("no Publish is linked to this commit: if its message has an Edity-Publication trailer, give that identifier as -publication too"), nil
		}
	}
	t, err := a.FindAttempt(ctx, publication)
	switch {
	case errors.Is(err, access.ErrNoAttempt):
		return unknownPublisher("no Publish has a record of this identifier"), nil
	case err != nil:
		return whoAnswer{}, err
	case commit == "":
		return whoAnswer{Publisher: "known", Publish: &t}, nil
	case t.State == access.Open:
		return unknownPublisher("the Publish with this identifier is still open: the server has yet to find its commit, and the identifier alone doesn't prove that this is it"), nil
	default:
		return unknownPublisher(fmt.Sprintf("the Publish with this identifier %s, and this commit is not its own", t.State)), nil
	}
}

func unknownPublisher(why string) whoAnswer {
	return whoAnswer{Publisher: "unknown publisher", Why: why}
}
