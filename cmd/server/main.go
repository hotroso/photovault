// Command server starts the PhotoVault Nextcloud-compatible raw photo and video
// backup server along with its built-in web gallery dashboard.
//
// Usage:
//
//	cp .env.example .env   # configure environment values
//	go run ./cmd/server
//
// Flags:
//
//	-env   path to the .env configuration file (default ".env")
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"time"

	"github.com/hotroso/photovault/internal/config"
	"github.com/hotroso/photovault/internal/server"
	"github.com/hotroso/photovault/internal/storage"
	"github.com/hotroso/photovault/internal/store"
)

func main() {
	envPath := flag.String("env", ".env", "path to .env configuration file")
	flag.Parse()

	cfg, err := config.Load(*envPath)
	if err != nil {
		slog.Error("failed to load configuration", "err", err)
		os.Exit(1)
	}

	logger := newLogger(cfg.LogLevel)

	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		logger.Error("failed to create data directory", "dir", cfg.DataDir, "err", err)
		os.Exit(1)
	}

	ctx := context.Background()

	pg, err := store.NewPostgres(ctx, cfg.PGDSN)
	if err != nil {
		logger.Error("failed to connect to Postgres", "err", err)
		os.Exit(1)
	}
	defer pg.Close()

	rd, err := store.NewRedis(ctx, cfg.RedisAddr, cfg.RedisPassword, cfg.RedisDB, cfg.RedisPrefix)
	if err != nil {
		logger.Error("failed to connect to Redis", "err", err)
		os.Exit(1)
	}
	defer rd.Close()

	st := storage.New(cfg.DataDir)
	go runJanitor(st, logger)

	logger.Info("starting photovault",
		"user", cfg.User,
		"data_dir", cfg.DataDir,
		"tls", cfg.UsesTLS(),
		"pg", cfg.PGDSN != "",
		"redis", cfg.RedisAddr != "",
	)

	deps := server.Deps{
		Cfg:     cfg,
		Logger:  logger,
		Storage: st,
		PG:      pg,
		Redis:   rd,
	}
	if err := server.Run(deps); err != nil {
		logger.Error("server exited with error", "err", err)
		os.Exit(1)
	}
}

// runJanitor removes abandoned chunked uploads and orphaned staging files older
// than 24 hours, running at startup and hourly thereafter. The 24h window
// matches Nextcloud's chunked upload session lifetime.
func runJanitor(st *storage.Storage, logger *slog.Logger) {
	const maxAge = 24 * time.Hour
	for {
		if n, err := st.CleanupStale(maxAge); err != nil {
			logger.Warn("failed to clean up stale temp files", "err", err)
		} else if n > 0 {
			logger.Info("cleaned up abandoned temp files", "count", n)
		}
		time.Sleep(time.Hour)
	}
}

func newLogger(level string) *slog.Logger {
	var lv slog.Level
	switch level {
	case "debug":
		lv = slog.LevelDebug
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}
	h := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: lv})
	return slog.New(h)
}
