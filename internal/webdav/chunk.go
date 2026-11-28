package webdav

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ServeUploads handles chunked upload v2 under /remote.php/dav/uploads/<user>/...
//
// Flow (per Nextcloud docs):
//
//	MKCOL  /uploads/<user>/<uuid>            (+ Destination)  -> create chunk directory
//	PUT    /uploads/<user>/<uuid>/00001      (+ Destination)  -> write individual chunk
//	MOVE   /uploads/<user>/<uuid>/.file      (+ Destination)  -> assemble -> final file
//	DELETE /uploads/<user>/<uuid>                             -> abort
func (h *Handler) ServeUploads(w http.ResponseWriter, r *http.Request) {
	rel := h.relFromUploads(r.URL.Path) // e.g. "<user>/<uuid>" or "<user>/<uuid>/00001"
	switch r.Method {
	case "MKCOL":
		h.uploadMkcol(w, rel)
	case "PUT":
		h.uploadPutChunk(w, r, rel)
	case "MOVE":
		h.uploadAssemble(w, r, rel)
	case "DELETE":
		h.uploadAbort(w, rel)
	case "PROPFIND":
		// Some clients PROPFIND the upload directory; an empty 207 response is sufficient.
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = w.Write([]byte(`<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"></d:multistatus>`))
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// relFromUploads extracts the relative upload path under /remote.php/dav/uploads/.
func (h *Handler) relFromUploads(urlPath string) string {
	p := strings.TrimPrefix(urlPath, "/remote.php/dav/uploads/")
	return strings.Trim(p, "/")
}

// chunkDirRel maps "<user>/<uuid>[/chunk]" to the temp path ".uploads/<user>/<uuid>[/chunk]".
func chunkDirRel(rel string) string {
	return filepath.ToSlash(filepath.Join(".uploads", rel))
}

func (h *Handler) uploadMkcol(w http.ResponseWriter, rel string) {
	if err := h.store.Mkdir(chunkDirRel(rel)); err != nil {
		h.logger.Error("upload MKCOL failed", "rel", rel, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) uploadPutChunk(w http.ResponseWriter, r *http.Request, rel string) {
	// rel = "<user>/<uuid>/<chunkName>"
	expected := int64(-1)
	if r.ContentLength > 0 {
		expected = r.ContentLength
	}
	res, err := h.store.WriteAtomic(chunkDirRel(rel), r.Body, expected, time.Time{})
	if err != nil {
		h.logger.Error("upload PUT chunk failed", "rel", rel, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("OC-ETag", fmt.Sprintf("%q", res.SHA256[:16]))
	w.WriteHeader(http.StatusCreated)
}

// uploadAssemble handles MOVE .../.file by concatenating chunks in sorted name order into the final file.
func (h *Handler) uploadAssemble(w http.ResponseWriter, r *http.Request, rel string) {
	dest := destRelFromHeader(r.Header.Get("Destination"))
	if dest == "" {
		http.Error(w, "missing Destination header", http.StatusBadRequest)
		return
	}
	// Original date: use X-OC-Mtime if present, otherwise parse from the destination filename
	// (large videos also follow "YY-MM-DD HH-MM-SS ..."). See originalDate in helpers.go.
	mtime := originalDate(parseOCMtime(r.Header.Get("X-OC-Mtime")), filepath.Base(dest))

	// rel = "<user>/<uuid>/.file" -> chunk directory is "<user>/<uuid>"
	uuidRel := strings.TrimSuffix(rel, "/.file")
	uuidRel = strings.TrimSuffix(uuidRel, "/")

	chunkDirAbs := filepath.Join(h.store.Root(), filepath.FromSlash(chunkDirRel(uuidRel)))
	entries, err := os.ReadDir(chunkDirAbs)
	if err != nil {
		h.logger.Error("failed to read chunk directory", "dir", chunkDirAbs, "err", err)
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}

	// Collect chunk files (ignoring .part) and sort by name (00001, 00002, ...).
	var names []string
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".part") || e.Name() == ".file" {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	if len(names) == 0 {
		http.Error(w, "no chunks found", http.StatusBadRequest)
		return
	}

	// Build a sequential reader across all chunks.
	readers := make([]io.Reader, 0, len(names))
	files := make([]*os.File, 0, len(names))
	for _, n := range names {
		f, err := os.Open(filepath.Join(chunkDirAbs, n))
		if err != nil {
			closeAll(files)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		files = append(files, f)
		readers = append(readers, f)
	}
	multi := io.MultiReader(readers...)

	// Verify total length if the client provided OC-Total-Length.
	expected := int64(-1)
	if tl := r.Header.Get("OC-Total-Length"); tl != "" {
		if v, perr := parseInt64(tl); perr == nil {
			expected = v
		}
	}

	// Stage first (single-pass hash), then route to photos/ or recyclebin/ via deduplication.
	staged, err := h.store.StageTemp(multi, expected)
	closeAll(files)
	if err != nil {
		h.logger.Error("assemble and stage chunks failed", "dest", dest, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// Clean up temporary chunk directory.
	_ = h.store.Remove(chunkDirRel(uuidRel))

	res, _, fileID, err := h.storeWithDedup(r.Context(), staged, filepath.Base(dest), mtime, dest)
	if err != nil {
		h.logger.Error("save assembled file failed", "dest", dest, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	setUploadHeaders(w, fileID, res.SHA256)
	w.WriteHeader(http.StatusCreated) // 201
	h.logger.Info("assembled and saved chunked upload", "dest", res.RelPath, "size", res.Size, "chunks", len(names), "sha256", res.SHA256[:12])
}

func (h *Handler) uploadAbort(w http.ResponseWriter, rel string) {
	// rel may be "<user>/<uuid>" or include a trailing chunk name; remove the entire uuid directory.
	parts := strings.Split(rel, "/")
	if len(parts) >= 2 {
		rel = parts[0] + "/" + parts[1]
	}
	_ = h.store.Remove(chunkDirRel(rel))
	w.WriteHeader(http.StatusNoContent)
}

func closeAll(files []*os.File) {
	for _, f := range files {
		_ = f.Close()
	}
}

func parseInt64(s string) (int64, error) {
	var v int64
	_, err := fmt.Sscanf(strings.TrimSpace(s), "%d", &v)
	return v, err
}
