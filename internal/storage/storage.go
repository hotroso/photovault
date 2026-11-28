// Package storage writes raw photos and videos to disk with two core integrity
// guarantees (ARCHITECTURE.md §7):
//   - Atomic writes: stream to *.part, fsync, then rename so partial files never appear.
//   - Streaming checksums: compute SHA-256 while writing with no extra disk read pass.
package storage

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Storage manages a root directory holding raw media data.
type Storage struct {
	root string

	// placeMu serializes the "pick filename + rename into destination" step. Without it,
	// two concurrent uploads with the same name and different contents could both see the
	// name as available, and the second os.Rename would overwrite the first file.
	placeMu sync.Mutex
}

// New creates a Storage instance rooted at the given directory (DataDir).
func New(root string) *Storage {
	return &Storage{root: root}
}

// Result holds metadata for a completed file write.
type Result struct {
	RelPath string
	AbsPath string
	Size    int64
	SHA256  string
}

// safeJoin joins root with a cleaned relPath, preventing path traversal (../).
func (s *Storage) safeJoin(relPath string) (string, error) {
	clean := filepath.Clean("/" + strings.ReplaceAll(relPath, "\\", "/"))
	clean = strings.TrimPrefix(clean, "/")
	abs := filepath.Join(s.root, filepath.FromSlash(clean))
	// Ensure the resolved path stays inside root.
	rootAbs, err := filepath.Abs(s.root)
	if err != nil {
		return "", err
	}
	fileAbs, err := filepath.Abs(abs)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(fileAbs, rootAbs) {
		return "", fmt.Errorf("path escapes root directory: %s", relPath)
	}
	return abs, nil
}

// WriteAtomic streams data from src into relPath atomically while computing SHA-256.
// If expectedSize >= 0 and the actual byte count differs, it returns an error without renaming.
// When non-zero, mtime is applied to the final file (preserving the capture timestamp).
func (s *Storage) WriteAtomic(relPath string, src io.Reader, expectedSize int64, mtime time.Time) (*Result, error) {
	abs, err := s.safeJoin(relPath)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return nil, fmt.Errorf("create directory: %w", err)
	}

	tmp := abs + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open temp file: %w", err)
	}

	hasher := sha256.New()
	mw := io.MultiWriter(f, hasher)

	n, copyErr := io.Copy(mw, src)
	if copyErr != nil {
		f.Close()
		_ = os.Remove(tmp)
		return nil, fmt.Errorf("write data: %w", copyErr)
	}
	if syncErr := f.Sync(); syncErr != nil {
		f.Close()
		_ = os.Remove(tmp)
		return nil, fmt.Errorf("fsync: %w", syncErr)
	}
	if closeErr := f.Close(); closeErr != nil {
		_ = os.Remove(tmp)
		return nil, fmt.Errorf("close temp file: %w", closeErr)
	}

	if expectedSize >= 0 && n != expectedSize {
		_ = os.Remove(tmp)
		return nil, fmt.Errorf("size mismatch: got %d, expected %d", n, expectedSize)
	}

	if err := os.Rename(tmp, abs); err != nil {
		_ = os.Remove(tmp)
		return nil, fmt.Errorf("atomic rename: %w", err)
	}

	if !mtime.IsZero() {
		_ = os.Chtimes(abs, mtime, mtime)
	}

	return &Result{
		RelPath: filepath.ToSlash(relPathFromRoot(s.root, abs)),
		AbsPath: abs,
		Size:    n,
		SHA256:  hex.EncodeToString(hasher.Sum(nil)),
	}, nil
}

// StageResult holds the output of the staging step: the file has been written under
// .staging/ and its SHA-256 is known, but it has not yet been placed into photos/ or
// recyclebin/. Callers use this hash for global deduplication before picking a destination.
type StageResult struct {
	TempRel string // relative path to the staged file, e.g. ".staging/ab12cd.part"
	Size    int64
	SHA256  string
}

