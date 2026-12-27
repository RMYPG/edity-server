package database_test

import (
	"bytes"
	"database/sql"
	"os"
	osexec "os/exec"
	"strings"
	"testing"

	"github.com/RMYPG/edity-server/internal/database"
	"github.com/RMYPG/edity-server/internal/postgrestest"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

// The migrations may move to goose later, and an applied file can't change any
// more, so each has to be one that goose runs, to the same end.
func TestGooseMakesTheSameDatabase(t *testing.T) {
	byGoose := postgrestest.New(t)
	db, err := sql.Open("pgx", byGoose.URL(database.Owner))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS("migrations"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := provider.Up(t.Context()); err != nil {
		t.Fatalf("goose can't run the migrations. Each file starts with \"-- +goose Up\", has no Down, and has "+
			"\"-- +goose StatementBegin\" and \"-- +goose StatementEnd\" around a statement with semicolons inside: %v", err)
	}

	got, want := dump(t, byGoose), dump(t, postgrestest.Migrated(t))
	if !strings.Contains(want, "CREATE TABLE public.site ") || !strings.Contains(want, "GRANT CONNECT ON DATABASE") {
		t.Fatalf("the dump lacks the tables or the rights, so this compares too little:\n%s", want)
	}
	if got != want {
		g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
		t.Errorf("only in goose's database:\n%s\nonly in edity-server's:\n%s\nor the same lines in another order",
			strings.Join(without(g, w), "\n"), strings.Join(without(w, g), "\n"))
	}
}

// dump is everything in db, its own rights included, but the record of the
// migrations that each tool keeps.
func dump(t *testing.T, db *postgrestest.Database) string {
	t.Helper()
	var name string
	if err := db.Connect(t, database.Owner).QueryRow(t.Context(), "SELECT current_database()").Scan(&name); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	// The key would be another one each time.
	cmd := osexec.CommandContext(t.Context(), "pg_dump", "--create", "--restrict-key=same",
		"--exclude-table=schema_migration", "--exclude-table=goose_db_version", db.URL(database.Owner))
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		t.Fatalf("pg_dump: %v\n%s", err, &errs)
	}
	return strings.ReplaceAll(out.String(), name, "edity")
}
