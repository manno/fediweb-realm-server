// Command realmd runs a realm server.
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

	"fediweb/realm/config"
	"fediweb/realm/federation/realmfed"
	"fediweb/realm/group"
	"fediweb/realm/identity"
	"fediweb/realm/pageimages"
	"fediweb/realm/room"
	"fediweb/realm/server"
)

func main() {
	logger, err := newLogger(os.Stderr, os.Getenv("REALM_LOG_FORMAT"), os.Getenv("REALM_LOG_LEVEL"))
	if err != nil {
		slog.Error("bad logging settings", "err", err)
		os.Exit(2)
	}
	// Also routes anything still using the log package through the same handler.
	slog.SetDefault(logger)
	fatal := func(msg string, err error) {
		logger.Error(msg, "err", err)
		os.Exit(1)
	}
	cfg, err := config.FromEnv()
	if err != nil {
		fatal("bad config", err)
	}
	if os.Getenv("REALM_SECRET") == "" {
		logger.Warn("REALM_SECRET not set: using a random secret, sessions reset on restart")
	}
	if len(cfg.Sites) == 0 {
		logger.Warn("no sites configured: set REALM_CONFIG to a JSON file with a sites array")
	}
	realm, err := server.New(cfg, nil)
	if err != nil {
		fatal("cannot start realm", err)
	}
	realm.Log = logger.With("realm", cfg.Name)
	fedCfg, err := realmfed.ConfigFromEnv()
	if err != nil {
		fatal("bad federation config", err)
	}
	if _, err := realmfed.Attach(realm, fedCfg); err != nil {
		fatal("cannot start federation", err)
	}
	// Fediverse sign-in (Mastodon-API OAuth), see docs/visitor-identity.md.
	// REALM_SIGNIN_INSECURE=1 (local dev only) talks plain http to fediverse servers and allows
	// private addresses, for a Mastodon (or a fake one) on localhost.
	var idOpts identity.Options
	if os.Getenv("REALM_SIGNIN_INSECURE") == "1" {
		realm.Log.Warn("REALM_SIGNIN_INSECURE: sign-in talks plain http and reaches private addresses")
		idOpts.Scheme, idOpts.AllowPrivate = "http", true
	}
	identity.Attach(realm, idOpts)
	// Groups: persistent shared data from the config (guestbooks are groups too).
	group.Attach(realm)
	// Optional helpers for sites, outside the realm protocol.
	if cfg.PageImages {
		pageimages.Attach(realm)
	}
	// Live room: who is on a site right now and where (positions stay among them, never stored).
	room.Attach(realm)
	srv := &http.Server{Addr: cfg.Addr, Handler: realm.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		realm.Log.Info("listening", "addr", cfg.Addr, "base", cfg.BaseURL)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fatal("server stopped", err)
		}
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	s := <-sig
	realm.Log.Info("shutting down", "signal", s.String())
	realm.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}
