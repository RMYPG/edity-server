// Package database holds the tables of Edity's own database, which say who may
// do what on which Site, as migrations: SQL files that github.com/RMYPG/migrate
// applies, in the tests by its package and on the platform by its command.
//
// The database only ever gains: a migration adds tables, rows, nullable columns
// or rights and never takes away or changes what is there, so that the previous
// image of the server still runs on the new tables. A migration that was
// released is never edited.
package database

import (
	"embed"
	"io/fs"
)

// The roles of the database, which the platform creates.
const (
	// Owner owns the database and its tables. Only the migrations run as it.
	Owner = "edity_owner"
	// Runtime is the server's, and Command the Developer's commands'. The
	// migrations give both their rights.
	Runtime = "edity_runtime"
	Command = "edity_command"
)

//go:embed migrations/*.sql
var files embed.FS

// Migrations are the SQL files, 0001_<name>.sql and on.
func Migrations() fs.FS {
	sub, err := fs.Sub(files, "migrations")
	if err != nil {
		panic(err) // The directory is embedded above.
	}
	return sub
}
