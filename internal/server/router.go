// Package server wires up the HTTP router and manages server lifecycle.
package server

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/hotroso/photovault/internal/auth"
	"github.com/hotroso/photovault/internal/compat"
	"github.com/hotroso/photovault/internal/config"
	"github.com/hotroso/photovault/internal/dashboard"
	"github.com/hotroso/photovault/internal/httpx"
	"github.com/hotroso/photovault/internal/storage"
	"github.com/hotroso/photovault/internal/store"
	"github.com/hotroso/photovault/internal/webdav"
)

// Deps bundles runtime dependencies for the HTTP router.
type Deps struct {
	Cfg     *config.Config
	Logger  *slog.Logger
	Storage *storage.Storage
	PG      *store.Postgres
	Redis   *store.Redis
}

// NewRouter builds all HTTP routes and returns a handler wrapped with request logging.
func NewRouter(d Deps) http.Handler {
	cfg, logger := d.Cfg, d.Logger
	mux := http.NewServeMux()

	// ---- Server discovery ----
	mux.HandleFunc("GET /status.php", compat.Status(cfg, logger))

	// ---- OCS capabilities & user info (v1.php and v2.php) ----
	mux.HandleFunc("GET /ocs/v1.php/cloud/capabilities", compat.Capabilities(cfg, logger))
	mux.HandleFunc("GET /ocs/v2.php/cloud/capabilities", compat.Capabilities(cfg, logger))
	mux.HandleFunc("GET /ocs/v1.php/cloud/user", compat.User(cfg, logger))
	mux.HandleFunc("GET /ocs/v2.php/cloud/user", compat.User(cfg, logger))
	mux.HandleFunc("GET /ocs/v1.php/cloud/users/{userid}", compat.UserDetail(cfg, logger))
	mux.HandleFunc("GET /ocs/v2.php/cloud/users/{userid}", compat.UserDetail(cfg, logger))

	// ---- Login Flow v2 ----
	lf := compat.NewLoginFlow(cfg, d.Redis, logger)
	mux.HandleFunc("POST /index.php/login/v2", lf.Init)
	mux.HandleFunc("POST /login/v2", lf.Init)
	mux.HandleFunc("POST /login/v2/poll", lf.Poll)
	mux.HandleFunc("GET /login/v2/flow/{token}", lf.Landing)
	mux.HandleFunc("POST /login/v2/grant", lf.Grant)
	mux.HandleFunc("GET /ocs/v2.php/core/getapppassword", lf.GetAppPassword)

	// ---- WebDAV & Chunked Upload v2 (protected by app-password Basic Auth) ----
	dav := webdav.NewHandler(cfg, d.Storage, d.PG, logger)
	verifier := auth.NewVerifier(d.Redis, cfg.User)

	davFiles := http.HandlerFunc(dav.ServeFiles)
	davUploads := http.HandlerFunc(dav.ServeUploads)
	// WebDAV uses custom methods (PROPFIND/MKCOL/MOVE), so register prefix
	// patterns without method qualifiers and dispatch inside the handlers.
	mux.Handle("/remote.php/dav/files/", verifier.RequireBasicAuth(logger, davFiles))
	mux.Handle("/remote.php/dav/uploads/", verifier.RequireBasicAuth(logger, davUploads))
	// Some clients use the legacy /remote.php/webdav root; map it to files/.
	mux.Handle("/remote.php/webdav/", verifier.RequireBasicAuth(logger, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = "/remote.php/dav/files/" + cfg.User + strings.TrimPrefix(r.URL.Path, "/remote.php/webdav")
		dav.ServeFiles(w, r)
	})))

	// ---- Web gallery dashboard ----
	dash := dashboard.New(cfg, d.Storage, d.PG, logger)
	// Pre-warm thumbnails in the background (nice 19) so gallery loads hit cache.
	dash.StartWarmer(context.Background())

	// ---- In-app Media tab (RFC 5323 SEARCH) & preview thumbnails ----
	// Both share the dashboard thumbnail cache and require app-password auth.
	dav.SetPreviewSupport(dash.CanThumb)
	search := verifier.RequireBasicAuth(logger, http.HandlerFunc(dav.ServeSearch))
	mux.Handle("/remote.php/dav", search)
	mux.Handle("/remote.php/dav/{$}", search)
	preview := verifier.RequireBasicAuth(logger, http.HandlerFunc(dash.Preview))
	mux.Handle("GET /index.php/core/preview", preview)
	mux.Handle("GET /core/preview", preview)
	mux.HandleFunc("GET /dashboard", dash.Index)
	mux.HandleFunc("GET /api/photos", dash.APIPhotos)
	mux.Handle("GET /static/", dashboard.StaticHandler())
	mux.HandleFunc("GET /thumb", dash.Thumb)
	mux.HandleFunc("GET /media", dash.Media)
	mux.HandleFunc("POST /trash/delete", dash.TrashDelete)
	mux.HandleFunc("POST /trash/restore", dash.TrashRestore)

	mux.HandleFunc("/", rootHandler(logger))

	return httpx.LogRequests(logger, mux)
}

// rootHandler responds with a simple health message at "/" and 404 elsewhere.
func rootHandler(logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("photovault: OK. See /dashboard\n"))
			return
		}
		http.NotFound(w, r)
	}
}