// StageTemp streams src into a temporary file under .staging/, computes SHA-256 in a
// single pass, and calls fsync. It does not rename — FinalizeStaged chooses the final
// destination based on the hash for deduplication.
// If expectedSize >= 0 and the actual byte count differs, the temp file is removed and an error is returned.
func (s *Storage) StageTemp(src io.Reader, expectedSize int64) (*StageResult, error) {
	var rb [16]byte
	if _, err := rand.Read(rb[:]); err != nil {
		return nil, fmt.Errorf("generate temp name: %w", err)
	}
	tempRel := filepath.ToSlash(filepath.Join(".staging", hex.EncodeToString(rb[:])+".part"))

	abs, err := s.safeJoin(tempRel)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return nil, fmt.Errorf("create staging directory: %w", err)
	}

	f, err := os.OpenFile(abs, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open staging file: %w", err)
	}

	hasher := sha256.New()
	mw := io.MultiWriter(f, hasher)

	n, copyErr := io.Copy(mw, src)
	if copyErr != nil {
		f.Close()
		_ = os.Remove(abs)
		return nil, fmt.Errorf("write staging data: %w", copyErr)
	}
	if syncErr := f.Sync(); syncErr != nil {
		f.Close()
		_ = os.Remove(abs)
		return nil, fmt.Errorf("fsync staging: %w", syncErr)
	}
	if closeErr := f.Close(); closeErr != nil {
		_ = os.Remove(abs)
		return nil, fmt.Errorf("close staging file: %w", closeErr)
	}

	if expectedSize >= 0 && n != expectedSize {
		_ = os.Remove(abs)
		return nil, fmt.Errorf("size mismatch: got %d, expected %d", n, expectedSize)
	}

	return &StageResult{
		TempRel: tempRel,
		Size:    n,
		SHA256:  hex.EncodeToString(hasher.Sum(nil)),
	}, nil
}

// RemoveStaged deletes a staged temp file (used on caller error paths).
func (s *Storage) RemoveStaged(tempRel string) error {
	abs, err := s.safeJoin(tempRel)
	if err != nil {
		return err
	}
	return os.Remove(abs)
}

// yyyymmFromTime formats a timestamp as "yyyymm", falling back to time.Now() when t is zero (no X-OC-Mtime).
func yyyymmFromTime(t time.Time) string {
	if t.IsZero() {
		t = time.Now()
	}
	return t.Format("200601")
}

// collisionSafeName picks a filename in destDirAbs that never overwrites a different file:
//   - If baseName does not exist, use it directly.
//   - If a file with baseName exists with different content, try "<stem>_<hash8><ext>",
//     then "<stem>_<hash12><ext>".
//   - If a file with baseName exists with identical content, reuse that name (idempotent).
//
// Content comparison checks size first and only hashes the existing file when sizes match.
// Callers MUST hold s.placeMu from before calling this function until after renaming.
func (s *Storage) collisionSafeName(destDirAbs, baseName, fullHash string, size int64) (string, error) {
	ext := filepath.Ext(baseName)
	stem := strings.TrimSuffix(baseName, ext)

	candidates := []string{baseName}
	if len(fullHash) >= 8 {
		candidates = append(candidates, stem+"_"+fullHash[:8]+ext)
	}
	if len(fullHash) >= 12 {
		candidates = append(candidates, stem+"_"+fullHash[:12]+ext)
	}

	for _, name := range candidates {
		candAbs := filepath.Join(destDirAbs, name)
		fi, err := os.Stat(candAbs)
		if os.IsNotExist(err) {
			return name, nil // name is free
		}
		if err != nil {
			return "", fmt.Errorf("stat destination file: %w", err)
		}
		same, err := sameContent(candAbs, fi.Size(), size, fullHash)
		if err != nil {
			return "", err
		}
		if same {
			return name, nil // identical content -> reuse (idempotent)
		}
		// Different content -> try the next candidate.
	}
	return "", fmt.Errorf("could not find collision-safe name for %q", baseName)
}

