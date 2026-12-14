// Command server runs the webhook relay.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kaikrmen/hookrelay/internal/config"
	"github.com/kaikrmen/hookrelay/internal/demo"
	"github.com/kaikrmen/hookrelay/internal/dispatch"
	"github.com/kaikrmen/hookrelay/internal/httpapi"
	"github.com/kaikrmen/hookrelay/internal/netguard"
	"github.com/kaikrmen/hookrelay/internal/secretbox"
	"github.com/kaikrmen/hookrelay/internal/store"
)

const (
	startupTimeout  = 20 * time.Second
	shutdownTimeout = 25 * time.Second
	// Requests need a connection besides the one each worker may hold.
	spareConns = 4
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return fmt.Errorf("configuration: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	box, err := secretbox.New(cfg.EncryptionKey)
	if err != nil {
		return err
	}
	startup, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	db, err := store.Open(startup, cfg.DatabaseURL, int32(cfg.Workers+spareConns), box)
	if err != nil {
		return err
	}
	defer db.Close()

	guard := netguard.Guard{AllowLocal: cfg.Development}
	dispatcher := dispatch.New(db, guard, log, dispatch.Options{
		Workers: cfg.Workers, Timeout: cfg.DeliveryTimeout, BaseDelay: cfg.BaseDelay,
	})
	opts := httpapi.Options{
		AdminAPIKey:     cfg.AdminAPIKey,
		CronSecret:      cfg.CronSecret,
		MaxAttempts:     cfg.MaxAttempts,
		PublicURL:       cfg.PublicURL,
		AttemptOnIngest: cfg.Mode == config.ModeServerless,
	}
	extra := map[string]http.Handler{}
	if cfg.DemoEnabled {
		d := demo.New(db, cfg.PublicURL, cfg.MaxAttempts)
		extra[demo.ReceiverPath] = http.HandlerFunc(d.Receiver)
		// Seeded events must have a driver to deliver them: the worker that is
		// about to start, or the dispatch call that asked for them.
		if cfg.Mode == config.ModeServerless {
			opts.BeforeDispatch = d.Seed
		} else if err := d.Seed(startup); err != nil {
			return err
		}
	}
	api := httpapi.New(db, dispatcher, guard, log, opts)

	server := &http.Server{
		Addr:              net.JoinHostPort("", cfg.Port),
		Handler:           api.Handler(extra),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      90 * time.Second, // longer than the dispatch window
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	failed := make(chan error, 1)
	go func() { failed <- server.ListenAndServe() }()
	log.Info("listening", "port", cfg.Port, "mode", cfg.Mode, "demo", cfg.DemoEnabled)

	workers := make(chan struct{})
	go func() {
		defer close(workers)
		if cfg.Mode == config.ModeWorker {
			dispatcher.Run(ctx)
		}
	}()

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	return shutdown(server, workers, log)
}

// shutdown stops accepting requests, then waits for open requests and running
// delivery attempts. An attempt that is cut off anyway is retried when its
// lease ends.
func shutdown(server *http.Server, workers <-chan struct{}, log *slog.Logger) error {
	log.Info("shutting down")
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	err := server.Shutdown(ctx)
	select {
	case <-workers:
	case <-ctx.Done():
		err = errors.Join(err, errors.New("delivery attempts still running"))
	}
	return err
}
