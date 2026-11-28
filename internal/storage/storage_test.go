package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// TestStageTemp verifies StageTemp returns the expected SHA-256 and Size and writes the file under .staging/.
func TestStageTemp(t *testing.T) {
	s := New(t.TempDir())
	data := []byte("hello photovault")

	res, err := s.StageTemp(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("StageTemp failed: %v", err)
	}
	if res.Size != int64(len(data)) {
		t.Errorf("Size = %d, want %d", res.Size, len(data))
	}
	if want := sha256Hex(data); res.SHA256 != want {
		t.Errorf("SHA256 = %s, want %s", res.SHA256, want)
	}
	if dir := filepath.Dir(res.TempRel); dir != ".staging" {
		t.Errorf("TempRel = %q, want under .staging/", res.TempRel)
	}
	abs := filepath.Join(s.Root(), res.TempRel)
	if _, err := os.Stat(abs); err != nil {
		t.Errorf("staging file does not exist: %v", err)
	}
}

// TestStageTempSizeMismatch verifies a size mismatch removes the temp file and returns an error.
func TestStageTempSizeMismatch(t *testing.T) {
	s := New(t.TempDir())
	data := []byte("abc")
	if _, err := s.StageTemp(bytes.NewReader(data), 999); err == nil {
		t.Fatal("expected size mismatch error, got nil")
	}
	entries, _ := os.ReadDir(filepath.Join(s.Root(), ".staging"))
	if len(entries) != 0 {
		t.Errorf("temp file not cleaned up: %d entries left", len(entries))
	}
}

// TestFinalizeStagedLayout verifies bytes are placed at photos/<yyyymm>/<base>.ext according to mtime.
func TestFinalizeStagedLayout(t *testing.T) {
	s := New(t.TempDir())
	data := []byte("original march date")
	mtime := time.Date(2023, 3, 15, 10, 0, 0, 0, time.UTC)

	st, err := s.StageTemp(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("StageTemp failed: %v", err)
	}
	res, err := s.FinalizeStaged(st.TempRel, "photos", "IMG_0001.HEIC", st.SHA256, mtime)
	if err != nil {
		t.Fatalf("FinalizeStaged failed: %v", err)
	}
	want := "photos/202303/IMG_0001.HEIC"
	if res.RelPath != want {
		t.Errorf("RelPath = %q, want %q", res.RelPath, want)
	}
	got, err := os.ReadFile(res.AbsPath)
	if err != nil {
		t.Fatalf("read destination file failed: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Errorf("destination file contents mismatch")
	}
}

// TestFinalizeStagedCollisionDifferent verifies different bytes with the same base name get a _<hash8> suffix without overwriting.
func TestFinalizeStagedCollisionDifferent(t *testing.T) {
	s := New(t.TempDir())
	mtime := time.Date(2023, 3, 15, 10, 0, 0, 0, time.UTC)

	d1 := []byte("file one")
	st1, _ := s.StageTemp(bytes.NewReader(d1), int64(len(d1)))
	r1, err := s.FinalizeStaged(st1.TempRel, "photos", "IMG.JPG", st1.SHA256, mtime)
	if err != nil {
		t.Fatalf("finalize 1 failed: %v", err)
	}

	d2 := []byte("file two completely different")
	st2, _ := s.StageTemp(bytes.NewReader(d2), int64(len(d2)))
	r2, err := s.FinalizeStaged(st2.TempRel, "photos", "IMG.JPG", st2.SHA256, mtime)
	if err != nil {
		t.Fatalf("finalize 2 failed: %v", err)
	}

	if r1.RelPath == r2.RelPath {
		t.Fatalf("colliding filename was not disambiguated: both are %q", r1.RelPath)
	}
	want := "photos/202303/IMG_" + st2.SHA256[:8] + ".JPG"
	if r2.RelPath != want {
		t.Errorf("second RelPath = %q, want %q", r2.RelPath, want)
	}
	// Original file must not be overwritten.
	got1, _ := os.ReadFile(r1.AbsPath)
	if !bytes.Equal(got1, d1) {
		t.Errorf("original file was modified")
	}
}

// TestFinalizeStagedIdempotent verifies identical bytes with the same base name do not create a second file.
func TestFinalizeStagedIdempotent(t *testing.T) {
	s := New(t.TempDir())
	mtime := time.Date(2023, 3, 15, 10, 0, 0, 0, time.UTC)
	data := []byte("same content")

	st1, _ := s.StageTemp(bytes.NewReader(data), int64(len(data)))
	r1, err := s.FinalizeStaged(st1.TempRel, "photos", "IMG.JPG", st1.SHA256, mtime)
	if err != nil {
		t.Fatalf("finalize 1 failed: %v", err)
	}
	st2, _ := s.StageTemp(bytes.NewReader(data), int64(len(data)))
	r2, err := s.FinalizeStaged(st2.TempRel, "photos", "IMG.JPG", st2.SHA256, mtime)
	if err != nil {
		t.Fatalf("finalize 2 failed: %v", err)
	}
	if r1.RelPath != r2.RelPath {
		t.Errorf("not idempotent: %q vs %q", r1.RelPath, r2.RelPath)
	}
	entries, _ := os.ReadDir(filepath.Dir(r1.AbsPath))
	if len(entries) != 1 {
		t.Errorf("want 1 file, got %d", len(entries))
	}
	// Second staging file should have been cleaned up.
	stag, _ := os.ReadDir(filepath.Join(s.Root(), ".staging"))
	if len(stag) != 0 {
		t.Errorf("staging not cleaned up after idempotent finalize: %d entries", len(stag))
	}
}

// TestFinalizeStagedTraversalRejected verifies a baseName attempting path traversal is rejected or sanitized by safeJoin.
func TestFinalizeStagedTraversalRejected(t *testing.T) {
	s := New(t.TempDir())
	data := []byte("x")
	st, _ := s.StageTemp(bytes.NewReader(data), int64(len(data)))

	res, err := s.FinalizeStaged(st.TempRel, "photos", "../../etc/passwd", st.SHA256, time.Time{})
	if err != nil {
		return // rejection is acceptable
	}
	// If no error, the destination must still stay within root (sanitized).
	rootAbs, _ := filepath.Abs(s.Root())
	absClean, _ := filepath.Abs(res.AbsPath)
	rel, relErr := filepath.Rel(rootAbs, absClean)
	if relErr != nil || len(rel) >= 2 && rel[0] == '.' && rel[1] == '.' {
		t.Fatalf("destination escaped root: %q", res.AbsPath)
	}
}
