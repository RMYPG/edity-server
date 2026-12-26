package main

import (
	"context"
	"flag"
	"io"

	"github.com/RMYPG/edity-server/internal/config"
	"github.com/RMYPG/edity-server/internal/database"
	"github.com/jackc/pgx/v5"
)

func init() {
	commands["migrate"] = command{
		summary: "Bring the database's tables up to date, as " + database.Owner,
		prepare: func(*flag.FlagSet) runFunc { return migrate },
	}
}

func migrate(ctx context.Context, getenv func(string) string, out io.Writer) (err error) {
	cfg, err := config.Database(getenv)
	if err != nil {
		return err
	}
	conn, err := pgx.ConnectConfig(ctx, cfg.ConnConfig)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(ctx) }()
	applied, err := database.Migrate(ctx, conn)
	if err != nil {
		return err
	}
	return answer(out, struct {
		Applied []string `json:"applied"`
	}{append([]string{}, applied...)})
}
