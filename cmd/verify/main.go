// Command verify scans the PhotoVault data directory, recomputes SHA-256
// checksums, and compares them against the PostgreSQL index to detect
// corrupted, bit-rotted, or missing files.
//
// Usage:
//
//	go run ./cmd/verify
//
// Flags:
//
//	-env   path to the .env configuration file (default ".env")
//
// Exit codes:
//
//	0  all files match the index
//	1  configuration, database, or I/O error
//	2  integrity mismatch or missing files detected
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
		fmt.Fprintln(os.Stderr, "verify requires APP_PG_DSN in .env")
		os.Exit(1)
	}

	ctx := context.Background()
	pg, err := store.NewPostgres(ctx, cfg.PGDSN)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect Postgres:", err)
		os.Exit(1)
	}
	defer pg.Close()

	rep, err := integrity.Verify(ctx, cfg.DataDir, pg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "verify failed:", err)
		os.Exit(1)
	}

	fmt.Printf("Checked: %d | OK: %d\n", rep.Checked, rep.OK)
	printList("CHECKSUM MISMATCH (possible corruption / bit rot)", rep.Mismatched)
	printList("PRESENT ON DISK, MISSING IN DB", rep.MissingInDB)
	printList("PRESENT IN DB, MISSING ON DISK", rep.MissingOnFS)

	if len(rep.Mismatched) > 0 || len(rep.MissingOnFS) > 0 {
		os.Exit(2) // integrity issue detected
	}
}

func printList(title string, items []string) {
	if len(items) == 0 {
		return
	}
	fmt.Printf("\n== %s (%d) ==\n", title, len(items))
	for _, it := range items {
		fmt.Println("  -", it)
	}
}
