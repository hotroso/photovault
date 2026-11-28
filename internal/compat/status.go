// Package compat implements the Nextcloud-compatible discovery, OCS, and
// Login Flow v2 handshake endpoints required by official Nextcloud mobile apps.
package compat

import (
	"log/slog"
	"net/http"

	"github.com/hotroso/photovault/internal/config"
	"github.com/hotroso/photovault/internal/httpx"
)

// statusPayload matches the 8 JSON fields returned by Nextcloud's status.php.
type statusPayload struct {
	Installed       bool   `json:"installed"`
	Maintenance     bool   `json:"maintenance"`
	NeedsDBUpgrade  bool   `json:"needsDbUpgrade"`
	Version         string `json:"version"`
	VersionString   string `json:"versionstring"`
	Edition         string `json:"edition"`
	ProductName     string `json:"productname"`
	ExtendedSupport bool   `json:"extendedSupport"`
}

// Status handles GET /status.php — the first discovery endpoint called by
// Nextcloud clients to verify server availability and version.
func Status(cfg *config.Config, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Nextcloud serves status.php with permissive CORS headers.
		w.Header().Set("Access-Control-Allow-Origin", "*")
		httpx.JSON(w, logger, http.StatusOK, statusPayload{
			Installed:       true,
			Maintenance:     false,
			NeedsDBUpgrade:  false,
			Version:         cfg.NCVersion,
			VersionString:   cfg.NCVersionString,
			Edition:         "",
			ProductName:     "Nextcloud",
			ExtendedSupport: false,
		})
	}
}
