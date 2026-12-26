// Package postgrestest gives a test a database of its own on a real
// PostgreSQL, the one mise.toml pins. The first test of a package that asks
// for one starts a PostgreSQL server for that package's tests, which listens
// only on a Unix socket in a temporary directory. It stops, and its files go,
// when the test process ends, however it ends.
//
// Its roles are those of Edity's database, which are not Edity's to create:
// the platform does.
// Only tests import it.
package postgrestest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The roles of Edity's database. The server and the Developer's commands run
// as the last two, whose rights the migrations give.
const (
	Owner   = "edity_owner"
	Runtime = "edity_runtime"
	Command = "edity_command"
)

// superuser is the role initdb makes. No role of Edity's is one.
const superuser = "postgres"

// startTimeout is how long PostgreSQL may take to answer, on a machine that
// runs every package's tests at once.
const startTimeout = time.Minute

// A Database is one test's own.
type Database struct {
	server *server
	name   string
}

// New returns an empty database that belongs to Owner, and drops it when the
// test ends.
func New(t testing.TB) *Database {
	t.Helper()
	s, err := started()
	if err != nil {
		t.Fatalf("starting PostgreSQL: %v", err)
	}
	db := &Database{server: s, name: fmt.Sprintf("test_%d", s.databases.Add(1))}
	if err := s.exec(fmt.Sprintf("CREATE DATABASE %s OWNER %s TEMPLATE template0", db.name, Owner)); err != nil {
		t.Fatalf("creating the test's database: %v", err)
	}
	t.Cleanup(func() {
		// Forced, since a failed test may leave a connection open.
		if err := s.exec(fmt.Sprintf("DROP DATABASE %s WITH (FORCE)", db.name)); err != nil {
			t.Errorf("dropping the test's database: %v", err)
		}
	})
	return db
}

// URL is the address of the database for role, as EDITY_DATABASE_URL holds it.
func (db *Database) URL(role string) string { return db.server.url(role, db.name) }

// Connect returns a connection as role that closes when the test ends.
func (db *Database) Connect(t testing.TB, role string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), db.URL(role))
	if err != nil {
		t.Fatalf("connecting as %s: %v", role, err)
	}
	// The test's own context is done by then.
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// server is a running PostgreSQL.
type server struct {
	// dir holds its files and its socket.
	dir string
	// alive is the end of a pipe that only this process holds. See run.
	alive     io.Closer
	databases atomic.Int64
}

// started starts PostgreSQL once in the life of the test process.
var started = sync.OnceValues(start)

func start() (*server, error) {
	dir, err := os.MkdirTemp(socketRoot(), "edity-pg-")
	if err != nil {
		return nil, err
	}
	s := &server{dir: dir}
	if err := s.run(); err != nil {
		if s.alive != nil {
			_ = s.alive.Close()
		}
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	return s, nil
}

// socketRoot is the temporary directory, unless its path is too long: a Unix
// socket's fits in about 100 bytes.
func socketRoot() string {
	if dir := os.TempDir(); len(dir) <= 60 {
		return dir
	}
	return "/tmp"
}

// supervise runs PostgreSQL until its standard input ends, which happens when
// the test process ends, even killed or out of time. A test's own clean-up
// would not run then, and PostgreSQL would outlive it.
const supervise = `
postgres -D "$1/data" -k "$1" \
  -c listen_addresses= -c max_connections=200 -c shared_buffers=32MB \
  -c fsync=off -c synchronous_commit=off -c full_page_writes=off \
  >"$1/log" 2>&1 </dev/null &
read -r _
kill -QUIT $!
wait
rm -rf "$1"
`

func (s *server) run() error {
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	if _, err := exec.LookPath("initdb"); err != nil {
		return fmt.Errorf("%w: run the tests through mise, which installs PostgreSQL", err)
	}
	initdb := exec.CommandContext(ctx, "initdb", "--pgdata", filepath.Join(s.dir, "data"), //nolint:gosec // The directory is ours.
		"--username", superuser, "--auth", "trust", "--encoding", "UTF8", "--no-locale", "--no-sync")
	if out, err := initdb.CombinedOutput(); err != nil {
		return fmt.Errorf("initdb: %w\n%s", err, out)
	}

	// It must outlive ctx, and this function.
	supervisor := exec.CommandContext(context.Background(), "sh", "-c", supervise, "sh", s.dir) //nolint:gosec // The directory is ours.
	// Its own process group: Ctrl-C ends the tests, and their end ends it.
	supervisor.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	alive, err := supervisor.StdinPipe()
	if err != nil {
		return err
	}
	s.alive = alive
	if err := supervisor.Start(); err != nil {
		return err
	}

	for {
		err := s.exec("SELECT 1")
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			log, _ := os.ReadFile(filepath.Join(s.dir, "log"))
			return fmt.Errorf("no answer after %v: %w\n%s", startTimeout, err, log)
		case <-time.After(50 * time.Millisecond):
		}
	}
	return s.exec(fmt.Sprintf("CREATE ROLE %s LOGIN; CREATE ROLE %s LOGIN; CREATE ROLE %s LOGIN", Owner, Runtime, Command))
}

func (s *server) url(role, database string) string {
	return (&url.URL{
		Scheme: "postgres", User: url.User(role), Path: "/" + database,
		RawQuery: url.Values{"host": {s.dir}}.Encode(),
	}).String()
}

// exec runs statements as the superuser, each in a transaction of its own.
func (s *server) exec(statements string) error {
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	conn, err := pgx.Connect(ctx, s.url(superuser, "postgres"))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(ctx) }()
	for statement := range strings.SplitSeq(statements, ";") {
		if _, err := conn.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}
