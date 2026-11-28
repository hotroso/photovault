package webdav

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// WebDAV SEARCH (RFC 5323 basicsearch) — sent by the Nextcloud iOS app's Media tab:
//
//	SEARCH /remote.php/dav
//	  scope:  /files/<user>/<media folder>, depth infinity
//	  where:  getcontenttype LIKE image/% OR video/%
//	          AND getlastmodified <= <lessDate> AND >= <greaterDate>  (RFC 3339)
//	  limit:  nresults
//	  header: X-NC-Paginate / -Offset / -Count when paginating
//
// Only this media query pattern is supported; other queries (e.g., search by name)
// return an empty multistatus instead of an error.

const (
	searchMaxResults   = 50000 // maximum results per query
	searchDefaultCount = 200   // default page size when paginating without Count
)

type searchQuery struct {
	scope string     // "/files/me/Photos"
	from  *time.Time // gte/gt
	to    *time.Time // lte/lt
	limit int
	media bool // whether query filters getcontenttype image/% or video/%
}

// ServeSearch handles SEARCH /remote.php/dav.
func (h *Handler) ServeSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != "SEARCH" {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	q, err := parseSearch(body)
	if err != nil {
		http.Error(w, "invalid SEARCH query", http.StatusBadRequest)
		return
	}

	ms := newMultistatus()
	user := h.cfg.User
	scope := strings.Trim(strings.TrimPrefix(strings.Trim(q.scope, "/"), "files/"), "/")
	if scope == "" {
		scope = user
	}
	if !q.media || (scope != user && !strings.HasPrefix(scope, user+"/")) {
		writeMultistatus(w, h.logger, ms)
		return
	}

	limit := q.limit
	if limit <= 0 || limit > searchMaxResults {
		limit = searchMaxResults
	}
	photos, err := h.pg.SearchMedia(r.Context(), scope+"/", q.from, q.to, limit)
	if err != nil {
		h.logger.Error("SEARCH query failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// Nextcloud-style pagination: client sends offset/count, server signals more pages
	// by responding with X-NC-Paginate: true.
	page := photos
	if strings.EqualFold(r.Header.Get("X-NC-Paginate"), "true") {
		offset, _ := strconv.Atoi(r.Header.Get("X-NC-Paginate-Offset"))
		count, err := strconv.Atoi(r.Header.Get("X-NC-Paginate-Count"))
		if err != nil || count <= 0 {
			count = searchDefaultCount
		}
		offset = min(max(offset, 0), len(photos))
		end := min(offset+count, len(photos))
		page = photos[offset:end]
		if end < len(photos) {
			w.Header().Set("X-NC-Paginate", "true")
			w.Header().Set("X-NC-Paginate-Token", "photovault")
			w.Header().Set("X-NC-Paginate-Total", strconv.Itoa(len(photos)))
		}
	}

	for i := range page {
		p := &page[i]
		if p.LogicalPath == "" {
			continue
		}
		ms.Responses = append(ms.Responses, h.responseForPhoto(davHref(p.LogicalPath, false), p))
	}
	writeMultistatus(w, h.logger, ms)
}

// parseSearch extracts scope, date range, limit, and media filter from a basicsearch XML body.
// Matching on local element names (ignoring namespaces) tolerates minor variations across app
// versions (e.g. lt/lte, gt/gte).
func parseSearch(body []byte) (searchQuery, error) {
	var q searchQuery
	dec := xml.NewDecoder(bytes.NewReader(body))
	var stack []string
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return q, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			stack = append(stack, strings.ToLower(t.Name.Local))
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			text := strings.TrimSpace(string(t))
			if text == "" || len(stack) == 0 {
				continue
			}
			switch stack[len(stack)-1] {
			case "href":
				if contains(stack, "scope") {
					q.scope = text
				}
			case "nresults":
				q.limit, _ = strconv.Atoi(text)
			case "literal":
				lower := strings.ToLower(text)
				if strings.HasPrefix(lower, "image/") || strings.HasPrefix(lower, "video/") {
					q.media = true
					continue
				}
				if len(stack) < 2 {
					continue
				}
				ts, ok := parseSearchTime(text)
				if !ok {
					continue
				}
				switch stack[len(stack)-2] {
				case "lt", "lte":
					q.to = &ts
				case "gt", "gte":
					q.from = &ts
				}
			}
		}
	}
	return q, nil
}

func contains(stack []string, name string) bool {
	for _, s := range stack {
		if s == name {
			return true
		}
	}
	return false
}

// parseSearchTime accepts RFC 3339 (current app), HTTP date formats, or Unix seconds.
func parseSearchTime(s string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05Z0700", http.TimeFormat, time.RFC1123Z} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Unix(n, 0), true
	}
	return time.Time{}, false
}
