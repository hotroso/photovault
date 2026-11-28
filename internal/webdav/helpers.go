package webdav

import (
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// parseOCMtime parses the X-OC-Mtime header (Unix timestamp in seconds) into a time.Time.
// Returns the zero time if empty or invalid.
func parseOCMtime(v string) time.Time {
	if v == "" {
		return time.Time{}
	}
	sec, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}

// originalDate determines a photo's original capture date for yyyymm bucketing and taken_at,
// in priority order:
//  1. X-OC-Mtime (if sent by the app and valid) — most accurate.
//  2. Date parsed from the Nextcloud iOS filename convention: "YY-MM-DD HH-MM-SS ...".
//     In practice the iOS app omits X-OC-Mtime, so the filename is the primary source.
//  3. Zero time (caller falls back to time.Now()).
func originalDate(ocMtime time.Time, name string) time.Time {
	if !ocMtime.IsZero() {
		return ocMtime
	}
	if t, ok := parseDateFromName(name); ok {
		return t
	}
	return time.Time{}
}

// parseDateFromName extracts a local timestamp from filenames formatted as "YY-MM-DD HH-MM-SS ...".
// Example: "24-06-06 12-11-19 1668.jpg" -> 2024-06-06 12:11:19 (local time).
// Years 00-69 map to 20xx and 70-99 to 19xx. Returns ok=false if unmatched or out of range.
func parseDateFromName(name string) (time.Time, bool) {
	// Only the 17-character prefix "YY-MM-DD HH-MM-SS" is required.
	const layout = "06-01-02 15-04-05"
	base := path.Base(name)
	if len(base) < len(layout) {
		return time.Time{}, false
	}
	prefix := base[:len(layout)]
	t, err := time.ParseInLocation(layout, prefix, time.Local)
	if err != nil {
		return time.Time{}, false
	}
	// Reject implausible years (e.g., far-future dates from arbitrary filenames).
	if t.Year() < 1990 || t.Year() > time.Now().Year()+1 {
		return time.Time{}, false
	}
	return t, true
}

// destRelFromHeader extracts the relative path (after /remote.php/dav/files/ or /uploads/)
// from a Destination header (full URL or path), preserving the "<user>/..." prefix.
func destRelFromHeader(dest string) string {
	if dest == "" {
		return ""
	}
	// Destination may be an absolute URL.
	if u, err := url.Parse(dest); err == nil && u.Path != "" {
		dest = u.Path
	}
	dest = strings.TrimPrefix(dest, "/remote.php/dav/files/")
	dest = strings.TrimPrefix(dest, "/remote.php/dav/uploads/")
	return strings.Trim(dest, "/")
}

// contentTypeByExt infers a MIME type from the filename extension, covering common iPhone media formats.
func contentTypeByExt(name string) string {
	ext := strings.ToLower(path.Ext(name))
	switch ext {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".heic", ".heif":
		return "image/heic"
	case ".webp":
		return "image/webp"
	case ".dng":
		return "image/x-adobe-dng"
	case ".mov":
		return "video/quicktime"
	case ".mp4", ".m4v":
		return "video/mp4"
	default:
		return "application/octet-stream"
	}
}
