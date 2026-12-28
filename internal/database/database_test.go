package database_test

import (
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/RMYPG/edity-server/internal/database"
	"github.com/RMYPG/edity-server/internal/postgrestest"
	"github.com/RMYPG/migrate"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The operator that creates the database takes the right to connect from
// everyone, and gives it to the role of its metrics alone.
func TestTheMigrationsLetTheServerAndTheCommandsConnect(t *testing.T) {
	db := postgrestest.New(t)
	admin := db.Connect(t, postgrestest.Superuser)
	exec(t, admin, `CREATE ROLE metrics LOGIN; CREATE ROLE stranger LOGIN;
		DO $$ BEGIN EXECUTE format('GRANT CONNECT ON DATABASE %I TO metrics', current_database()); END $$`)
	defer exec(t, admin, "DROP OWNED BY metrics; DROP ROLE metrics, stranger")
	mayConnect := func(when string, want map[string]bool) {
		t.Helper()
		for role, may := range want {
			conn, err := pgx.Connect(t.Context(), db.URL(role))
			if err == nil {
				err = conn.Close(t.Context())
			}
			var refused *pgconn.PgError
			if may && err != nil || !may && (!errors.As(err, &refused) || refused.Code != "42501") {
				t.Errorf("%s, as %s: got %v, want it to connect: %v", when, role, err, may)
			}
		}
	}
	rights := func() []string {
		return list(t, admin, `SELECT format('%s %s %s', coalesce(rolname, 'PUBLIC'), privilege_type, is_grantable)
			FROM pg_database, aclexplode(datacl) LEFT JOIN pg_roles r ON r.oid = grantee
			WHERE datname = current_database() AND grantee <> datdba`)
	}
	before := []string{"PUBLIC TEMPORARY f", "metrics CONNECT f"}

	// A database of the image before the one that lets them connect.
	files := fstest.MapFS{}
	all := names(t)
	for _, name := range all[:2] {
		files[name+".sql"] = &fstest.MapFile{Data: migration(t, name)}
	}
	up(t, db, files, all[:2])
	mayConnect("before", map[string]bool{
		database.Owner: true, database.Runtime: false, database.Command: false, "metrics": true, "stranger": false})
	if got := rights(); !slices.Equal(got, before) {
		t.Errorf("before, the rights on the database are %q, want %q", got, before)
	}

	up(t, db, database.Migrations(), all[2:])

	mayConnect("after", map[string]bool{
		database.Owner: true, database.Runtime: true, database.Command: true, "metrics": true, "stranger": false})
	after := []string{before[0], "edity_command CONNECT f", "edity_runtime CONNECT f", before[1]}
	if got := rights(); !slices.Equal(got, after) {
		t.Errorf("after, the rights on the database are %q, want %q", got, after)
	}
}

// PostgreSQL only warns about a right that isn't there to give, and a migration
// recorded as applied never runs again. The migrate command refuses to start as
// anyone but the database's owner, so this is what the file does by itself.
func TestTheMigrationFailsWhereItCantLetTheOthersConnect(t *testing.T) {
	db := postgrestest.New(t)
	exec(t, db.Connect(t, postgrestest.Superuser), `DO $$ BEGIN
		EXECUTE format('ALTER DATABASE %I OWNER TO postgres', current_database());
		EXECUTE format('GRANT CONNECT ON DATABASE %I TO edity_owner', current_database());
	END $$`)

	_, err := db.Connect(t, database.Owner).Exec(t.Context(), string(migration(t, "0003_connect")))

	if err == nil || !strings.Contains(err.Error(), "has to own the database") {
		t.Errorf("got %v, want a refusal", err)
	}
}

// Whoever creates the database creates its roles first. If they forget one, the
// migrations before the one that names it stay, and the next run goes on.
func TestTheMigrationsGoOnOnceAMissingRoleExists(t *testing.T) {
	db := postgrestest.New(t)
	admin := db.Connect(t, postgrestest.Superuser)
	exec(t, admin, "ALTER ROLE edity_command RENAME TO edity_other")
	result, err := migrate.Up(t.Context(), db.Open(t, database.Owner), database.Migrations())
	exec(t, admin, "ALTER ROLE edity_other RENAME TO edity_command")

	if !slices.Equal(result.Applied, []string{"0001_access"}) || err == nil || !strings.Contains(err.Error(), `role "edity_command" does not exist`) {
		t.Errorf("applied %q, %v, want 0001_access and an error naming edity_command", result.Applied, err)
	}
	up(t, db, database.Migrations(), names(t)[1:])
}

// names are those of the migrations, in order.
func names(t *testing.T) []string {
	t.Helper()
	files, err := fs.Glob(database.Migrations(), "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for i, file := range files {
		files[i] = strings.TrimSuffix(file, ".sql")
	}
	return files
}

// migration is the SQL of the one with this name.
func migration(t *testing.T, name string) []byte {
	t.Helper()
	data, err := fs.ReadFile(database.Migrations(), name+".sql")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// up brings db up to date with files, which has to apply want.
func up(t *testing.T, db *postgrestest.Database, files fs.FS, want []string) {
	t.Helper()
	result, err := migrate.Up(t.Context(), db.Open(t, database.Owner), files)
	if err != nil || !slices.Equal(result.Applied, want) {
		t.Fatalf("applied %q, %v, want %q", result.Applied, err, want)
	}
}

// Every table is listed, so that a new one fails here until its migration says
// who may do what with it.
func TestTheServerAndTheCommandsCanOnlyAddToHistoryAndNames(t *testing.T) {
	db := postgrestest.Migrated(t)
	conn := db.Connect(t, database.Owner)
	const all, add, none = "SELECT INSERT UPDATE DELETE", "SELECT INSERT", ""
	want := map[string]string{
		"access_event": add, "site_slug": add,
		// What was applied, which only the migrations read and write.
		"goose_db_version": none, "migration_digest": none,
		"permission": all, "actor_kind": all, "actor": all, "person": all, "identity_account": all, "organization": all,
		"member": all, "site": all, "site_organization": all, "permission_cap": all, "site_access": all,
		"grant_permission": all, "organization_access": all, "organization_grant_permission": all, "publication": all,
	}
	for _, table := range tables(t, conn) {
		if _, ok := want[table]; !ok {
			t.Errorf("nothing says what the server may do with %s", table)
		}
	}
	for table, rights := range want {
		for _, role := range []string{database.Runtime, database.Command} {
			var got string
			err := conn.QueryRow(t.Context(), `SELECT coalesce(string_agg(p, ' ' ORDER BY n), '') FROM
				unnest('{SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER,MAINTAIN}'::text[]) WITH ORDINALITY AS r(p, n)
				WHERE has_table_privilege($1, $2, p)`, role, table).Scan(&got)
			if err != nil {
				t.Fatal(err)
			}
			if got != rights {
				t.Errorf("%s has %q on %s, want %q", role, got, table, rights)
			}
		}
	}
	for _, role := range []string{database.Runtime, database.Command} {
		for _, statement := range []string{
			"UPDATE access_event SET reason = NULL", "DELETE FROM access_event", "TRUNCATE access_event",
			"UPDATE site_slug SET slug = 'x'", "DELETE FROM site_slug",
			"SELECT FROM goose_db_version", "INSERT INTO goose_db_version(version_id, is_applied) VALUES (4, true)",
			"UPDATE goose_db_version SET version_id = 4", "DELETE FROM goose_db_version",
			"SELECT FROM migration_digest", "INSERT INTO migration_digest VALUES (4, 'x')",
			"UPDATE migration_digest SET sha256 = 'x'", "DELETE FROM migration_digest",
		} {
			var refused *pgconn.PgError
			if _, err := db.Connect(t, role).Exec(t.Context(), statement); !errors.As(err, &refused) || refused.Code != "42501" {
				t.Errorf("%s, as %s: got %v, want permission denied", statement, role, err)
			}
		}
	}
}

// blocks returns the three blocks of the approved tables: the first release,
// Invitations and what comes later. testdata/tables.sql is
// .scratch/edity-access/tables.sql of RMYPG/edity.
func blocks(t *testing.T) (first, invitations, later string) {
	t.Helper()
	data, err := os.ReadFile("testdata/tables.sql")
	if err != nil {
		t.Fatal(err)
	}
	first, rest, ok := strings.Cut(string(data), "-- 2. Invitations")
	invitations, later, ok2 := strings.Cut(rest, "-- 3. Later additions")
	if !ok || !ok2 {
		t.Fatal("testdata/tables.sql has not its three blocks")
	}
	comment := "-- "
	return first, comment + invitations, comment + later
}

func TestTheMigrationsMakeTheApprovedTables(t *testing.T) {
	migrated := postgrestest.Migrated(t).Connect(t, database.Owner)
	exec(t, migrated, "DROP TABLE goose_db_version, migration_digest")
	approved := postgrestest.New(t).Connect(t, database.Owner)
	first, _, _ := blocks(t)
	exec(t, approved, first)

	got, want := schema(t, migrated), schema(t, approved)

	if extra, missing := without(got, want), without(want, got); len(extra)+len(missing) > 0 {
		t.Errorf("only in the migrations:\n%s\nonly in the approved tables:\n%s", strings.Join(extra, "\n"), strings.Join(missing, "\n"))
	}
}

func TestLaterTablesLeaveThoseOfTheFirstReleaseUnchanged(t *testing.T) {
	conn := postgrestest.Migrated(t).Connect(t, database.Owner)
	firstTables, before := tables(t, conn), schema(t, conn)
	if len(before) < 100 {
		t.Fatalf("the first release has only %d columns, keys and indexes, so this compares too little", len(before))
	}
	_, invitations, later := blocks(t)
	exec(t, conn, invitations)
	exec(t, conn, later)

	after := schema(t, conn)

	if changed := without(before, after); len(changed) > 0 {
		t.Errorf("changed or gone:\n%s", strings.Join(changed, "\n"))
	}
	var added []string
	for _, line := range without(after, before) {
		if slices.Contains(firstTables, strings.Fields(line)[1]) {
			added = append(added, line)
		}
	}
	want := []string{
		"column member accepted_as text null=t default= generated= identity=",
		"column member invited_as text null=t default= generated= identity=",
		"column organization revision bigint null=t default=0 generated= identity=",
	}
	if !slices.Equal(added, want) {
		t.Errorf("added to the first release's tables:\n%s\nwant only its three nullable columns", strings.Join(added, "\n"))
	}
}

// schema lists every column, constraint and index, one per line, sorted. Its
// second word is the table.
func schema(t *testing.T, conn *pgx.Conn) []string {
	t.Helper()
	return list(t, conn, `
		SELECT format('column %s %s %s null=%s default=%s generated=%s identity=%s', c.relname, a.attname,
			format_type(a.atttypid, a.atttypmod), NOT a.attnotnull, pg_get_expr(d.adbin, d.adrelid), a.attgenerated, a.attidentity)
		FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid LEFT JOIN pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r' AND a.attnum > 0 AND NOT a.attisdropped
		UNION ALL
		SELECT format('constraint %s %s %s', c.relname, k.conname, pg_get_constraintdef(k.oid))
		FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid WHERE c.relnamespace = 'public'::regnamespace
		UNION ALL
		SELECT format('index %s %s', tablename, indexdef) FROM pg_indexes WHERE schemaname = 'public'`)
}

func tables(t *testing.T, conn *pgx.Conn) []string {
	t.Helper()
	return list(t, conn, "SELECT tablename::text FROM pg_tables WHERE schemaname = 'public'")
}

func list(t *testing.T, conn *pgx.Conn, query string) []string {
	t.Helper()
	rows, err := conn.Query(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(lines)
	return lines
}

// without returns the lines that others lacks.
func without(lines, others []string) []string {
	return slices.DeleteFunc(slices.Clone(lines), func(line string) bool { return slices.Contains(others, line) })
}

func exec(t *testing.T, conn *pgx.Conn, sql string) {
	t.Helper()
	if _, err := conn.Exec(t.Context(), sql); err != nil {
		t.Fatal(err)
	}
}
