package postgrestest_test

import (
	"testing"

	"github.com/RMYPG/edity-server/internal/database"
	"github.com/RMYPG/edity-server/internal/postgrestest"
	"github.com/RMYPG/migrate"
)

func TestTheDatabaseIsPostgreSQL18(t *testing.T) {
	conn := postgrestest.New(t).Connect(t, database.Owner)

	var version int
	if err := conn.QueryRow(t.Context(), "SELECT current_setting('server_version_num')::int").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version/10000 != 18 {
		t.Errorf("server_version_num is %d, and Edity's database is PostgreSQL 18", version)
	}
}

func TestEachTestHasADatabaseOfItsOwn(t *testing.T) {
	for range 2 {
		conn := postgrestest.New(t).Connect(t, database.Owner)
		// Fails in a database that already has the table.
		if _, err := conn.Exec(t.Context(), "CREATE TABLE mine()"); err != nil {
			t.Error(err)
		}
	}
}

// Rights that only a test's role had would hide one that a migration forgets.
func TestNoRoleHasMoreRightsThanThePlatformGivesIt(t *testing.T) {
	conn := postgrestest.New(t).Connect(t, database.Owner)
	for role, owns := range map[string]bool{database.Owner: true, database.Runtime: false, database.Command: false} {
		var super, creates, connects, elsewhere bool
		err := conn.QueryRow(t.Context(), `SELECT rolsuper, has_schema_privilege(rolname, 'public', 'CREATE'),
			has_database_privilege(rolname, current_database(), 'CONNECT'),
			has_database_privilege(rolname, 'postgres', 'CONNECT') OR has_database_privilege(rolname, 'template1', 'CONNECT')
			FROM pg_roles WHERE rolname = $1`, role).Scan(&super, &creates, &connects, &elsewhere)
		if err != nil {
			t.Fatal(err)
		}
		if super || creates != owns || connects != owns || elsewhere {
			t.Errorf("%s: superuser %v, may create tables %v, connect %v, connect to PostgreSQL's own databases %v; want false, %v, %v, false",
				role, super, creates, connects, elsewhere, owns, owns)
		}
	}
}

// PostgreSQL leaves a database's own rights out of its copies.
func TestAMigratedDatabaseHasTheRightsTheMigrationsGive(t *testing.T) {
	const rights = "SELECT datacl::text FROM pg_database WHERE datname = current_database()"
	db := postgrestest.New(t)
	if _, err := migrate.Up(t.Context(), db.Open(t, database.Owner), database.Migrations()); err != nil {
		t.Fatal(err)
	}
	made := db.Connect(t, database.Owner)
	var want, got string
	if err := made.QueryRow(t.Context(), rights).Scan(&want); err != nil {
		t.Fatal(err)
	}
	if err := postgrestest.Migrated(t).Connect(t, database.Owner).QueryRow(t.Context(), rights).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("Migrated has the rights %s, and a migrated database %s", got, want)
	}
}
