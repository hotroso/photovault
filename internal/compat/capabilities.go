package compat

import (
	"log/slog"
	"net/http"
	"syscall"

	"github.com/hotroso/photovault/internal/config"
	"github.com/hotroso/photovault/internal/httpx"
)

// Capabilities handles GET /ocs/v1.php|v2.php/cloud/capabilities.
//
// Clients query this endpoint to discover supported features. At minimum,
// `core` (webdav-root) and `files` (bigfilechunking for chunked upload v2)
// must be advertised.
func Capabilities(cfg *config.Config, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data := map[string]any{
			"version": map[string]any{
				"major":           28,
				"minor":           0,
				"micro":           0,
				"string":          cfg.NCVersionString,
				"edition":         "",
				"extendedSupport": false,
			},
			"capabilities": map[string]any{
				"core": map[string]any{
					"pollinterval": 60,
					"webdav-root":  "remote.php/webdav",
				},
				"files": map[string]any{
					"bigfilechunking": true,
					"chunked_upload": map[string]any{
						// 100 MiB per chunk; clients split larger files automatically.
						"max_size":           104857600,
						"max_parallel_count": 5,
					},
				},
				"dav": map[string]any{
					"chunking": "1.0",
				},
			},
		}
		httpx.OCS(w, logger, data)
	}
}

// userPayload is the OCS payload returned by /cloud/user.
type userPayload struct {
	ID           string `json:"id"`
	DisplayName  string `json:"display-name"`
	DisplayName2 string `json:"displayname"`
	Enabled      bool   `json:"enabled"`
}

// userDetail is the OCS payload returned by /cloud/users/{id} for client
// account screens (display name and disk quota).
type userDetail struct {
	ID          string    `json:"id"`
	Enabled     bool      `json:"enabled"`
	DisplayName string    `json:"displayname"`
	Email       string    `json:"email"`
	Quota       userQuota `json:"quota"`
	Groups      []string  `json:"groups"`
	Language    string    `json:"language"`
	Locale      string    `json:"locale"`
	Backend     string    `json:"backend"`
}

type userQuota struct {
	Free     int64   `json:"free"`
	Used     int64   `json:"used"`
	Total    int64   `json:"total"`
	Relative float64 `json:"relative"`
	Quota    int64   `json:"quota"` // -3 = unlimited (Nextcloud convention)
}

// UserDetail handles GET /ocs/v1.php|v2.php/cloud/users/{userid}. Disk quota
// metrics are read from the filesystem hosting APP_DATA_DIR.
func UserDetail(cfg *config.Config, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("userid") != cfg.User {
			http.NotFound(w, r)
			return
		}
		q := userQuota{Quota: -3}
		var st syscall.Statfs_t
		if err := syscall.Statfs(cfg.DataDir, &st); err == nil {
			q.Total = int64(st.Blocks) * st.Bsize
			q.Free = int64(st.Bavail) * st.Bsize
			q.Used = q.Total - q.Free
			if q.Total > 0 {
				q.Relative = float64(q.Used) * 100 / float64(q.Total)
			}
		}
		httpx.OCS(w, logger, userDetail{
			ID:          cfg.User,
			Enabled:     true,
			DisplayName: cfg.DisplayName,
			Quota:       q,
			Groups:      []string{},
			Language:    "en",
			Locale:      "en_US",
			Backend:     "Database",
		})
	}
}

// User handles GET /ocs/v1.php|v2.php/cloud/user — queried by clients to
// resolve the username used in WebDAV URLs (/remote.php/dav/files/<user>/...).
func User(cfg *config.Config, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		httpx.OCS(w, logger, userPayload{
			ID:           cfg.User,
			DisplayName:  cfg.DisplayName,
			DisplayName2: cfg.DisplayName,
			Enabled:      true,
		})
	}
}
