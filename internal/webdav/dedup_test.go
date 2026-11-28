package webdav

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hotroso/photovault/internal/storage"
	"github.com/hotroso/photovault/internal/store"
)

// TestStoreWithDedup verifies the stage -> global hash lookup -> finalize flow:
// the first upload of a payload lands under photos/<yyyymm>/, while a second
// upload with identical bytes and a different filename lands under
// recyclebin/<yyyymm>/ with dup=true and dup_of referencing the original record.
//
// Requires a disposable PostgreSQL instance via APP_PG_DSN; otherwise skipped.
func TestStoreWithDedup(t *testing.T) {
	dsn := os.Getenv("APP_PG_DSN")
	if dsn == "" {
		t.Skip("APP_PG_DSN not set; skipping Postgres deduplication test")
	}

	ctx := context.Background()
	pg, err := store.NewPostgres(ctx, dsn)
	if err != nil {
		t.Fatalf("open Postgres: %v", err)
	}
	defer pg.Close()

	dataDir := t.TempDir()
	st := storage.New(dataDir)
	h := &Handler{
		store:  st,
		pg:     pg,
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	// Unique payload per test run to avoid colliding with pre-existing DB rows.
	payload := []byte("photovault dedup test " + time.Now().Format(time.RFC3339Nano))
	mtime := time.Date(2023, 3, 15, 10, 0, 0, 0, time.UTC)

	// Upload 1: original -> photos/202303/
	staged1, err := st.StageTemp(bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		t.Fatalf("StageTemp #1: %v", err)
	}
	res1, dup1, _, err := h.storeWithDedup(ctx, staged1, "IMG_0001.JPG", mtime, "me/Photos/IMG_0001.JPG")
	if err != nil {
		t.Fatalf("storeWithDedup #1: %v", err)
	}
	if dup1 {
		t.Fatalf("first upload must not be marked as duplicate")
	}
	if !strings.HasPrefix(res1.RelPath, "photos/202303/") {
		t.Fatalf("original should be under photos/202303/, got: %s", res1.RelPath)
	}

	orig, err := pg.GetBySHA256(ctx, res1.SHA256)
	if err != nil || orig == nil {
		t.Fatalf("original record not found in index: %v", err)
	}

	// Upload 2: identical bytes, different filename -> recyclebin/202303/, dup=true, dup_of=orig.ID
	staged2, err := st.StageTemp(bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		t.Fatalf("StageTemp #2: %v", err)
	}
	res2, dup2, _, err := h.storeWithDedup(ctx, staged2, "IMG_0002.JPG", mtime, "me/Photos/IMG_0002.JPG")
	if err != nil {
		t.Fatalf("storeWithDedup #2: %v", err)
	}
	if !dup2 {
		t.Fatalf("second upload must be marked as duplicate")
	}
	if !strings.HasPrefix(res2.RelPath, "recyclebin/202303/") {
		t.Fatalf("duplicate should be under recyclebin/202303/, got: %s", res2.RelPath)
	}
	if res2.SHA256 != res1.SHA256 {
		t.Fatalf("both uploads must share SHA-256 hash: %s vs %s", res1.SHA256, res2.SHA256)
	}

	dupRow, err := pg.GetByRelPath(ctx, res2.RelPath)
	if err != nil || dupRow == nil {
		t.Fatalf("duplicate record not found in index: %v", err)
	}
	if !dupRow.IsTrash {
		t.Fatalf("duplicate record must have is_trash=true")
	}
	if dupRow.DupOf == nil || *dupRow.DupOf != orig.ID {
		t.Fatalf("dup_of must point to original id=%d, got: %v", orig.ID, dupRow.DupOf)
	}

	// Clean up test rows from disposable DB.
	_ = pg.DeletePhotoByRelPath(ctx, res2.RelPath)
	_ = pg.DeletePhotoByRelPath(ctx, res1.RelPath)
}
