package dashboard

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/hotroso/photovault/internal/store"
)

// Thumbnail generation:
//   - Images: vipsthumbnail (libvips) when available. For JPEG it decodes at a
//     reduced resolution (shrink-on-load), which is much faster and uses far less
//     RAM than decoding the full image in Go; it also auto-rotates via EXIF and
//     supports HEIC. Falls back to Go's decoder when vips is unavailable.
//   - Videos: ffmpeg extracts a single frame as a poster image.
//
// Output is written directly to the .thumbs/ cache (temp file then rename), so
// interactive requests and the background warmer share the same cache.

const (
	thumbTimeout     = 60 * time.Second  // interactive request: abort if too slow
	warmItemTimeout  = 120 * time.Second // background warmer: per-file timeout
	warmRescanPeriod = 2 * time.Minute   // rescan interval to pick up newly uploaded photos
	warmPageSize     = 500
)

var errNoThumbnailer = errors.New("no thumbnail tool available for this format")

// thumbTools holds external binaries discovered at startup (empty = unavailable).
type thumbTools struct {
	vips   string
	ffmpeg string
	nice   string
}

func detectThumbTools() thumbTools {
	look := func(name string) string {
		p, err := exec.LookPath(name)
		if err != nil {
			return ""
		}
		return p
	}
	return thumbTools{vips: look("vipsthumbnail"), ffmpeg: look("ffmpeg"), nice: look("nice")}
}

// canThumb reports whether a thumbnail can be generated for this MIME type.
func (d *Dashboard) canThumb(mime string) bool {
	m := strings.ToLower(mime)
	switch {
	case m == "image/jpeg" || m == "image/png":
		return true // Go decoder is always available
	case m == "image/heic" || m == "image/heif" || m == "image/webp":
		return d.tools.vips != ""
	case strings.HasPrefix(m, "video/"):
		return d.tools.ffmpeg != ""
	}
	return false
}

// mimeByExt guesses a MIME type from the file extension (matches contentTypeByExt in webdav).
func mimeByExt(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".heic", ".heif":
		return "image/heic"
	case ".webp":
		return "image/webp"
	case ".mov":
		return "video/quicktime"
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".3gp":
		return "video/3gpp"
	default:
		return "application/octet-stream"
	}
}

// ensureThumb generates a thumbnail for rel into the cache (if missing) and saves
// display dimensions to the DB when unknown. background=true runs external tools
// with nice 19 to yield CPU to uploads and active viewers.
func (d *Dashboard) ensureThumb(ctx context.Context, rel, srcAbs, mime string, fi os.FileInfo, background bool) error {
	cacheRel := thumbCacheRel(rel, fi)
	cacheAbs := filepath.Join(d.store.Root(), filepath.FromSlash(cacheRel))
	if st, err := os.Stat(cacheAbs); err == nil && st.Size() > 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(cacheAbs), 0o755); err != nil {
		return err
	}

	// Unique temp name: interactive requests and background warmer may process the same file simultaneously.
	var rb [6]byte
	_, _ = rand.Read(rb[:])
	tmpAbs := strings.TrimSuffix(cacheAbs, ".jpg") + "." + hex.EncodeToString(rb[:]) + ".tmp.jpg"
	defer os.Remove(tmpAbs) // no-op if rename succeeded

	err := d.generate(ctx, rel, srcAbs, mime, tmpAbs, background)
	if err == nil {
		err = validJPEG(tmpAbs)
	}
	if err != nil {
		// Mark as "unthumbnailable" so the background warmer won't retry forever —
		// unless the error was merely cancellation (user scrolled past, server shutdown).
		if ctx.Err() == nil && !errors.Is(err, errThumbTooLarge) {
			_ = d.pg.SetDimensionsIfUnknown(context.Background(), rel, -1, -1)
		}
		return err
	}

	w, h, err := jpegSize(tmpAbs)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpAbs, cacheAbs); err != nil {
		return err
	}
	if err := d.pg.SetDimensionsIfUnknown(ctx, rel, w, h); err != nil {
		d.logger.Warn("failed to save dimensions from thumbnail", "rel", rel, "err", err)
	}
	return nil
}

// generate writes a JPEG thumbnail of srcAbs to dstAbs using the appropriate tool.
func (d *Dashboard) generate(ctx context.Context, rel, srcAbs, mime, dstAbs string, background bool) error {
	m := strings.ToLower(mime)
	switch {
	case strings.HasPrefix(m, "video/"):
		if d.tools.ffmpeg == "" {
			return errNoThumbnailer
		}
		return d.videoPoster(ctx, srcAbs, dstAbs, background)

	case strings.HasPrefix(m, "image/") && d.tools.vips != "" && !strings.ContainsAny(srcAbs, "[]"):
		// vips interprets "[...]" in filenames as options → fall back to Go for names with brackets.
		size := fmt.Sprintf("%dx%d>", thumbMaxWidth, thumbHeight) // ">" = shrink only
		return d.run(ctx, background, d.tools.vips, srcAbs, "-s", size, "-o", dstAbs+"[Q=80,strip]")

	case isThumbnailable(m):
		data, err := d.renderThumb(rel)
		if err != nil {
			return err
		}
		return os.WriteFile(dstAbs, data, 0o644)
	}
	return errNoThumbnailer
}