// sameContent reports whether the file at abs has the same content as fullHash.
// It compares file size first (cheap) and only hashes the file when sizes match.
func sameContent(abs string, existingSize, wantSize int64, fullHash string) (bool, error) {
	// Different sizes guarantee different content — avoid reading the file (important for large videos).
	if existingSize != wantSize {
		return false, nil
	}
	f, err := os.Open(abs)
	if err != nil {
		return false, fmt.Errorf("open destination file: %w", err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, fmt.Errorf("hash destination file: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)) == fullHash, nil
}

// FinalizeStaged moves a staged file to "<destDir>/<yyyymm>/<safeName>", where destDir is
// "photos" or "recyclebin" and yyyymm is derived from mtime via yyyymmFromTime.
// collisionSafeName ensures no existing file with different content is ever overwritten.
func (s *Storage) FinalizeStaged(tempRel, destDir, baseName, fullHash string, mtime time.Time) (*Result, error) {
	tempAbs, err := s.safeJoin(tempRel)
	if err != nil {
		return nil, err
	}

	relDir := filepath.ToSlash(filepath.Join(destDir, yyyymmFromTime(mtime)))
	destDirAbs, err := s.safeJoin(relDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(destDirAbs, 0o755); err != nil {
		return nil, fmt.Errorf("create destination directory: %w", err)
	}

	tfi, err := os.Stat(tempAbs)
	if err != nil {
		return nil, fmt.Errorf("stat staging file: %w", err)
	}

	// Name selection and rename must be atomic together (see placeMu).
	abs, err := func() (string, error) {
		s.placeMu.Lock()
		defer s.placeMu.Unlock()

		name, err := s.collisionSafeName(destDirAbs, baseName, fullHash, tfi.Size())
		if err != nil {
			return "", err
		}
		abs, err := s.safeJoin(filepath.ToSlash(filepath.Join(relDir, name)))
		if err != nil {
			return "", err
		}
		// If reusing an existing file with identical content (idempotent), drop the redundant staged file.
		if _, statErr := os.Stat(abs); statErr == nil {
			_ = os.Remove(tempAbs)
		} else if err := os.Rename(tempAbs, abs); err != nil {
			_ = os.Remove(tempAbs)
			return "", fmt.Errorf("rename to destination: %w", err)
		}
		return abs, nil
	}()
	if err != nil {
		return nil, err
	}

	if !mtime.IsZero() {
		_ = os.Chtimes(abs, mtime, mtime)
	}

	fi, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("stat destination file: %w", err)
	}

	return &Result{
		RelPath: filepath.ToSlash(relPathFromRoot(s.root, abs)),
		AbsPath: abs,
		Size:    fi.Size(),
		SHA256:  fullHash,
	}, nil
}

// MoveCollisionSafe moves srcRel to "<destDir>/<yyyymm>/<safeName>" without overwriting
// another file. It preserves a valid yyyymm segment from srcRel (e.g., "recyclebin/202303/a.jpg"
// keeps "202303") to retain the original date, falling back to mtime otherwise.
// Used to restore files from trash (recyclebin/ -> photos/). The file is renamed directly
// on the same filesystem, hashing the source to resolve filename collisions safely.
func (s *Storage) MoveCollisionSafe(srcRel, destDir string, mtime time.Time) (*Result, error) {
	srcAbs, err := s.safeJoin(srcRel)
	if err != nil {
		return nil, err
	}

	// Preserve yyyymm from srcRel when valid; otherwise derive from mtime.
	yyyymm := yyyymmFromRel(srcRel)
	if yyyymm == "" {
		yyyymm = yyyymmFromTime(mtime)
	}

	baseName := filepath.Base(srcRel)

	// Hash the source file so collisionSafeName can compare content on name collisions.
	fullHash, srcSize, err := hashFileAt(srcAbs)
	if err != nil {
		return nil, err
	}

	relDir := filepath.ToSlash(filepath.Join(destDir, yyyymm))
	destDirAbs, err := s.safeJoin(relDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(destDirAbs, 0o755); err != nil {
		return nil, fmt.Errorf("create destination directory: %w", err)
	}

	// Name selection and rename must be atomic together (see placeMu).
	abs, err := func() (string, error) {
		s.placeMu.Lock()
		defer s.placeMu.Unlock()

		name, err := s.collisionSafeName(destDirAbs, baseName, fullHash, srcSize)
		if err != nil {
			return "", err
		}
		abs, err := s.safeJoin(filepath.ToSlash(filepath.Join(relDir, name)))
		if err != nil {
			return "", err
		}
		// If destination already exists with identical content (idempotent), remove source without overwriting.
		if _, statErr := os.Stat(abs); statErr == nil {
			_ = os.Remove(srcAbs)
		} else if err := os.Rename(srcAbs, abs); err != nil {
			return "", fmt.Errorf("rename to destination: %w", err)
		}
		return abs, nil
	}()
	if err != nil {
		return nil, err
	}

	if !mtime.IsZero() {
		_ = os.Chtimes(abs, mtime, mtime)
	}

	fi, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("stat destination file: %w", err)
	}

	return &Result{
		RelPath: filepath.ToSlash(relPathFromRoot(s.root, abs)),
		AbsPath: abs,
		Size:    fi.Size(),
		SHA256:  fullHash,
	}, nil
}

// yyyymmFromRel extracts a 6-digit "yyyymm" second path segment from rel, e.g.,
// "recyclebin/202303/a.jpg" -> "202303". Returns empty string if not matched.
func yyyymmFromRel(rel string) string {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) >= 3 {
		seg := parts[1]
		if len(seg) == 6 {
			allDigit := true
			for _, c := range seg {
				if c < '0' || c > '9' {
					allDigit = false
					break
				}
			}
			if allDigit {
				return seg
			}
		}
	}
	return ""
}

// hashFileAt computes the hex-encoded SHA-256 checksum and byte size of a file at abs.
func hashFileAt(abs string) (string, int64, error) {
	f, err := os.Open(abs)
	if err != nil {
		return "", 0, fmt.Errorf("open source file: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, fmt.Errorf("hash source file: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// CleanupStale deletes abandoned temporary artifacts older than maxAge:
//   - .uploads/<user>/<uuid>/: chunked upload sessions cancelled without sending DELETE.
//   - .staging/*.part: orphaned staging files (e.g., if the server was killed mid-write).
//   - .thumbs/<xx>/*.tmp.jpg: orphaned temporary thumbnail files.
//
// A chunk session's last activity is the newest mtime in its directory, so active
// uploads are preserved. Returns the number of items removed.
func (s *Storage) CleanupStale(maxAge time.Duration) (int, error) {
	cutoff := time.Now().Add(-maxAge)
	removed := 0

	uploadsAbs := filepath.Join(s.root, ".uploads")
	users, err := os.ReadDir(uploadsAbs)
	if err != nil && !os.IsNotExist(err) {
		return removed, err
	}
	for _, u := range users {
		if !u.IsDir() {
			continue
		}
		userAbs := filepath.Join(uploadsAbs, u.Name())
		sessions, err := os.ReadDir(userAbs)
		if err != nil {
			continue
		}
		for _, sess := range sessions {
			if !sess.IsDir() {
				continue
			}
			sessAbs := filepath.Join(userAbs, sess.Name())
			if latestModTime(sessAbs).Before(cutoff) {
				if err := os.RemoveAll(sessAbs); err == nil {
					removed++
				}
			}
		}
	}

	stagingAbs := filepath.Join(s.root, ".staging")
	files, err := os.ReadDir(stagingAbs)
	if err != nil && !os.IsNotExist(err) {
		return removed, err
	}
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		info, err := f.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if err := os.Remove(filepath.Join(stagingAbs, f.Name())); err == nil {
				removed++
			}
		}
	}

	// Temporary thumbnail files (.thumbs/<xx>/*.tmp.jpg) left behind if the process was killed.
	thumbsAbs := filepath.Join(s.root, ".thumbs")
	shards, err := os.ReadDir(thumbsAbs)
	if err != nil && !os.IsNotExist(err) {
		return removed, err
	}
	for _, sh := range shards {
		if !sh.IsDir() {
			continue
		}
		dir := filepath.Join(thumbsAbs, sh.Name())
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".tmp.jpg") {
				continue
			}
			if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
				if err := os.Remove(filepath.Join(dir, e.Name())); err == nil {
					removed++
				}
			}
		}
	}
	return removed, nil
}

