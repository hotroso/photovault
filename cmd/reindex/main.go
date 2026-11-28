// Command reindex scans the PhotoVault data directory and rebuilds the
// PostgreSQL metadata index directly from files on disk.
//
// Use this command to recover the index after database loss or migration:
// files on disk are always the source of truth.
//
// Usage:
//
//	go run ./cmd/reindex
//
// Flags:
//
//	-env   path to the .env configuration file (default ".env")
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/hotroso/photovault/internal/config"
	"github.com/hotroso/photovault/internal/integrity"
	"github.com/hotroso/photovault/internal/store"
)

func main() {
	envPath := flag.String("env", ".env", "path to .env configuration file")
	flag.Parse()

	cfg, err := config.Load(*envPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "load config:", err)
		os.Exit(1)
	}
	if cfg.PGDSN == "" {
		fmt.Fprintln(os.Stderr, "reindex requires APP_PG_DSN in .env")
		os.Exit(1)
	}

	ctx := context.Background()
	pg, err := store.NewPostgres(ctx, cfg.PGDSN)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect Postgres:", err)
		os.Exit(1)
	}
	defer pg.Close()

	rep, err := integrity.Reindex(ctx, cfg.DataDir, cfg.User, pg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "reindex failed:", err)
		os.Exit(1)
	}
	fmt.Printf("Indexed: %d files | Removed stale records: %d\n", rep.Indexed, rep.Removed)
}
