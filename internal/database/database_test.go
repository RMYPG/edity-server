package database_test

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/RMYPG/edity-server/internal/database"
	"github.com/RMYPG/edity-server/internal/postgrestest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var released = []string{"0001_access", "0002_rights", "0003_connect"}

func TestMigrateAppliesEachMigrationOnce(t *testing.T) {
	conn := postgrestest.New(t).Connect(t, database.Owner)

	for _, want := range [][]string{released, nil} {
		applied, err := database.Migrate(t.Context(), conn)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(applied, want) {
			t.Errorf("applied %q, want %q", applied, want)
		}
	}
}

func TestMigrationsRunAtTheSameTimeWaitForEachOther(t *testing.T) {
	db := postgrestest.New(t)
	type result struct {
		applied []string
		err     error
	}
	results := make(chan result)
	const runs = 8
	for range runs {
		conn := db.Connect(t, database.Owner)
		go func() {
			applied, err := database.Migrate(t.Context(), conn)
			results <- result{applied, err}
		}()
	}

	var applied []string
	for range runs {
		r := <-results
		if r.err != nil {
			t.Error(r.err)
		}
		applied = append(applied, r.applied...)
	}
	slices.Sort(applied)
	if !slices.Equal(applied, released) {
		t.Errorf("together they applied %q, want each of %q once", applied, released)
	}
}

func TestAFailedMigrationLeavesNothingAndTheNextRunResumes(t *testing.T) {
	conn := postgrestest.New(t).Connect(t, database.Owner)
	files := fstest.MapFS{
		"migrations/0001_first.sql":  {Data: []byte("CREATE TABLE first()")},
		"migrations/0002_second.sql": {Data: []byte("CREATE TABLE second(); SELECT 1/0")},
	}

	if applied, err := database.MigrateFiles(t.Context(), conn, files); !slices.Equal(applied, []string{"0001_first"}) ||
		err == nil || !strings.Contains(err.Error(), "0002_second") {
		t.Errorf("applied %q and failed with %v, want 0001_first and an error naming 0002_second", applied, err)
	}
	files["migrations/0002_second.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE second()")}
	if applied, err := database.MigrateFiles(t.Context(), conn, files); err != nil || !slices.Equal(applied, []string{"0002_second"}) {
		t.Errorf("then applied %q, %v, want 0002_second", applied, err)
	}
}

func TestMigrateRefusesAnAppliedMigrationThatChanged(t *testing.T) {
	conn := postgrestest.New(t).Connect(t, database.Owner)
	files := fstest.MapFS{"migrations/0001_first.sql": {Data: []byte("CREATE TABLE first()")}}
	if _, err := database.MigrateFiles(t.Context(), conn, files); err != nil {
		t.Fatal(err)
	}

	files["migrations/0001_first.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE other()")}
	if _, err := database.MigrateFiles(t.Context(), conn, files); err == nil || !strings.Contains(err.Error(), "never changes") {
		t.Errorf("got %v, want a refusal", err)
	}
}

// An older image comes back over the tables of a newer one.
func TestMigrateLeavesANewerDatabaseAsItIs(t *testing.T) {
	conn := postgrestest.New(t).Connect(t, database.Owner)
	files := fstest.MapFS{
		"migrations/0001_first.sql":  {Data: []byte("CREATE TABLE first()")},
		"migrations/0002_second.sql": {Data: []byte("CREATE TABLE second()")},
	}
	if _, err := database.MigrateFiles(t.Context(), conn, files); err != nil {
		t.Fatal(err)
	}

	delete(files, "migrations/0002_second.sql")
	if applied, err := database.MigrateFiles(t.Context(), conn, files); err != nil || len(applied) > 0 {
		t.Errorf("applied %q, %v, want nothing", applied, err)
	}
}

func TestMigrateRefusesAGapInItsFiles(t *testing.T) {
	conn := postgrestest.New(t).Connect(t, database.Owner)

	_, err := database.MigrateFiles(t.Context(), conn, fstest.MapFS{"migrations/0002_second.sql": {}})

	if err == nil || !strings.Contains(err.Error(), "is not number 1") {
		t.Errorf("got %v, want a refusal", err)
	}
}