// videoPoster extracts a frame at the 1-second mark (skipping initial black frames);
// for videos shorter than 1 second, falls back to the first frame. ffmpeg auto-rotates
// according to iPhone metadata.
func (d *Dashboard) videoPoster(ctx context.Context, srcAbs, dstAbs string, background bool) error {
	scale := fmt.Sprintf("scale=w=%d:h=%d:force_original_aspect_ratio=decrease", thumbMaxWidth, thumbHeight)
	var lastErr error
	for _, seek := range []string{"1", "0"} {
		err := d.run(ctx, background, d.tools.ffmpeg,
			"-nostdin", "-v", "error", "-ss", seek, "-i", srcAbs,
			"-frames:v", "1", "-vf", scale, "-q:v", "4", "-y", dstAbs)
		if err == nil {
			if st, serr := os.Stat(dstAbs); serr == nil && st.Size() > 0 {
				return nil
			}
			err = errors.New("ffmpeg produced no frame")
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		lastErr = err
	}
	return lastErr
}

// run executes an external binary, cancellable via ctx. background → nice 19.
func (d *Dashboard) run(ctx context.Context, background bool, bin string, args ...string) error {
	if background && d.tools.nice != "" {
		args = append([]string{"-n", "19", bin}, args...)
		bin = d.tools.nice
	}
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return fmt.Errorf("%s: %w (%s)", filepath.Base(bin), err, msg)
	}
	return nil
}

func validJPEG(path string) error {
	_, _, err := jpegSize(path)
	return err
}

func jpegSize(path string) (int, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid thumbnail: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, errors.New("empty thumbnail")
	}
	return cfg.Width, cfg.Height, nil
}

// ---- Background thumbnail warmer ----

// StartWarmer runs in the background: pre-generates thumbnails for all photos/videos
// that don't have one yet, newest first, then rescans periodically to catch new uploads.
// This ensures opening the dashboard mostly hits cache. Runs sequentially one file at
// a time with nice 19, pausing whenever an interactive viewer needs a thumbnail.
func (d *Dashboard) StartWarmer(ctx context.Context) {
	go func() {
		for {
			start := time.Now()
			if n := d.warmPass(ctx); n > 0 {
				d.logger.Info("pre-generated thumbnails", "files", n, "duration", time.Since(start).Round(time.Second).String())
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(warmRescanPeriod):
			}
		}
	}()
}

func (d *Dashboard) warmPass(ctx context.Context) int {
	made := 0
	var after *store.PageCursor
	for {
		photos, err := d.pg.ListPage(ctx, after, nil, nil, warmPageSize)
		if err != nil {
			if ctx.Err() == nil {
				d.logger.Warn("thumbnail warmer: query failed", "err", err)
			}
			return made
		}
		if len(photos) == 0 {
			return made
		}
		for _, p := range photos {
			if ctx.Err() != nil {
				return made
			}
			if p.Width < 0 || !d.canThumb(p.MIME) {
				continue // already known to fail / unsupported format
			}
			fi, abs, err := d.store.Stat(p.RelPath)
			if err != nil || fi.IsDir() {
				continue
			}
			if d.hasThumb(p.RelPath, fi) {
				continue
			}
			d.waitInteractiveIdle(ctx)
			ictx, cancel := context.WithTimeout(ctx, warmItemTimeout)
			err = d.ensureThumb(ictx, p.RelPath, abs, p.MIME, fi, true)
			cancel()
			if err == nil {
				made++
			} else if ctx.Err() == nil {
				d.logger.Debug("thumbnail warmer: skipped file", "rel", p.RelPath, "err", err)
			}
		}
		last := photos[len(photos)-1]
		after = &store.PageCursor{TakenAt: last.TakenAt, ID: last.ID}
	}
}

func (d *Dashboard) hasThumb(rel string, fi os.FileInfo) bool {
	st, err := os.Stat(filepath.Join(d.store.Root(), filepath.FromSlash(thumbCacheRel(rel, fi))))
	return err == nil && st.Size() > 0
}

// waitInteractiveIdle waits while interactive /thumb requests are running so the
// background warmer does not compete for CPU/disk with what the user is viewing.
func (d *Dashboard) waitInteractiveIdle(ctx context.Context) {
	for len(d.thumbSem) > 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
}
