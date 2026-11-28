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

// walk liệt kê mọi file thường trong root (bỏ .uploads/, .part, file ẩn .thumbs).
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

// VerifyReport tổng hợp kết quả verify.
type VerifyReport struct {
	Checked     int
	OK          int
	Mismatched  []string // file có SHA-256 khác với DB (nghi hỏng/bit rot)
	MissingInDB []string // có trên đĩa, không có trong DB
	MissingOnFS []string // có trong DB, mất trên đĩa
}

// Verify quét root, so với Postgres.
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

	// File có trong DB nhưng mất trên đĩa.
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

// ReindexReport tổng hợp kết quả reindex.
type ReindexReport struct {
	Indexed int
	Removed int64
}

// Reindex quét root, upsert mọi file vào Postgres, xoá bản ghi không còn trên đĩa.
// user dùng để tái dựng logical_path (M2) khi không có thông tin logic trên đĩa.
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
		// M2 — logical_path không được lưu trên đĩa nên dựng BEST-EFFORT:
		// "<user>/Photos/<tên gốc>". Thư mục logic gốc mà app từng dùng không
		// khôi phục được chính xác; chỉ bản ghi không-rác mới cần hiển thị qua
		// WebDAV nên chỉ gán logical_path cho ảnh thường.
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

// topLevelDir trả segment thư mục cấp cao nhất của một rel dạng slash, ví dụ
// "recyclebin/202303/a.jpg" → "recyclebin". Rỗng nếu rel không có "/".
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