func TestMigrateSaysWhichRoleIsMissing(t *testing.T) {
	db := postgrestest.New(t)
	admin := db.Connect(t, postgrestest.Superuser)
	exec(t, admin, "ALTER ROLE edity_command RENAME TO edity_other")
	defer exec(t, admin, "ALTER ROLE edity_other RENAME TO edity_command")

	_, err := database.Migrate(t.Context(), db.Connect(t, database.Owner))

	if err == nil || !strings.Contains(err.Error(), "no role edity_command") {
		t.Errorf("got %v, want an error naming edity_command", err)
	}
	if tables := tables(t, admin); len(tables) > 0 {
		t.Errorf("it left the tables %q", tables)
	}
}

func TestOnlyTheOwnerMigrates(t *testing.T) {
	db := postgrestest.Migrated(t)
	for _, role := range []string{database.Runtime, database.Command, postgrestest.Superuser} {
		if _, err := database.Migrate(t.Context(), db.Connect(t, role)); err == nil || !strings.Contains(err.Error(), "only edity_owner migrates") {
			t.Errorf("as %s: got %v, want a refusal", role, err)
		}
	}
}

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
	for _, name := range released[:2] {
		path := "migrations/" + name + ".sql"
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		files[path] = &fstest.MapFile{Data: data}
	}
	if _, err := database.MigrateFiles(t.Context(), db.Connect(t, database.Owner), files); err != nil {
		t.Fatal(err)
	}
	mayConnect("before", map[string]bool{
		database.Owner: true, database.Runtime: false, database.Command: false, "metrics": true, "stranger": false})
	if got := rights(); !slices.Equal(got, before) {
		t.Errorf("before, the rights on the database are %q, want %q", got, before)
	}

	if applied, err := database.Migrate(t.Context(), db.Connect(t, database.Owner)); err != nil || !slices.Equal(applied, released[2:]) {
		t.Fatalf("applied %q, %v, want %q", applied, err, released[2:])
	}

	mayConnect("after", map[string]bool{
		database.Owner: true, database.Runtime: true, database.Command: true, "metrics": true, "stranger": false})
	after := []string{before[0], "edity_command CONNECT f", "edity_runtime CONNECT f", before[1]}
	if got := rights(); !slices.Equal(got, after) {
		t.Errorf("after, the rights on the database are %q, want %q", got, after)
	}
}

// PostgreSQL only warns about a right that isn't there to give, and a migration
// recorded as applied never runs again.
func TestMigrateFailsWhereItCantLetTheOthersConnect(t *testing.T) {
	db := postgrestest.New(t)
	admin := db.Connect(t, postgrestest.Superuser)
	exec(t, admin, `DO $$ BEGIN
		EXECUTE format('ALTER DATABASE %I OWNER TO postgres', current_database());
		EXECUTE format('GRANT CONNECT ON DATABASE %I TO edity_owner', current_database());
	END $$; GRANT CREATE ON SCHEMA public TO edity_owner`)

	applied, err := database.Migrate(t.Context(), db.Connect(t, database.Owner))

	if !slices.Equal(applied, released[:2]) || err == nil || !strings.Contains(err.Error(), "has to own the database") {
		t.Errorf("applied %q, %v, want %q and a refusal", applied, err, released[:2])
	}
}

// Every table is listed, so that a new one fails here until its migration says
// who may do what with it.
func TestTheServerAndTheCommandsCanOnlyAddToHistoryAndNames(t *testing.T) {
	db := postgrestest.Migrated(t)
	conn := db.Connect(t, database.Owner)
	const all, add, none = "SELECT INSERT UPDATE DELETE", "SELECT INSERT", ""
	want := map[string]string{
		"access_event": add, "site_slug": add, "schema_migration": none,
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
	exec(t, migrated, "DROP TABLE schema_migration")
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
