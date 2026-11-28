// Package dashboard serves the web UI for browsing backed-up photos: thumbnails + date filtering.
//
// Built-in thumbnails are generated only for JPEG/PNG images (standard library). HEIC/video
// files display a card with an icon + metadata and open the original file on click.
// Thumbnails NEVER touch original files.
package dashboard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"image"
	"image/jpeg"
	_ "image/png"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/draw"

	"github.com/hotroso/photovault/internal/config"
	"github.com/hotroso/photovault/internal/storage"
	"github.com/hotroso/photovault/internal/store"
)

// Dashboard bundles dependencies for the photo viewing pages.
type Dashboard struct {
	cfg    *config.Config
	store  *storage.Storage
	pg     *store.Postgres
	logger *slog.Logger

	// thumbSem limits how many thumbnails are decoded concurrently. Decoding a
	// 48MP image takes ~75–200MB of RAM; browsers (HTTP/2 via Caddy) can fire
	// dozens of /thumb requests at once → without a limit this will OOM.
	thumbSem chan struct{}

	tools thumbTools // vipsthumbnail/ffmpeg discovered at startup
}

const (
	// Thumbnails are sized by HEIGHT because the gallery uses a row layout: 360px
	// is sharp enough for ~180–230px rows on HiDPI displays. Panoramas cap width.
	thumbHeight      = 360
	thumbMaxWidth    = 1080
	thumbMaxPixels   = 64_000_000 // reject images > 64MP (decompression bomb protection; iPhone 48MP still passes)
	thumbConcurrency = 2          // maximum concurrent decodes
	thumbCacheDir    = ".thumbs"  // cache inside DataDir; reindex/verify already skips this directory
	thumbCacheVer    = "v2"       // bump when changing thumbnail generation to invalidate old cache

	pageDefault = 150 // number of photos per page for /api/photos
	pageMax     = 500
)

//go:embed static
var staticFiles embed.FS

// StaticHandler serves /static/ (gallery JS/CSS embedded in the binary).
func StaticHandler() http.Handler {
	sub, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic(err) // only happens if go:embed path is wrong — build-time bug
	}
	files := http.StripPrefix("/static/", http.FileServerFS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Small files; no-cache so browsers pick up new deployments immediately.
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
}

var errThumbTooLarge = errors.New("image too large to generate thumbnail")

// New creates a new Dashboard.
func New(cfg *config.Config, st *storage.Storage, pg *store.Postgres, logger *slog.Logger) *Dashboard {
	tools := detectThumbTools()
	logger.Info("thumbnail tools", "vipsthumbnail", tools.vips != "", "ffmpeg", tools.ffmpeg != "")
	return &Dashboard{
		cfg:      cfg,
		store:    st,
		pg:       pg,
		logger:   logger,
		thumbSem: make(chan struct{}, thumbConcurrency),
		tools:    tools,
	}
}

type viewItem struct {
	RelPath string
	Name    string
	SizeKB  int64
	TakenAt string
	IsImage bool // JPEG/PNG → has thumbnail; others display an icon
	MIME    string
	IsTrash bool   // true when displayed on the recycle bin page
	DupInfo string // original filename that this file duplicates (used on the recycle bin page only)
}

