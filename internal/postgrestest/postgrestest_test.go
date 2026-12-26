package postgrestest_test

import (
	"testing"

	"github.com/RMYPG/edity-server/internal/database"
	"github.com/RMYPG/edity-server/internal/postgrestest"
)

func TestTheDatabaseIsPostgreSQL18(t *testing.T) {
	conn := postgrestest.New(t).Connect(t, database.Runtime)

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
	db := postgrestest.New(t)
	for role, owns := range map[string]bool{database.Owner: true, database.Runtime: false, database.Command: false} {
		var super, creates bool
		err := db.Connect(t, role).QueryRow(t.Context(),
			"SELECT rolsuper, has_schema_privilege('public', 'CREATE') FROM pg_roles WHERE rolname = current_user").Scan(&super, &creates)
		if err != nil {
			t.Fatal(err)
		}
		if super || creates != owns {
			t.Errorf("%s: superuser %v, may create tables %v; want false, %v", role, super, creates, owns)
		}
	}
}