// latestModTime returns the newest mtime across dir and its direct entries.
func latestModTime(dir string) time.Time {
	var latest time.Time
	if fi, err := os.Stat(dir); err == nil {
		latest = fi.ModTime()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return latest
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.ModTime().After(latest) {
			latest = info.ModTime()
		}
	}
	return latest
}

// Mkdir creates a directory (used for WebDAV MKCOL).
func (s *Storage) Mkdir(relPath string) error {
	abs, err := s.safeJoin(relPath)
	if err != nil {
		return err
	}
	return os.MkdirAll(abs, 0o755)
}

// Stat returns file or directory info and its absolute path.
func (s *Storage) Stat(relPath string) (os.FileInfo, string, error) {
	abs, err := s.safeJoin(relPath)
	if err != nil {
		return nil, "", err
	}
	fi, err := os.Stat(abs)
	return fi, abs, err
}

// Remove deletes a file or directory tree.
func (s *Storage) Remove(relPath string) error {
	abs, err := s.safeJoin(relPath)
	if err != nil {
		return err
	}
	return os.RemoveAll(abs)
}

// Open opens a file for reading (used by dashboard/thumbnails).
func (s *Storage) Open(relPath string) (*os.File, error) {
	abs, err := s.safeJoin(relPath)
	if err != nil {
		return nil, err
	}
	return os.Open(abs)
}

// Root returns the configured root directory path.
func (s *Storage) Root() string { return s.root }

// relPathFromRoot computes the path of abs relative to root.
func relPathFromRoot(root, abs string) string {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return abs
	}
	return rel
}