var page = template.Must(template.New("dash").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>iPhone Photo Backup</title>
<style>
 body{font-family:system-ui,sans-serif;margin:0;background:#fafafa;color:#1a1a1a}
 header{position:sticky;top:0;z-index:10;padding:1rem 1.5rem;background:rgba(255,255,255,.95);backdrop-filter:blur(6px);border-bottom:1px solid #eee;display:flex;gap:1rem;align-items:center;flex-wrap:wrap}
 h1{font-size:1.1rem;margin:0}
 .stat{color:#666;font-size:.9rem}
 form{margin-left:auto;display:flex;gap:.5rem;align-items:center}
 input[type=date]{padding:.35rem;border:1px solid #ccc;border-radius:6px}
 .grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(150px,1fr));gap:12px;padding:1.5rem}
 .cell{background:#fff;border:1px solid #eee;border-radius:10px;overflow:hidden;text-decoration:none;color:inherit}
 .cell img{width:100%;height:150px;object-fit:cover;display:block;background:#f0f0f0}
 .icon{width:100%;height:150px;display:grid;place-items:center;font-size:2.5rem;background:#eef2f5}
 .meta{padding:.5rem;font-size:.75rem}
 .meta .nm{font-weight:600;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
 .meta .sub{color:#888}
 .meta .dup{color:#b45309;font-style:italic;margin-top:.15rem}
 .empty{padding:3rem;text-align:center;color:#888}
 nav{display:flex;gap:.75rem}
 nav a{text-decoration:none;color:#555;padding:.35rem .6rem;border-radius:6px}
 nav a.active{background:#1a1a1a;color:#fff}
 .actions{display:flex;gap:.4rem;padding:0 .5rem .5rem}
 .actions form{margin:0}
 .actions button{flex:1;padding:.3rem;font-size:.7rem;border:1px solid #ccc;border-radius:6px;background:#f7f7f7;cursor:pointer}
 .actions button.danger{color:#b00020;border-color:#f0c0c8}
</style>
<link rel="stylesheet" href="/static/gallery.css">
</head><body>
<header>
 <h1>iPhone Photo Backup</h1>
 <nav>
   <a href="/dashboard" class="{{if not .Trash}}active{{end}}">Photos</a>
   <a href="/dashboard?view=trash" class="{{if .Trash}}active{{end}}">Recycle Bin ({{.TrashCount}})</a>
 </nav>
 <span class="stat">{{.Count}} items · user <code>{{.User}}</code></span>
 {{if not .Trash}}
 <form method="GET" action="/dashboard">
   <label>Date: <input type="date" name="date" value="{{.Date}}"></label>
   <button type="submit">Filter</button>
   {{if .Date}}<a href="/dashboard">Clear filter</a>{{end}}
 </form>
 {{end}}
</header>
{{if not .Trash}}
<main class="jg-wrap">
 <div id="gallery" data-date="{{.Date}}"></div>
 <p id="gallery-status" role="status" aria-live="polite"></p>
</main>
<div id="lb" class="lb" role="dialog" aria-modal="true" aria-label="Photo viewer" hidden>
 <div class="lb-stage"></div>
 <button type="button" class="lb-btn lb-close" aria-label="Close">✕</button>
 <button type="button" class="lb-btn lb-prev" aria-label="Previous photo">‹</button>
 <button type="button" class="lb-btn lb-next" aria-label="Next photo">›</button>
 <div class="lb-bar"><span class="lb-cap"></span><a class="lb-open" target="_blank" rel="noopener">Open original</a></div>
</div>
<script src="/static/gallery.js" defer></script>
{{else if .Items}}
<div class="grid">
 {{range .Items}}
 {{if .IsTrash}}
 <div class="cell">
   <a href="/media?path={{.RelPath}}" target="_blank">
     {{if .IsImage}}<img loading="lazy" src="/thumb?path={{.RelPath}}" alt="{{.Name}}">
     {{else}}<div class="icon">{{if eq .MIME "video/quicktime"}}🎞️{{else if eq .MIME "video/mp4"}}🎞️{{else}}🖼️{{end}}</div>{{end}}
   </a>
   <div class="meta"><div class="nm">{{.Name}}</div><div class="sub">{{.TakenAt}} · {{.SizeKB}} KB</div><div class="dup">duplicate of {{if .DupInfo}}{{.DupInfo}}{{else}}(unknown original){{end}}</div></div>
   <div class="actions">
     <form method="POST" action="/trash/restore"><input type="hidden" name="rel" value="{{.RelPath}}"><button type="submit">Restore</button></form>
     <form method="POST" action="/trash/delete"><input type="hidden" name="rel" value="{{.RelPath}}"><button type="submit" class="danger">Delete permanently</button></form>
   </div>
 </div>
 {{else}}
 <a class="cell" href="/media?path={{.RelPath}}" target="_blank">
   {{if .IsImage}}<img loading="lazy" src="/thumb?path={{.RelPath}}" alt="{{.Name}}">
   {{else}}<div class="icon">{{if eq .MIME "video/quicktime"}}🎞️{{else if eq .MIME "video/mp4"}}🎞️{{else}}🖼️{{end}}</div>{{end}}
   <div class="meta"><div class="nm">{{.Name}}</div><div class="sub">{{.TakenAt}} · {{.SizeKB}} KB</div></div>
 </a>
 {{end}}
 {{end}}
</div>
{{else}}
<div class="empty">Recycle bin is empty.</div>
{{end}}
</body></html>`))

// Index serves GET /dashboard (?date=YYYY-MM-DD to filter, ?view=trash for recycle bin).
//
// The main photos page returns only the HTML shell; gallery.js loads photos
// incrementally via /api/photos (infinite scroll). The recycle bin page is still
// server-rendered because the item count is small.
func (d *Dashboard) Index(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	dateStr := r.URL.Query().Get("date")
	if dateStr != "" {
		if _, err := time.ParseInLocation("2006-01-02", dateStr, time.Local); err != nil {
			dateStr = "" // invalid date → clear filter
		}
	}
	trashView := r.URL.Query().Get("view") == "trash"

	trashCount, err := d.pg.CountByTrash(ctx, true)
	if err != nil {
		d.logger.Error("failed to count trash items", "err", err)
	}
	count, err := d.pg.CountByTrash(ctx, false)
	if err != nil {
		d.logger.Error("failed to count photos", "err", err)
	}

	items := make([]viewItem, 0)
	if trashView {
		trash, err := d.pg.ListTrash(ctx, 2000)
		if err != nil {
			d.logger.Error("failed to query recycle bin", "err", err)
		}
		for _, p := range trash {
			dupInfo := ""
			if p.DupOf != nil {
				if orig, gerr := d.pg.GetByID(ctx, *p.DupOf); gerr != nil {
					d.logger.Error("failed to look up duplicate original", "err", gerr, "dup_of", *p.DupOf)
				} else if orig != nil {
					dupInfo = orig.OriginalName
					if dupInfo == "" {
						dupInfo = orig.RelPath
					}
				}
			}
			items = append(items, viewItem{
				RelPath: p.RelPath,
				Name:    p.OriginalName,
				SizeKB:  p.Size / 1024,
				TakenAt: p.TakenAt.Local().Format("2006-01-02 15:04"),
				IsImage: d.canThumb(p.MIME),
				MIME:    p.MIME,
				IsTrash: true,
				DupInfo: dupInfo,
			})
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	data := struct {
		User       string
		Count      int64
		Date       string
		Trash      bool
		TrashCount int64
		Items      []viewItem
	}{d.cfg.User, count, dateStr, trashView, trashCount, items}
	if err := page.Execute(w, data); err != nil {
		d.logger.Error("failed to render dashboard", "err", err)
	}
}

// apiPhoto is a single item returned to gallery.js.
type apiPhoto struct {
	Path   string `json:"path"`   // physical rel_path, used for /thumb and /media
	Name   string `json:"name"`   // original filename
	Taken  string `json:"taken"`  // "2006-01-02T15:04" local time (first 7 chars = month key)
	Label  string `json:"label"`  // formatted display date/time
	SizeKB int64  `json:"sizeKB"` // file size in KB
	Kind   string `json:"kind"`   // "image" | "video" | "other"
	Thumb  bool   `json:"thumb"`  // has /thumb (images, HEIC via vips, video poster via ffmpeg)
	W      int    `json:"w"`      // EXIF-oriented display dimensions; 0 = unknown
	H      int    `json:"h"`
}

// APIPhotos serves GET /api/photos?cursor=&limit=&date= — a page of photos for
// the infinite-scroll gallery. Uses keyset pagination on (taken_at, id): returns
// "next" to fetch the following page, or empty when exhausted.
func (d *Dashboard) APIPhotos(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()

	limit := pageDefault
	if v, err := strconv.Atoi(q.Get("limit")); err == nil && v > 0 {
		limit = min(v, pageMax)
	}

	var after *store.PageCursor
	if c := q.Get("cursor"); c != "" {
		pc, ok := parseCursor(c)
		if !ok {
			http.Error(w, "invalid cursor", http.StatusBadRequest)
			return
		}
		after = &pc
	}

	var from, to *time.Time
	if ds := q.Get("date"); ds != "" {
		day, err := time.ParseInLocation("2006-01-02", ds, time.Local)
		if err != nil {
			http.Error(w, "invalid date", http.StatusBadRequest)
			return
		}
		next := day.AddDate(0, 0, 1)
		from, to = &day, &next
	}

	// Fetch 1 extra record to know whether another page exists.
	photos, err := d.pg.ListPage(ctx, after, from, to, limit+1)
	if err != nil {
		d.logger.Error("failed to query photo page", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	hasMore := len(photos) > limit
	if hasMore {
		photos = photos[:limit]
	}
	d.fillDimensions(ctx, photos)

	resp := struct {
		Items []apiPhoto `json:"items"`
		Next  string     `json:"next"`
	}{Items: make([]apiPhoto, 0, len(photos))}
	for _, p := range photos {
		t := p.TakenAt.Local()
		item := apiPhoto{
			Path:   p.RelPath,
			Name:   p.OriginalName,
			Taken:  t.Format("2006-01-02T15:04"),
			Label:  t.Format("02/01/2006 15:04"),
			SizeKB: p.Size / 1024,
			Kind:   mediaKind(p.MIME),
			Thumb:  d.canThumb(p.MIME) && p.Width >= 0,
		}
		if p.Width > 0 && p.Height > 0 {
			item.W, item.H = p.Width, p.Height
		}
		resp.Items = append(resp.Items, item)
	}
	if hasMore {
		last := photos[len(photos)-1]
		resp.Next = fmt.Sprintf("%d_%d", last.TakenAt.UnixNano(), last.ID)
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		d.logger.Warn("failed to encode photo page JSON", "err", err)
	}
}

// parseCursor parses a cursor in the format "<taken_at unix nano>_<id>".
func parseCursor(s string) (store.PageCursor, bool) {
	ns, id, ok := strings.Cut(s, "_")
	if !ok {
		return store.PageCursor{}, false
	}
	n, err1 := strconv.ParseInt(ns, 10, 64)
	i, err2 := strconv.ParseInt(id, 10, 64)
	if err1 != nil || err2 != nil {
		return store.PageCursor{}, false
	}
	return store.PageCursor{TakenAt: time.Unix(0, n), ID: i}, true
}

// fillDimensions measures dimensions for photos that don't have them yet (first view)
// and persists them to the DB so subsequent requests avoid reading files. Reads only
// headers + EXIF without decoding pixels; up to 4 files concurrently.
func (d *Dashboard) fillDimensions(ctx context.Context, photos []store.Photo) {
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i := range photos {
		p := &photos[i]
		if p.Width != 0 || !isThumbnailable(p.MIME) {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			p.Width, p.Height = d.measure(p.RelPath)
			if err := d.pg.SetDimensions(ctx, p.ID, p.Width, p.Height); err != nil {
				d.logger.Warn("failed to save image dimensions", "rel", p.RelPath, "err", err)
			}
		}()
	}
	wg.Wait()
}

// measure returns the EXIF-oriented display dimensions of an image, or -1,-1 on error.
func (d *Dashboard) measure(rel string) (int, int) {
	f, err := d.store.Open(rel)
	if err != nil {
		return -1, -1
	}
	defer f.Close()
	cfg, _, orientation, err := imageMeta(f)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return -1, -1
	}
	if swapsAxes(orientation) {
		return cfg.Height, cfg.Width
	}
	return cfg.Width, cfg.Height
}

// mediaKind classifies a MIME type so the gallery knows how to render it (image vs video with play button).
func mediaKind(mime string) string {
	m := strings.ToLower(mime)
	switch {
	case strings.HasPrefix(m, "image/"):
		return "image"
	case strings.HasPrefix(m, "video/"):
		return "video"
	default:
		return "other"
	}
}

// TrashDelete serves POST /trash/delete — permanently deletes a file in the
// recycle bin from both disk AND index. Only accepts rel paths under recyclebin/.
func (d *Dashboard) TrashDelete(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	rel := r.FormValue("rel")
	if !isRecyclebinRel(rel) {
		http.Error(w, "can only delete files in the recycle bin", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	if err := d.store.Remove(rel); err != nil {
		d.logger.Error("failed to remove trash file from disk", "err", err, "rel", rel)
		http.Error(w, "failed to delete file", http.StatusInternalServerError)
		return
	}
	if err := d.pg.DeletePhotoByRelPath(ctx, rel); err != nil {
		d.logger.Error("failed to delete trash record from DB", "err", err, "rel", rel)
	}
	d.logger.Info("permanently deleted trash file", "rel", rel)
	http.Redirect(w, r, "/dashboard?view=trash", http.StatusSeeOther)
}

// TrashRestore serves POST /trash/restore — restores a file from recyclebin/
// back to photos/ (collision-safe), updating is_trash=false, dup_of=NULL. The file
// move on disk is the source of truth; the DB follows. Only accepts rel under recyclebin/.
func (d *Dashboard) TrashRestore(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	rel := r.FormValue("rel")
	if !isRecyclebinRel(rel) {
		http.Error(w, "can only restore files in the recycle bin", http.StatusBadRequest)
		return
	}
	ctx := r.Context()

	// Preserve original date: read mtime from the file on disk (MoveCollisionSafe also preserves yyyymm from rel).
	var mtime time.Time
	if fi, _, serr := d.store.Stat(rel); serr == nil {
		mtime = fi.ModTime()
	}

	res, err := d.store.MoveCollisionSafe(rel, "photos", mtime)
	if err != nil {
		d.logger.Error("failed to restore file from recycle bin", "err", err, "rel", rel)
		http.Error(w, "restore failed", http.StatusInternalServerError)
		return
	}
	if err := d.pg.SetTrashState(ctx, rel, res.RelPath, false, nil); err != nil {
		d.logger.Error("failed to update restored state in DB", "err", err, "rel", rel, "new", res.RelPath)
	}
	d.logger.Info("restored file from recycle bin", "from", rel, "to", res.RelPath)
	http.Redirect(w, r, "/dashboard?view=trash", http.StatusSeeOther)
}

// Thumb serves GET /thumb?path=... — JPEG thumbnail (360px height) for JPEG/PNG images.
//
// Overload protection:
//   - Disk cache (.thumbs/): each image is decoded ONCE; subsequent views read
//     the small cached file.
//   - Semaphore: at most thumbConcurrency concurrent decodes; other requests queue
//     and abort if the browser cancels the request (scrolled past).
//   - DecodeConfig first: rejects images exceeding thumbMaxPixels before allocating RAM.
func (d *Dashboard) Thumb(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	if rel == "" {
		http.Error(w, "missing path", http.StatusBadRequest)
		return
	}
	d.serveThumb(w, r, rel)
}

// CanThumb reports whether a preview can be generated for this MIME type
// (used by WebDAV to advertise nc:has-preview to the app).
func (d *Dashboard) CanThumb(mime string) bool { return d.canThumb(mime) }

// Preview serves GET /index.php/core/preview?fileId=... — the Nextcloud preview
// endpoint called by the iOS app for photo grids. fileId is the photo ID in the DB
// (oc:fileid in PROPFIND/SEARCH). Returns the cached thumbnail (360px height);
// the app's x/y/a/mode parameters are ignored — the app scales/crops on display.
func (d *Dashboard) Preview(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.URL.Query().Get("fileId"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "missing fileId", http.StatusBadRequest)
		return
	}
	p, err := d.pg.GetByID(r.Context(), id)
	if err != nil {
		d.logger.Error("failed to look up photo for preview", "fileId", id, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if p == nil || p.IsTrash {
		http.NotFound(w, r)
		return
	}
	// Content-based ETag so the app can cache previews (sends If-None-Match next time → 304).
	if len(p.SHA256) >= 16 {
		w.Header().Set("ETag", `"`+p.SHA256[:16]+`"`)
	}
	d.serveThumb(w, r, p.RelPath)
}

// serveThumb serves the thumbnail for rel: reads from cache, or generates it (concurrency-limited).
func (d *Dashboard) serveThumb(w http.ResponseWriter, r *http.Request, rel string) {
	fi, srcAbs, err := d.store.Stat(rel)
	if err != nil || fi.IsDir() {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}

	cacheRel := thumbCacheRel(rel, fi)
	if d.serveCachedThumb(w, r, cacheRel) {
		return
	}

	mime := mimeByExt(rel)
	if !d.canThumb(mime) {
		http.Error(w, "format does not support thumbnails", http.StatusUnsupportedMediaType)
		return
	}

	// Wait for a decode slot; abort immediately if the client cancelled the request.
	select {
	case d.thumbSem <- struct{}{}:
		defer func() { <-d.thumbSem }()
	case <-r.Context().Done():
		return
	}

	// While waiting, another request may have finished generating this thumbnail.
	if d.serveCachedThumb(w, r, cacheRel) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), thumbTimeout)
	defer cancel()
	if err := d.ensureThumb(ctx, rel, srcAbs, mime, fi, false); err != nil {
		if r.Context().Err() != nil {
			return // client cancelled request (scrolled past)
		}
		if errors.Is(err, errThumbTooLarge) {
			d.logger.Warn("skipping thumbnail for oversized image", "rel", rel)
			http.Error(w, "image too large", http.StatusRequestEntityTooLarge)
			return
		}
		d.logger.Warn("failed to generate thumbnail", "rel", rel, "err", err)
		http.Error(w, "failed to generate thumbnail", http.StatusUnsupportedMediaType)
		return
	}
	if !d.serveCachedThumb(w, r, cacheRel) {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// renderThumb decodes the original image, scales it down to thumbHeight, applies
// EXIF Orientation, and returns the encoded JPEG bytes.
func (d *Dashboard) renderThumb(rel string) ([]byte, error) {
	f, err := d.store.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	// Read dimension header + EXIF first — cheap, no pixel decoding.
	cfg, _, orientation, err := imageMeta(f)
	if err != nil {
		return nil, err
	}
	if int64(cfg.Width)*int64(cfg.Height) > thumbMaxPixels {
		return nil, errThumbTooLarge
	}

	src, _, err := image.Decode(f)
	if err != nil {
		return nil, err
	}

	// Compute size in DISPLAY orientation, then scale in storage orientation and
	// rotate last (rotating the small thumbnail is cheap).
	swap := swapsAxes(orientation)
	dispW, dispH := cfg.Width, cfg.Height
	if swap {
		dispW, dispH = dispH, dispW
	}
	tw, th := thumbSize(dispW, dispH)
	pw, ph := tw, th
	if swap {
		pw, ph = th, tw
	}

	scaled := image.NewRGBA(image.Rect(0, 0, pw, ph))
	// ApproxBiLinear is many times faster than CatmullRom with negligible quality
	// difference at thumbnail size. draw.Src prevents transparent PNGs from turning black.
	draw.ApproxBiLinear.Scale(scaled, scaled.Bounds(), src, src.Bounds(), draw.Src, nil)
	out := applyOrientation(scaled, orientation)

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: 80}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// thumbSize computes thumbnail dimensions: height thumbHeight, max width
// thumbMaxWidth, without upscaling small images.
func thumbSize(w, h int) (int, int) {
	s := float64(thumbHeight) / float64(h)
	if float64(w)*s > thumbMaxWidth {
		s = thumbMaxWidth / float64(w)
	}
	if s > 1 {
		s = 1
	}
	return max(1, int(math.Round(float64(w)*s))), max(1, int(math.Round(float64(h)*s)))
}

// serveCachedThumb serves the cached thumbnail if present. Returns false on cache miss.
func (d *Dashboard) serveCachedThumb(w http.ResponseWriter, r *http.Request, cacheRel string) bool {
	cf, err := d.store.Open(cacheRel)
	if err != nil {
		return false
	}
	defer cf.Close()
	st, err := cf.Stat()
	if err != nil || st.Size() == 0 {
		return false
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeContent(w, r, "", st.ModTime(), cf)
	return true
}

// thumbCacheRel computes the cache path for rel's thumbnail. The key includes
// rel + size + mtime so modified or moved files generate a new thumbnail.
// Sharded into subdirectories by the first 2 hex chars to avoid tens of thousands of files in one dir.
func thumbCacheRel(rel string, fi os.FileInfo) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d|%d", thumbCacheVer, rel, fi.Size(), fi.ModTime().UnixNano())))
	key := hex.EncodeToString(sum[:16])
	return thumbCacheDir + "/" + key[:2] + "/" + key + ".jpg"
}

// Media serves GET /media?path=... — streams the original file (full-res viewing / video download).
func (d *Dashboard) Media(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	if rel == "" {
		http.Error(w, "missing path", http.StatusBadRequest)
		return
	}
	fi, _, err := d.store.Stat(rel)
	if err != nil || fi.IsDir() {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}
	f, err := d.store.Open(rel)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
}

func isThumbnailable(mime string) bool {
	return strings.EqualFold(mime, "image/jpeg") || strings.EqualFold(mime, "image/png")
}

// isRecyclebinRel verifies that rel, after cleaning (matching storage.safeJoin),
// still has "recyclebin" as its top-level segment. Prevents bypasses like
// "recyclebin/../photos/202303/x.jpg": HasPrefix would pass, but filepath.Clean
// resolves it to "photos/..." — a live original file NOT in the recycle bin.
func isRecyclebinRel(rel string) bool {
	clean := filepath.Clean("/" + strings.ReplaceAll(rel, "\\", "/"))
	clean = strings.TrimPrefix(clean, "/")
	clean = filepath.ToSlash(clean)
	seg, _, _ := strings.Cut(clean, "/")
	return seg == "recyclebin"
}
