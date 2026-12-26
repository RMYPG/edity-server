// Package database holds the tables of Edity's own database, which say who may
// do what on which Site, and brings a database up to date with them.
//
// The database only ever gains: a migration adds tables, rows, nullable columns
// or rights and never takes away or changes what is there, so that the previous
// image of the server still runs on the new tables. A migration that was
// released is never edited.
package database

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/jackc/pgx/v5"
)

// The roles of the database, which the platform creates.
const (
	// Owner owns the tables. Only Migrate runs as it.
	Owner = "edity_owner"
	// Runtime is the server's, and Command the Developer's commands'. The
	// migrations give both their rights.
	Runtime = "edity_runtime"
	Command = "edity_command"
)

// migrationLock is the advisory lock that lets one Migrate run at a time.
const migrationLock = 0x6564697479_01

//go:embed migrations/*.sql
var files embed.FS

type migration struct {
	version int
	name    string
	sql     string
}

// digest tells whether a migration is the one that was applied.
func (m migration) digest() string {
	sum := sha256.Sum256([]byte(m.sql))
	return hex.EncodeToString(sum[:])
}

// migrations reads the embedded files, named 0001_<name>.sql and on, in order
// and with no gap.
func migrations(files fs.FS) ([]migration, error) {
	paths, err := fs.Glob(files, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	var all []migration
	for i, path := range paths {
		name := strings.TrimSuffix(strings.TrimPrefix(path, "migrations/"), ".sql")
		if !strings.HasPrefix(name, fmt.Sprintf("%04d_", i+1)) {
			return nil, fmt.Errorf("the migration %s is not number %d", name, i+1)
		}
		sql, err := fs.ReadFile(files, path)
		if err != nil {
			return nil, err
		}
		all = append(all, migration{version: i + 1, name: name, sql: string(sql)})
	}
	return all, nil
}

// Migrate applies the migrations the database behind conn does not have yet,
// each in a transaction of its own, and returns their names. Run twice at
// once, the second waits for the first. A database a newer image has migrated
// further is left as it is, so an older image can come back.
func Migrate(ctx context.Context, conn *pgx.Conn) ([]string, error) {
	return migrate(ctx, conn, files)
}

func migrate(ctx context.Context, conn *pgx.Conn, files fs.FS) ([]string, error) {
	all, err := migrations(files)
	if err != nil {
		return nil, err
	}
	if err := checkRoles(ctx, conn); err != nil {
		return nil, err
	}
	var applied []string
	for _, m := range all {
		var added bool
		err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) (err error) {
			added, err = m.apply(ctx, tx)
			return err
		})
		if err != nil {
			return applied, fmt.Errorf("migration %s: %w", m.name, err)
		}
		if added {
			applied = append(applied, m.name)
		}
	}
	return applied, nil
}

// checkRoles refuses to start as a role that would own the tables in Owner's
// place, or without the roles the migrations give rights to.
func checkRoles(ctx context.Context, conn *pgx.Conn) error {
	var user string
	var missing []string
	err := conn.QueryRow(ctx, `SELECT current_user::text,
		ARRAY(SELECT name FROM unnest($1::text[]) AS name WHERE to_regrole(name) IS NULL)`,
		[]string{Owner, Runtime, Command}).Scan(&user, &missing)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("the database has no role %s: whoever creates the database creates its roles first", strings.Join(missing, ", "))
	}
	if user != Owner {
		return fmt.Errorf("connected as %s: only %s migrates, since the tables belong to the role that creates them", user, Owner)
	}
	return nil
}

// apply runs m unless the database has it, and tells whether it did.
func (m migration) apply(ctx context.Context, tx pgx.Tx) (bool, error) {
	// Held until the transaction ends. What the database has is read after.
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", int64(migrationLock)); err != nil {
		return false, err
	}
	_, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migration(
		version integer PRIMARY KEY,
		name text NOT NULL,
		digest text NOT NULL,
		applied_at timestamptz NOT NULL DEFAULT clock_timestamp()
	)`)
	if err != nil {
		return false, err
	}
	var name, digest string
	err = tx.QueryRow(ctx, "SELECT name, digest FROM schema_migration WHERE version = $1", m.version).Scan(&name, &digest)
	if err == nil {
		if name != m.name || digest != m.digest() {
			return false, fmt.Errorf("the database has another number %d, %s: a migration never changes once applied", m.version, name)
		}
		return false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if _, err := tx.Exec(ctx, m.sql); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, "INSERT INTO schema_migration(version, name, digest) VALUES ($1, $2, $3)", m.version, m.name, m.digest())
	return err == nil, err
}
