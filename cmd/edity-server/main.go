// Command edity-server is the one server behind every Site's /_edity/ routes.
// With no argument it serves. Its subcommands, one per file, work on its
// database.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/RMYPG/edity-server/internal/config"
	"github.com/RMYPG/edity-server/internal/github"
	"github.com/RMYPG/edity-server/internal/issues"
	"github.com/RMYPG/edity-server/internal/login"
	"github.com/RMYPG/edity-server/internal/progress"
	"github.com/RMYPG/edity-server/internal/publish"
	"github.com/RMYPG/edity-server/internal/rollout"
	"github.com/RMYPG/edity-server/internal/server"
	"github.com/RMYPG/edity-server/internal/site"
)

func main() {
	if len(os.Args) > 1 {
		os.Exit(runCommand(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, logger); err != nil {
		logger.Error("edity-server stopped", "error", err.Error())
		stop()
		os.Exit(1)
	}
}

// run serves until ctx is done, then lets requests in flight finish.
func run(ctx context.Context, logger *slog.Logger) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}

	publisher := github.NewApp(cfg.Publisher.ID, cfg.Publisher.PrivateKey, github.API, &http.Client{Timeout: 20 * time.Second})
	repository := func(r site.Repository) *github.Repo { return publisher.Repo(r.Owner, r.Name) }
	reporter := issues.New(repository, publisher.BotLogin, logger)
	// The service runs in the cluster and answers from memory.
	rollouts := rollout.New(cfg.SiteStatus, &http.Client{Timeout: 10 * time.Second})
	tracker := progress.New(repository, publisher.BotLogin, rollouts, reporter)
	zitadel, err := login.New(login.Options{
		Issuer: cfg.Zitadel.Issuer, ClientID: cfg.Zitadel.ClientID, Key: cfg.SessionKey, ProjectID: cfg.Zitadel.ProjectID,
		ServiceUser: cfg.Zitadel.ServiceUser,
	})
	if err != nil {
		return err
	}
	warnWithoutServiceKey(logger, cfg.Zitadel.ServiceUser)
	services := server.Services{
		Sessions:  zitadel,
		Login:     zitadel,
		Publisher: publish.New(repository, publisher.BotLogin),
		Reporter:  reporter,
		Tracker:   tracker,
	}
	srv := httpServer(cfg.Addr, server.New(cfg.Sites, logger, services), logger)
	served := make(chan error, 1)
	go func() { served <- srv.ListenAndServe() }()
	logger.Info("edity-server listening", "addr", cfg.Addr, "github_app_id", cfg.Publisher.ID, "site_status", cfg.SiteStatus)

	// A failed Publish is reported to the Developer even when no Client
	// asks for its progress (V6).
	sweeping, stopSweeping := context.WithCancel(ctx)
	defer stopSweeping()
	swept := make(chan struct{})
	go func() {
		defer close(swept)
		tracker.Sweeps(sweeping, cfg.Sites.Sites(), progress.SweepPeriod, logger)
	}()

	select {
	case err := <-served:
		stopSweeping()
		<-swept
		return err
	case <-ctx.Done():
	}
	logger.Info("edity-server shutting down")
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = srv.Shutdown(shutdown)
	<-swept
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// warnWithoutServiceKey says at once that no Publish can go through yet,
// which each Publish would otherwise be the first to tell. It stops nothing:
// the key's file can come after the server, and logins don't need it.
func warnWithoutServiceKey(logger *slog.Logger, serviceUser func() (login.ServiceUser, error)) {
	if _, err := serviceUser(); err != nil {
		logger.Warn("no usable key of Zitadel's service user yet: every Publish answers 503 until there is one", "error", err.Error())
	}
}

// httpServer bounds how long a client may take to send a request, and how
// long a connection may stay open, so that slow or idle clients can't hold
// the connections every Site shares. A Publish waits on GitHub before it
// answers, hence the longer write timeout.
func httpServer(addr string, handler http.Handler, logger *slog.Logger) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
}
