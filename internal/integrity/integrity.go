// Package integrity implements PhotoVault's data protection workflows (ARCHITECTURE.md §7):
//   - Verify: scans disk files, compares SHA-256 checksums with Postgres, and reports mismatches or missing entries.
//   - Reindex: scans disk files and rebuilds the Postgres metadata index (disk-first recovery).
package integrity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hotroso/photovault/internal/store"
)

// walk lists all regular files under root (skipping .uploads/, .thumbs/, .staging/, and .part files).
func walk(root string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".uploads" || name == ".thumbs" || name == ".staging" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".part") {
			return nil
		}
		out = append(out, p)
		return nil
	})
	return out, err
}

func relOf(root, abs string) string {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return abs
	}
	return filepath.ToSlash(rel)
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// VerifyReport summarizes the results of a Verify run.
type VerifyReport struct {
	Checked     int
	OK          int
	Mismatched  []string // files whose SHA-256 differs from DB (suspected corruption/bit rot)
	MissingInDB []string // present on disk, missing from DB
	MissingOnFS []string // present in DB, missing on disk
}

// Verify scans root and compares files on disk against Postgres.
func Verify(ctx context.Context, root string, pg *store.Postgres) (*VerifyReport, error) {
	files, err := walk(root)
	if err != nil {
		return nil, err
	}
	rep := &VerifyReport{}
	seen := map[string]struct{}{}

	for _, abs := range files {
		rel := relOf(root, abs)
		seen[rel] = struct{}{}
		rep.Checked++

		sum, _, err := hashFile(abs)
		if err != nil {
			return nil, fmt.Errorf("hash %s: %w", rel, err)
		}
		rec, err := pg.GetByRelPath(ctx, rel)
		if err != nil {
			return nil, err
		}
		if rec == nil {
			rep.MissingInDB = append(rep.MissingInDB, rel)
			continue
		}
		if rec.SHA256 != sum {
			rep.Mismatched = append(rep.Mismatched, rel)
			continue
		}
		rep.OK++
	}

	// Files present in DB but missing on disk.
	all, err := pg.ListAll(ctx, 1_000_000)
	if err != nil {
		return nil, err
	}
	for _, p := range all {
		if _, ok := seen[p.RelPath]; !ok {
			rep.MissingOnFS = append(rep.MissingOnFS, p.RelPath)
		}
	}
	return rep, nil
}

// ReindexReport summarizes the results of a Reindex run.
type ReindexReport struct {
	Indexed int
	Removed int64
}

// Reindex scans root, upserts every file into Postgres, and removes records no longer on disk.
// user is used to reconstruct logical_path (M2) when no logical path metadata exists on disk.
func Reindex(ctx context.Context, root, user string, pg *store.Postgres) (*ReindexReport, error) {
	files, err := walk(root)
	if err != nil {
		return nil, err
	}
	keep := map[string]struct{}{}
	rep := &ReindexReport{}

	for _, abs := range files {
		rel := relOf(root, abs)
		keep[rel] = struct{}{}

		sum, size, err := hashFile(abs)
		if err != nil {
			return nil, fmt.Errorf("hash %s: %w", rel, err)
		}
		fi, err := os.Stat(abs)
		if err != nil {
			return nil, err
		}
		taken := fi.ModTime()
		if taken.IsZero() {
			taken = time.Now()
		}
		// Infer is_trash from the top-level directory of rel (self-describing
		// layout per ARCHITECTURE.md §7): "recyclebin/..." is in trash; "photos/..."
		// is an active photo. Legacy flat layout files ("<user>/...") are indexed
		// as non-trash. Note: dup_of cannot be reconstructed from disk so it remains NULL.
		isTrash := topLevelDir(rel) == "recyclebin"
		// M2: logical_path is not stored on disk, so reconstruct it on a best-effort basis:
		// "<user>/Photos/<basename>". The original logical folder used by the app cannot be
		// recovered exactly; only non-trash records are exposed via WebDAV, so logical_path
		// is assigned only to active photos.
		logical := ""
		if !isTrash {
			logical = user + "/Photos/" + filepath.Base(rel)
		}
		ph := store.Photo{
			RelPath:      rel,
			OriginalName: filepath.Base(rel),
			Size:         size,
			SHA256:       sum,
			TakenAt:      taken,
			MIME:         mimeByExt(rel),
			IsTrash:      isTrash,
			LogicalPath:  logical,
		}
		if err := pg.UpsertPhoto(ctx, ph); err != nil {
			return nil, err
		}
		rep.Indexed++
	}

	removed, err := pg.DeleteNotIn(ctx, keep)
	if err != nil {
		return nil, err
	}
	rep.Removed = removed
	return rep, nil
}

// topLevelDir returns the first path segment of a slash-separated rel path, e.g.,
// "recyclebin/202303/a.jpg" -> "recyclebin". Returns empty string if rel contains no "/".
func topLevelDir(rel string) string {
	rel = filepath.ToSlash(rel)
	if i := strings.IndexByte(rel, '/'); i >= 0 {
		return rel[:i]
	}
	return ""
}

func mimeByExt(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".heic", ".heif":
		return "image/heic"
	case ".mov":
		return "video/quicktime"
	case ".mp4", ".m4v":
		return "video/mp4"
	default:
		return "application/octet-stream"
	}
}
