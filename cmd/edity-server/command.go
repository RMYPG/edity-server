package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/config"
	"github.com/jackc/pgx/v5/pgxpool"
)

// command is a subcommand: edity-server <name> <flags>.
type command struct {
	// summary is one line for the list of commands.
	summary string
	// prepare declares the command's flags and returns what to run once they
	// are read.
	prepare func(*flag.FlagSet) runFunc
}

// runFunc does a command's work and writes its answer to out. An error it
// returns is printed for it.
type runFunc func(ctx context.Context, getenv func(string) string, out io.Writer) error

// commands are the subcommands by name. Each file that holds one adds it in
// its init, so that a new command is a new file.
var commands = map[string]command{}

// runCommand runs the subcommand that args name and returns the exit status:
// 0 when it did its work, 1 when it couldn't and 2 when it was called wrongly.
func runCommand(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	name, args := args[0], args[1:]
	c, ok := commands[name]
	if !ok {
		_, _ = fmt.Fprintln(stderr, "With no argument, edity-server serves. Its commands, each with -h for its flags:")
		for _, name := range slices.Sorted(maps.Keys(commands)) {
			_, _ = fmt.Fprintf(stderr, "  %-10s %s\n", name, commands[name].summary)
		}
		if name == "help" || name == "-h" || name == "--help" {
			return 0
		}
		_, _ = fmt.Fprintf(stderr, "edity-server: there is no command %q\n", name)
		return 2
	}

	flags := flag.NewFlagSet("edity-server "+name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	run := c.prepare(flags)
	refuseRepeats(flags)
	// Parse prints what is wrong itself.
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return 2
	}
	if flags.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "edity-server %s: %q is not a flag\n", name, flags.Arg(0))
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, getenv, stdout); err != nil {
		_, _ = fmt.Fprintf(stderr, "edity-server %s: %v\n", name, err)
		return 1
	}
	return 0
}

// refuseRepeats makes each flag work once. The flag package keeps the last of
// several without a word, so that -permissions edit -permissions publish would
// leave out edit.
func refuseRepeats(flags *flag.FlagSet) {
	declared := map[string]flag.Value{}
	flags.VisitAll(func(f *flag.Flag) {
		declared[f.Name] = f.Value
		f.Value = &once{Value: f.Value}
	})
	flags.Usage = func() {
		// What the help says of a flag depends on the type of its value.
		flags.VisitAll(func(f *flag.Flag) { f.Value = declared[f.Name] })
		_, _ = fmt.Fprintf(flags.Output(), "Usage of %s:\n", flags.Name())
		flags.PrintDefaults()
	}
}

// once is the value of a flag that can be given once.
type once struct {
	flag.Value
	given bool
}

func (o *once) Set(text string) error {
	if o.given {
		return errors.New("it was given twice")
	}
	o.given = true
	return o.Value.Set(text)
}

// IsBoolFlag lets a flag that needs no value go on without one.
func (o *once) IsBoolFlag() bool {
	b, ok := o.Value.(interface{ IsBoolFlag() bool })
	return ok && b.IsBoolFlag()
}

// openAccess is for the commands that ask about access or change it. The
// caller closes the pool.
func openAccess(ctx context.Context, getenv func(string) string) (*access.Access, *pgxpool.Pool, error) {
	cfg, err := config.Database(getenv)
	if err != nil {
		return nil, nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	return access.New(pool), pool, nil
}

// answer prints what a command found or did, as JSON.
func answer(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
