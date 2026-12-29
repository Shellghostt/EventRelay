// Command worker delivers durable events with bounded concurrency.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/shellghostt/eventrelay/internal/config"
	"github.com/shellghostt/eventrelay/internal/delivery"
	"github.com/shellghostt/eventrelay/internal/observability"
	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/internal/stream"
	"github.com/shellghostt/eventrelay/internal/worker"
	"github.com/shellghostt/eventrelay/migrations"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"
)

var version = "dev"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		_, _ = fmt.Fprintf(os.Stdout, "worker %s\n", version)
		return
	}
	if err := run(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "worker: %v\n", err)
		os.Exit(1)
	}
}
func run() error {
	preview := len(os.Args) == 2 && os.Args[1] == "retention-preview"
	if len(os.Args) > 1 && !preview {
		return fmt.Errorf("usage: worker [version|retention-preview]")
	}
	cfg, err := config.LoadWorker(os.Getenv)
	if err != nil {
		return err
	}
	log := observability.NewLogger(cfg.LogLevel, cfg.LogFormat, os.Stdout)
	slog.SetDefault(log)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	start, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	st, err := store.Open(start, cfg.PostgresDSN)
	if err != nil {
		return err
	}
	defer st.Close()
	if cfg.MigrateOnStart && !preview {
		if err := st.Migrate(start, migrations.FS); err != nil {
			return err
		}
	}
	if err := st.RequireCurrentSchema(start); err != nil {
		return err
	}
	if preview {
		result, err := st.PurgeDelivered(ctx, cfg.RetentionDays, store.RetentionBatchLimit, true)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	tracing, err := observability.NewTracing(start, cfg, "eventrelay-worker")
	if err != nil {
		return err
	}
	defer func() {
		if tracing.Close() != nil {
			log.Warn("tracing shutdown incomplete")
		}
	}()
	transport, err := stream.Open(cfg.RedisURL)
	if err != nil {
		return err
	}
	defer func() { _ = transport.Close() }()
	transport.Tracing = tracing
	client := delivery.New(cfg.HTTPTimeout, cfg.AllowPrivateTargets)
	defer client.Close()
	w := worker.Worker{Store: st, Stream: transport, Client: client, Log: log, Concurrency: cfg.Workers, LeaseDuration: cfg.LeaseDuration, SweepInterval: cfg.SweepInterval, RetentionDays: cfg.RetentionDays, Tracing: tracing}
	log.Info("worker started", "concurrency", cfg.Workers, "version", version)
	return w.Run(ctx)
}
