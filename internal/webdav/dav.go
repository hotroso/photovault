// Package webdav implements the WebDAV subset required for Nextcloud auto-upload:
// PROPFIND, MKCOL, PUT, MOVE, DELETE under /remote.php/dav/files/<user>/...
// and chunked upload v2 under /remote.php/dav/uploads/<user>/... (see chunk.go).
package webdav

import (
	"context"
	"encoding/xml"
	"fmt"
	"hash"
	"hash/fnv"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hotroso/photovault/internal/config"
	"github.com/hotroso/photovault/internal/storage"
	"github.com/hotroso/photovault/internal/store"
)

// Handler serves WebDAV requests.
type Handler struct {
	cfg     *config.Config
	store   *storage.Storage
	pg      *store.Postgres
	logger  *slog.Logger
	filesNS string // prefix "/remote.php/dav/files/<user>"

	// dedupMu serializes the "lookup hash -> finalize file -> write index" critical section.
	// Without it, two identical files uploaded concurrently (the app runs up to 5 workers)
	// would both miss the hash lookup and land in photos/. Streaming data (StageTemp) stays
	// outside the lock so uploads remain concurrent; the locked section takes only a few ms.
	dedupMu sync.Mutex

	// hasPreview reports whether a preview can be generated for a given MIME type
	// (provided by dashboard, where thumbnail generation lives). nil means no previews.
	hasPreview func(mime string) bool
}

// SetPreviewSupport registers a predicate used by PROPFIND/SEARCH to populate nc:has-preview.
func (h *Handler) SetPreviewSupport(f func(mime string) bool) { h.hasPreview = f }

// NewHandler creates a WebDAV handler.
func NewHandler(cfg *config.Config, st *storage.Storage, pg *store.Postgres, logger *slog.Logger) *Handler {
	return &Handler{
		cfg:     cfg,
		store:   st,
		pg:      pg,
		logger:  logger,
		filesNS: "/remote.php/dav/files/" + cfg.User,
	}
}

