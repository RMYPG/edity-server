// Package postgrestest gives a test a database of its own on a real
// PostgreSQL, the one mise.toml pins. The first test of a package that asks
// for one starts a PostgreSQL server for that package's tests, which listens
// only on a Unix socket in a temporary directory. It stops, and its files go,
// when the test process ends, however it ends.
//
// Its roles are those of Edity's database, which the platform creates, not a
// migration. A database starts with the rights that the platform's operator,
// CloudNativePG, leaves it: unlike PostgreSQL's own default, none of those
// roles may connect to it but its owner. Only tests import it, and only
// from a package's external tests when that package is internal/database.
package postgrestest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/RMYPG/edity-server/internal/database"
	"github.com/RMYPG/migrate"
	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib" // The driver that migrate.Up runs on.
)

// Superuser is the role initdb makes. No role of Edity's is one, so a test
// uses it only for what the platform does.
const Superuser = "postgres"

// startTimeout is how long PostgreSQL may take to answer, on a machine that
// runs every package's tests at once.
const startTimeout = time.Minute

// A Database is one test's own.
type Database struct {
	server *server
	name   string
}

// New returns an empty database that belongs to database.Owner, and drops it
// when the test ends. A test that needs the tables asks for Migrated.
func New(t testing.TB) *Database {
	t.Helper()
	return running(t).create(t, "template0")
}

// Migrated is New with every migration applied.
func Migrated(t testing.TB) *Database {
	t.Helper()
	s := running(t)
	// Migrated once and copied, which is quicker than migrating each.
	if err := s.template(); err != nil {
		t.Fatalf("migrating the tests' database: %v", err)
	}
	return s.create(t, migrated)
}

func running(t testing.TB) *server {
	t.Helper()
	s, err := started()
	if err != nil {
		t.Fatalf("starting PostgreSQL: %v", err)
	}
	return s
}

func (s *server) create(t testing.TB, template string) *Database {
	t.Helper()
	// A name that SQL has to quote, since no migration may count on another.
	db := &Database{server: s, name: fmt.Sprintf("test-%d", s.databases.Add(1))}
	if err := s.createDatabase(db.name, template); err != nil {
		t.Fatalf("creating the test's database: %v", err)
	}
	t.Cleanup(func() {
		// Forced, since a failed test may leave a connection open.
		if err := s.exec(fmt.Sprintf("DROP DATABASE %s WITH (FORCE)", quoted(db.name))); err != nil {
			t.Errorf("dropping the test's database: %v", err)
		}
	})
	return db
}

// createDatabase makes a database that belongs to database.Owner: a copy of
// template, with the same rights, or an empty one from template0.
func (s *server) createDatabase(name, template string) error {
	rights := fmt.Sprintf("REVOKE CONNECT ON DATABASE %s FROM PUBLIC", quoted(name))
	if template != "template0" {
		// PostgreSQL leaves a database's own rights out of a copy.
		rights = fmt.Sprintf(`UPDATE pg_database SET datacl = (SELECT datacl FROM pg_database WHERE datname = '%s')
			WHERE datname = '%s'`, template, name)
	}
	return s.exec(fmt.Sprintf("CREATE DATABASE %s OWNER %s TEMPLATE %s", quoted(name), database.Owner, quoted(template)), rights)
}

func quoted(name string) string { return pgx.Identifier{name}.Sanitize() }

// Open is Connect for what takes a *sql.DB, as migrate.Up does.
func (db *Database) Open(t testing.TB, role string) *sql.DB {
	t.Helper()
	conns, err := sql.Open("pgx", db.URL(role))
	if err != nil {
		t.Fatalf("connecting as %s: %v", role, err)
	}
	t.Cleanup(func() { _ = conns.Close() })
	return conns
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
	// template makes the database Migrated copies, once.
	template func() error
}

// migrated is the database Migrated copies. Nothing stays connected to it,
// which would keep it from being copied.
const migrated = "migrated"

func (s *server) migrate() error {
	if err := s.createDatabase(migrated, "template0"); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	db, err := sql.Open("pgx", s.url(database.Owner, migrated))
	if err != nil {
		return err
	}
	_, err = migrate.Up(ctx, db, database.Migrations())
	return errors.Join(err, db.Close())
}

// started starts PostgreSQL once in the life of the test process.
var started = sync.OnceValues(start)

func start() (*server, error) {
	dir, err := os.MkdirTemp(socketRoot(), "edity-pg-")
	if err != nil {
		return nil, err
	}
	s := &server{dir: dir}
	s.template = sync.OnceValue(s.migrate)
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
		"--username", Superuser, "--auth", "trust", "--encoding", "UTF8", "--no-locale", "--no-sync")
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
	return s.exec(fmt.Sprintf("CREATE ROLE %s LOGIN; CREATE ROLE %s LOGIN; CREATE ROLE %s LOGIN",
		database.Owner, database.Runtime, database.Command),
		"REVOKE CONNECT ON DATABASE postgres, template1 FROM PUBLIC")
}

func (s *server) url(role, name string) string {
	return (&url.URL{
		Scheme: "postgres", User: url.User(role), Path: "/" + name,
		RawQuery: url.Values{"host": {s.dir}}.Encode(),
	}).String()
}

// exec runs statements as the superuser, one after another.
func (s *server) exec(statements ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	conn, err := pgx.Connect(ctx, s.url(Superuser, "postgres"))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(ctx) }()
	for _, statement := range statements {
		if _, err := conn.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}
