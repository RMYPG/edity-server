package database

import (
	"context"
	"io/fs"

	"github.com/jackc/pgx/v5"
)

// MigrateFiles is Migrate with other files, for the external tests, which can
// use postgrestest.
func MigrateFiles(ctx context.Context, conn *pgx.Conn, files fs.FS) ([]string, error) {
	return migrate(ctx, conn, files)
}