// ServeFiles dispatches WebDAV methods under the files/ namespace.
func (h *Handler) ServeFiles(w http.ResponseWriter, r *http.Request) {
	rel := h.relFromFiles(r.URL.Path)
	switch r.Method {
	case "PROPFIND":
		h.propfind(w, r, rel)
	case "MKCOL":
		h.mkcol(w, r, rel)
	case "PUT":
		h.put(w, r, rel)
	case "MOVE":
		h.move(w, r, rel)
	case "DELETE":
		h.delete(w, r, rel)
	case "HEAD", "GET":
		h.get(w, r, rel)
	case "REPORT":
		// The app uses REPORT oc:filter-files to query favorites. Favorites are not
		// supported, so return an empty multistatus instead of 405.
		writeMultistatus(w, h.logger, newMultistatus())
	case "PROPPATCH":
		// The app sets custom properties (favorites, live photos, etc.). We do not
		// persist them, but return 200 OK so the app does not treat it as an error and retry.
		ms := newMultistatus()
		ms.Responses = append(ms.Responses, davResponse{
			Href:     r.URL.Path,
			Propstat: davPropstat{Status: "HTTP/1.1 200 OK"},
		})
		writeMultistatus(w, h.logger, ms)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// relFromFiles extracts the relative path after /remote.php/dav/files/.
// The result always starts with "<user>" so paths map cleanly under DataDir/<user>/...
func (h *Handler) relFromFiles(urlPath string) string {
	p := strings.TrimPrefix(urlPath, "/remote.php/dav/files/")
	p = strings.Trim(p, "/")
	if p == "" {
		return h.cfg.User
	}
	// p already starts with "<user>/..." (or just "<user>")
	return p
}

// ---- PROPFIND ----

type multistatus struct {
	XMLName   xml.Name      `xml:"d:multistatus"`
	XMLNSD    string        `xml:"xmlns:d,attr"`
	XMLNSOC   string        `xml:"xmlns:oc,attr"`
	XMLNSNC   string        `xml:"xmlns:nc,attr"`
	Responses []davResponse `xml:"d:response"`
}

type davResponse struct {
	Href     string      `xml:"d:href"`
	Propstat davPropstat `xml:"d:propstat"`
}

type davPropstat struct {
	Prop   davProp `xml:"d:prop"`
	Status string  `xml:"d:status"`
}

// davProp defines the properties returned to the app. Explicit namespace prefixes (d:/oc:/nc:)
// are preserved verbatim because the iOS app (SwiftyXMLParser) looks up those exact prefixed names.
type davProp struct {
	DisplayName   string        `xml:"d:displayname,omitempty"`
	ResourceType  *resourceType `xml:"d:resourcetype"`
	ContentLength *int64        `xml:"d:getcontentlength,omitempty"`
	ContentType   string        `xml:"d:getcontenttype,omitempty"`
	LastModified  string        `xml:"d:getlastmodified,omitempty"`
	ETag          string        `xml:"d:getetag,omitempty"`
	// oc:id is the primary key in the app's local DB; oc:fileid is used to request
	// /index.php/core/preview?fileId=. Without both fields the app cannot display photos.
	ID          string `xml:"oc:id,omitempty"`
	FileID      string `xml:"oc:fileid,omitempty"`
	Permissions string `xml:"oc:permissions,omitempty"`
	Size        *int64 `xml:"oc:size,omitempty"`
	HasPreview  string `xml:"nc:has-preview,omitempty"`
	UploadTime  int64  `xml:"nc:upload_time,omitempty"`
}

// instanceID is appended to fileid to form oc:id (matching Nextcloud's "%08d" + instanceid format).
const instanceID = "ocpvault1"

// dirFileIDBase separates virtual directory IDs from photo IDs (which come from
// Postgres identity sequences and are much smaller).
const dirFileIDBase = 2_000_000_000

func ocID(fileID int64) string { return fmt.Sprintf("%08d%s", fileID, instanceID) }

// dirFileID derives a stable ID for a virtual directory from its logical path.
func dirFileID(logical string) int64 {
	f := fnv.New32a()
	_, _ = f.Write([]byte(strings.Trim(logical, "/")))
	return dirFileIDBase + int64(f.Sum32()%1_000_000_000)
}

// davHref builds a percent-encoded WebDAV href for a logical path (e.g. "me/Photos/a b.jpg").
// Directories end with "/" (the app identifies the root folder by "/remote.php/dav/files/<user>/").
func davHref(logical string, dir bool) string {
	segs := strings.Split(strings.Trim(logical, "/"), "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	h := "/remote.php/dav/files/" + strings.Join(segs, "/")
	if dir {
		h += "/"
	}
	return h
}

func newMultistatus() multistatus {
	return multistatus{
		XMLNSD:  "DAV:",
		XMLNSOC: "http://owncloud.org/ns",
		XMLNSNC: "http://nextcloud.org/ns",
	}
}

type resourceType struct {
	Collection *struct{} `xml:"d:collection"`
}

func (h *Handler) propfind(w http.ResponseWriter, r *http.Request, rel string) {
	depth := r.Header.Get("Depth")
	if depth == "" {
		depth = "1"
	}

	ms := newMultistatus()
	ctx := r.Context()
	rel = strings.Trim(rel, "/")

	// M2 bidirectional mapping: the directory tree served to the app is built from
	// logical_path in Postgres, NOT by scanning physical directories (files live in photos/<yyyymm>/).

	// (1) Does rel point to an uploaded file? Return its real metadata.
	if ph, err := h.pg.GetByLogicalPath(ctx, rel); err == nil && ph != nil {
		ms.Responses = append(ms.Responses, h.responseForPhoto(davHref(rel, false), ph))
		writeMultistatus(w, h.logger, ms)
		return
	}

	// (2) Otherwise treat rel as a directory: return itself plus direct children (when Depth >= 1).
	// Descendants are also hashed into directory ETags so the app detects changes and refreshes.
	descendants, err := h.pg.ListByLogicalPrefix(ctx, rel+"/", 50000)
	if err != nil {
		h.logger.Warn("PROPFIND list descendants failed", "rel", rel, "err", err)
	}
	selfTag, subTags := dirETags(rel, descendants)
	ms.Responses = append(ms.Responses, dirResponse(rel, selfTag))

	if depth != "0" {
		for _, c := range immediateChildren(rel, descendants) {
			child := rel + "/" + c.name
			if c.isDir {
				ms.Responses = append(ms.Responses, dirResponse(child, subTags[c.name]))
			} else {
				ms.Responses = append(ms.Responses, h.responseForPhoto(davHref(child, false), c.photo))
			}
		}
	}

	writeMultistatus(w, h.logger, ms)
}

// dirETags computes ETags for dir and each direct subdirectory from the descendant
// list (logical_path + sha256). Adding, deleting, or renaming a photo changes the ETag.
func dirETags(dir string, photos []store.Photo) (string, map[string]string) {
	prefix := strings.TrimSuffix(dir, "/") + "/"
	self := fnv.New64a()
	subs := map[string]hash.Hash64{}
	for _, p := range photos {
		rest, ok := strings.CutPrefix(p.LogicalPath, prefix)
		if !ok || rest == "" {
			continue
		}
		line := p.LogicalPath + "|" + p.SHA256 + "\n"
		_, _ = self.Write([]byte(line))
		if seg, _, isDir := strings.Cut(rest, "/"); isDir && seg != "" {
			hs, ok := subs[seg]
			if !ok {
				hs = fnv.New64a()
				subs[seg] = hs
			}
			_, _ = hs.Write([]byte(line))
		}
	}
	out := make(map[string]string, len(subs))
	for seg, hs := range subs {
		out[seg] = fmt.Sprintf("%016x", hs.Sum64())
	}
	return fmt.Sprintf("%016x", self.Sum64()), out
}

// childEntry represents a direct child of the logical directory being queried by PROPFIND.
type childEntry struct {
	name  string
	isDir bool
	photo *store.Photo // set only when isDir is false
}

// immediateChildren extracts direct children of logical directory dir from photos whose
// logical_path starts with "dir/". A multi-segment remainder "dir/<seg>/..." yields a
// deduplicated subdirectory "<seg>"; a single-segment remainder yields a file "<seg>".
func immediateChildren(dir string, photos []store.Photo) []childEntry {
	dir = strings.TrimSuffix(dir, "/")
	prefix := dir + "/"
	seenDir := map[string]bool{}
	var out []childEntry
	for i := range photos {
		lp := photos[i].LogicalPath
		if !strings.HasPrefix(lp, prefix) {
			continue
		}
		rest := strings.TrimPrefix(lp, prefix)
		if rest == "" {
			continue
		}
		if idx := strings.IndexByte(rest, '/'); idx >= 0 {
			// Multiple segments remain -> intermediate subdirectory.
			seg := rest[:idx]
			if seg != "" && !seenDir[seg] {
				seenDir[seg] = true
				out = append(out, childEntry{name: seg, isDir: true})
			}
		} else {
			// Single segment -> direct file child.
			out = append(out, childEntry{name: rest, isDir: false, photo: &photos[i]})
		}
	}
	return out
}

// writeMultistatus writes a 207 Multi-Status response with the encoded XML body.
func writeMultistatus(w http.ResponseWriter, logger *slog.Logger, ms multistatus) {
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus) // 207
	_, _ = w.Write([]byte(xml.Header))
	enc := xml.NewEncoder(w)
	if err := enc.Encode(ms); err != nil {
		logger.Error("encode PROPFIND response failed", "err", err)
	}
}

// dirResponse builds a collection entry for PROPFIND. Directories under files/<user>/...
// are virtual (derived from logical_path in Postgres, requiring no directory on disk).
// Even when empty in DB, returning a valid empty collection (M1) lets the app accept the
// destination folder before uploading.
func dirResponse(logical, etag string) davResponse {
	var zero int64
	id := dirFileID(logical)
	return davResponse{
		Href: davHref(logical, true),
		Propstat: davPropstat{
			Prop: davProp{
				DisplayName:  path.Base(logical),
				ResourceType: &resourceType{Collection: &struct{}{}},
				LastModified: time.Now().UTC().Format(http.TimeFormat),
				ETag:         fmt.Sprintf("%q", etag),
				ID:           ocID(id),
				FileID:       strconv.FormatInt(id, 10),
				Permissions:  "RGDNVCK",
				Size:         &zero,
			},
			Status: "HTTP/1.1 200 OK",
		},
	}
}

// responseForPhoto builds a davResponse for a file from its DB record without statting disk.
func (h *Handler) responseForPhoto(href string, ph *store.Photo) davResponse {
	size := ph.Size
	name := ph.OriginalName
	if ph.LogicalPath != "" {
		name = path.Base(ph.LogicalPath)
	}
	hasPreview := "false"
	if h.hasPreview != nil && h.hasPreview(ph.MIME) && ph.Width >= 0 {
		hasPreview = "true"
	}
	return davResponse{
		Href: href,
		Propstat: davPropstat{
			Prop: davProp{
				DisplayName:   name,
				ResourceType:  &resourceType{},
				ContentLength: &size,
				ContentType:   ph.MIME,
				LastModified:  ph.TakenAt.UTC().Format(http.TimeFormat),
				ETag:          fmt.Sprintf("%q", etagOfHash(ph.SHA256)),
				ID:            ocID(ph.ID),
				FileID:        strconv.FormatInt(ph.ID, 10),
				Permissions:   "RGDNVW",
				Size:          &size,
				HasPreview:    hasPreview,
				UploadTime:    ph.UploadedAt.Unix(),
			},
			Status: "HTTP/1.1 200 OK",
		},
	}
}

// etagOfHash builds a stable ETag from a SHA-256 hex digest (first 16 chars suffice).
func etagOfHash(sha string) string {
	if len(sha) >= 16 {
		return sha[:16]
	}
	return sha
}

// ---- MKCOL ----

func (h *Handler) mkcol(w http.ResponseWriter, r *http.Request, rel string) {
	// M1 virtual WebDAV: the app creates destination folders (e.g. me/, me/InstantUpload)
	// before uploading, while physical files go to photos/<yyyymm>/. No physical directory
	// is created (avoiding empty me/ folders on disk); always return 201 Created.
	w.WriteHeader(http.StatusCreated) // 201
}

// ---- PUT (small files, direct upload) ----

func (h *Handler) put(w http.ResponseWriter, r *http.Request, rel string) {
	// Original date: prefer X-OC-Mtime, falling back to the app-generated filename
	// ("YY-MM-DD HH-MM-SS ...") so yyyymm and taken_at reflect capture time, not upload time.
	mtime := originalDate(parseOCMtime(r.Header.Get("X-OC-Mtime")), path.Base(rel))
	expected := int64(-1)
	if r.ContentLength > 0 {
		expected = r.ContentLength
	}

	// Stage first (single-pass hash), then route to photos/ or recyclebin/ via deduplication.
	staged, err := h.store.StageTemp(r.Body, expected)
	if err != nil {
		h.logger.Error("PUT stage failed", "rel", rel, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	res, _, fileID, err := h.storeWithDedup(r.Context(), staged, path.Base(rel), mtime, rel)
	if err != nil {
		// storeWithDedup already calls RemoveStaged on finalize failure.
		h.logger.Error("PUT store failed", "rel", rel, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	setUploadHeaders(w, fileID, res.SHA256)
	w.WriteHeader(http.StatusCreated) // 201
	h.logger.Info("saved photo", "rel", res.RelPath, "size", res.Size, "sha256", res.SHA256[:12])
}

// storeWithDedup finalizes a staged file by checking the global hash index: originals go to
// photos/ and duplicates go to recyclebin/ (is_trash=true, dup_of=original ID).
// Returns (*Result, dup, fileID, err). A DB lookup error never blocks backup — it falls back
// to treating the file as non-duplicate. fileID is returned via OC-FileId; for duplicates it
// is the original's ID, since that is the file visible when browsing the server.
func (h *Handler) storeWithDedup(ctx context.Context, staged *storage.StageResult, baseName string, mtime time.Time, logicalPath string) (res *storage.Result, dup bool, fileID int64, err error) {
	h.dedupMu.Lock()
	defer h.dedupMu.Unlock()

	existing, err := h.pg.GetBySHA256(ctx, staged.SHA256)
	if err != nil {
		h.logger.Warn("hash lookup failed, treating as non-duplicate", "hash", staged.SHA256[:12], "err", err)
		existing = nil
	}

	if existing != nil {
		res, ferr := h.store.FinalizeStaged(staged.TempRel, "recyclebin", baseName, staged.SHA256, mtime)
		if ferr != nil {
			_ = h.store.RemoveStaged(staged.TempRel)
			return nil, false, 0, ferr
		}
		dupOf := existing.ID
		h.indexPhoto(ctx, res, mtime, true, &dupOf, logicalPath)
		h.logger.Warn("duplicate detected, moved to recyclebin", "hash", staged.SHA256[:12], "rel", res.RelPath, "original", existing.RelPath)
		return res, true, existing.ID, nil
	}

	res, ferr := h.store.FinalizeStaged(staged.TempRel, "photos", baseName, staged.SHA256, mtime)
	if ferr != nil {
		_ = h.store.RemoveStaged(staged.TempRel)
		return nil, false, 0, ferr
	}
	id := h.indexPhoto(ctx, res, mtime, false, nil, logicalPath)
	return res, false, id, nil
}

// ---- MOVE (rename / move within files/) ----

func (h *Handler) move(w http.ResponseWriter, r *http.Request, rel string) {
	dest := destRelFromHeader(r.Header.Get("Destination"))
	if dest == "" {
		http.Error(w, "missing Destination header", http.StatusBadRequest)
		return
	}
	ctx := r.Context()

	// M2: MOVE operates on logical paths. Physical files live in photos/<yyyymm>/ by capture
	// date, independent of logical folder/name, so renaming/moving in the app only updates
	// the logical mapping (logical_path + original_name) without touching disk.
	if ph, err := h.pg.GetByLogicalPath(ctx, rel); err == nil && ph != nil {
		if uerr := h.pg.UpdateLogicalPath(ctx, ph.RelPath, dest, path.Base(dest)); uerr != nil {
			h.logger.Warn("MOVE update logical mapping failed", "rel", rel, "dest", dest, "err", uerr)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent) // 204
		return
	}

	http.Error(w, "Not Found", http.StatusNotFound)
}

// ---- DELETE ----

func (h *Handler) delete(w http.ResponseWriter, r *http.Request, rel string) {
	ctx := r.Context()
	// M2: DELETE by logical path. Look up in DB, then remove physical file and index row.
	if ph, err := h.pg.GetByLogicalPath(ctx, rel); err == nil && ph != nil {
		if rerr := h.store.Remove(ph.RelPath); rerr != nil {
			h.logger.Warn("failed to remove physical file", "rel", ph.RelPath, "err", rerr)
		}
		if derr := h.pg.DeletePhotoByRelPath(ctx, ph.RelPath); derr != nil {
			h.logger.Warn("failed to delete DB record", "rel", ph.RelPath, "err", derr)
		}
		w.WriteHeader(http.StatusNoContent) // 204
		return
	}

	// Fallback: no logical mapping found -> attempt direct removal by physical path.
	if err := h.store.Remove(rel); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent) // 204
}

// ---- GET / HEAD ----

func (h *Handler) get(w http.ResponseWriter, r *http.Request, rel string) {
	// M2: map logical -> physical path via Postgres (photos/<yyyymm>/...), since app paths
	// differ from the on-disk layout.
	physRel := rel
	if ph, err := h.pg.GetByLogicalPath(r.Context(), rel); err == nil && ph != nil {
		physRel = ph.RelPath
	}

	fi, _, err := h.store.Stat(physRel)
	if err != nil || fi.IsDir() {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}
	f, err := h.store.Open(physRel)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", contentTypeByExt(fi.Name()))
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	if r.Method == "HEAD" {
		return
	}
	_, _ = io.Copy(w, f)
}

// indexPhoto upserts a photo record into Postgres (no-op if Postgres is not configured).
// isTrash and dupOf mark duplicate files placed in recyclebin/.
// logicalPath is the app-facing path (M2), e.g. "me/Photos/IMG_0001.jpg".
func (h *Handler) indexPhoto(ctx context.Context, res *storage.Result, mtime time.Time, isTrash bool, dupOf *int64, logicalPath string) int64 {
	taken := mtime
	if taken.IsZero() {
		taken = time.Now()
	}
	// Derive original_name from logicalPath (app-supplied name) rather than the physical
	// filename (which may have a collision-avoidance hash suffix).
	origName := path.Base(res.RelPath)
	if logicalPath != "" {
		origName = path.Base(logicalPath)
	}
	ph := store.Photo{
		RelPath:      res.RelPath,
		OriginalName: origName,
		Size:         res.Size,
		SHA256:       res.SHA256,
		TakenAt:      taken,
		MIME:         contentTypeByExt(res.RelPath),
		IsTrash:      isTrash,
		DupOf:        dupOf,
		LogicalPath:  logicalPath,
	}
	id, err := h.pg.UpsertPhotoID(ctx, ph)
	if err != nil {
		h.logger.Warn("postgres index upsert failed", "rel", res.RelPath, "err", err)
	}
	return id
}

// setUploadHeaders writes the Nextcloud response headers expected after a successful upload.
//
// IMPORTANT: the iOS app only treats an upload as complete when OC-FileId is present.
// Without it, the app skips marking the asset as uploaded (causing repeated re-uploads)
// and never deletes local copies when "Delete after upload" is enabled.
func setUploadHeaders(w http.ResponseWriter, fileID int64, sha string) {
	etag := fmt.Sprintf("%q", etagOfHash(sha))
	w.Header().Set("OC-ETag", etag)
	w.Header().Set("ETag", etag)
	if fileID > 0 {
		w.Header().Set("OC-FileId", ocID(fileID))
		w.Header().Set("X-NC-Permissions", "RGDNVW")
	}
}
