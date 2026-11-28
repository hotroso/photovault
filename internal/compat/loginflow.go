package compat

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/hotroso/photovault/internal/auth"
	"github.com/hotroso/photovault/internal/config"
	"github.com/hotroso/photovault/internal/httpx"
	"github.com/hotroso/photovault/internal/store"
)

// pollTTL matches the Nextcloud Login Flow v2 token lifetime (20 minutes).
const pollTTL = 20 * time.Minute

// LoginFlow groups HTTP handlers for Nextcloud Login Flow v2.
type LoginFlow struct {
	cfg    *config.Config
	redis  *store.Redis
	logger *slog.Logger
}

// NewLoginFlow creates a new LoginFlow handler set.
func NewLoginFlow(cfg *config.Config, redis *store.Redis, logger *slog.Logger) *LoginFlow {
	return &LoginFlow{cfg: cfg, redis: redis, logger: logger}
}

// initResp matches Nextcloud's Login Flow v2 init response structure:
// { "poll": { "token", "endpoint" }, "login" }.
type initResp struct {
	Poll  pollObj `json:"poll"`
	Login string  `json:"login"`
}

type pollObj struct {
	Token    string `json:"token"`
	Endpoint string `json:"endpoint"`
}

// Init handles POST /index.php/login/v2 (and /login/v2).
// It generates poll and login tokens, stores them in Redis, and returns absolute URLs.
func (lf *LoginFlow) Init(w http.ResponseWriter, r *http.Request) {
	pollToken := auth.NewToken(48)
	loginToken := auth.NewToken(48)

	st := store.PollState{LoginToken: loginToken, Granted: false}
	if err := lf.redis.SavePoll(r.Context(), pollToken, st, pollTTL); err != nil {
		lf.logger.Error("failed to save poll state", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	httpx.JSON(w, lf.logger, http.StatusOK, initResp{
		Poll: pollObj{
			Token:    pollToken,
			Endpoint: lf.cfg.PublicURL + "/login/v2/poll",
		},
		Login: lf.cfg.PublicURL + "/login/v2/flow/" + loginToken,
	})
}

// credsResp matches Nextcloud's LoginFlowV2Credentials::jsonSerialize() payload.
type credsResp struct {
	Server      string `json:"server"`
	LoginName   string `json:"loginName"`
	AppPassword string `json:"appPassword"`
}

// Poll handles POST /login/v2/poll with parameter "token":
//   - pending  -> HTTP 404 with empty JSON array [] (per Nextcloud spec)
//   - granted  -> HTTP 200 with { server, loginName, appPassword }, returned ONCE
func (lf *LoginFlow) Poll(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	// The Nextcloud iOS client sends the poll token via query string rather than
	// form body. r.Form combines both query and body parameters so either works.
	token := r.Form.Get("token")

	st, ok, err := lf.redis.GetPoll(r.Context(), token)
	if err != nil {
		lf.logger.Error("failed to read poll state", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !ok || !st.Granted {
		// Pending approval: return 404 with "[]" to match Nextcloud server behavior.
		httpx.JSON(w, lf.logger, http.StatusNotFound, []any{})
		return
	}

	// Granted: return credentials and consume the poll session (200 only once).
	resp := credsResp{
		Server:      lf.cfg.PublicURL,
		LoginName:   lf.cfg.User,
		AppPassword: st.AppPass,
	}
	if err := lf.redis.DeletePoll(r.Context(), token); err != nil {
		lf.logger.Warn("failed to delete poll state", "err", err)
	}
	httpx.JSON(w, lf.logger, http.StatusOK, resp)
}

// grantPage is a minimal one-click "Grant access" confirmation page for
// single-user LAN deployments.
var grantPage = `<!doctype html><html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Grant Access — PhotoVault</title>
<style>
 body{font-family:system-ui,sans-serif;margin:0;display:grid;place-items:center;min-height:100vh;background:#f6f7f9}
 .box{max-width:360px;padding:2rem;background:#fff;border-radius:16px;box-shadow:0 2px 16px rgba(0,0,0,.08);text-align:center}
 button{font-size:1rem;padding:.75rem 1.5rem;border:0;border-radius:10px;background:#0a7ea4;color:#fff;cursor:pointer}
 .done{color:#157f3b;font-weight:600}
</style></head><body><div class="box">
 <h2>PhotoVault Backup</h2>
 <p>A mobile app wants to connect and back up photos. Click below to grant access.</p>
 <form method="POST" action="/login/v2/grant">
   <input type="hidden" name="login_token" value="{{TOKEN}}">
   <button type="submit">Grant access</button>
 </form>
</div></body></html>`

var grantDonePage = `<!doctype html><html lang="en"><head><meta charset="utf-8">
<title>Access Granted — PhotoVault</title><style>body{font-family:system-ui,sans-serif;display:grid;place-items:center;min-height:100vh}</style></head>
<body><div><h2 style="color:#157f3b">✓ Access Granted</h2><p>You can now return to the app.</p></div></body></html>`

// Landing handles GET /login/v2/flow/{token} and renders the Grant Access page.
func (lf *LoginFlow) Landing(w http.ResponseWriter, r *http.Request) {
	loginToken := r.PathValue("token")
	if loginToken == "" {
		http.Error(w, "missing token", http.StatusBadRequest)
		return
	}
	// Verify loginToken maps to an active poll session.
	_, _, ok, err := lf.redis.FindPollByLoginToken(r.Context(), loginToken)
	if err != nil {
		lf.logger.Error("failed to find poll by login token", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !ok {
		http.Error(w, "invalid or expired token", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(replaceToken(grantPage, loginToken)))
}

// Grant handles POST /login/v2/grant, generates an app password, and marks the poll session granted.
func (lf *LoginFlow) Grant(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	loginToken := r.PostForm.Get("login_token")
	pollToken, st, ok, err := lf.redis.FindPollByLoginToken(r.Context(), loginToken)
	if err != nil {
		lf.logger.Error("failed to find poll by login token", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !ok {
		http.Error(w, "invalid or expired token", http.StatusForbidden)
		return
	}

	appPass := auth.NewToken(48)
	st.Granted = true
	st.AppPass = appPass
	if err := lf.redis.SavePoll(r.Context(), pollToken, st, pollTTL); err != nil {
		lf.logger.Error("failed to update poll state", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if err := lf.redis.SaveAppPassword(r.Context(), appPass, lf.cfg.User); err != nil {
		lf.logger.Error("failed to save app password", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(grantDonePage))
}

// GetAppPassword handles GET /ocs/v2.php/core/getapppassword (Basic Auth) for
// quick CLI/testing use. For single-user LAN mode, any Basic Auth matching the
// configured username is granted an app password in Nextcloud OCS XML format.
func (lf *LoginFlow) GetAppPassword(w http.ResponseWriter, r *http.Request) {
	user, _, ok := r.BasicAuth()
	if !ok || user != lf.cfg.User {
		w.Header().Set("WWW-Authenticate", `Basic realm="Nextcloud"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	appPass := auth.NewToken(48)
	if err := lf.redis.SaveAppPassword(r.Context(), appPass, lf.cfg.User); err != nil {
		lf.logger.Error("failed to save app password", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	_, _ = w.Write([]byte(`<?xml version="1.0"?>
<ocs><meta><status>ok</status><statuscode>200</statuscode><message>OK</message></meta>` +
		`<data><apppassword>` + appPass + `</apppassword></data></ocs>`))
}

// replaceToken substitutes {{TOKEN}} placeholders in the inline HTML template.
func replaceToken(tpl, token string) string {
	out := make([]byte, 0, len(tpl))
	needle := "{{TOKEN}}"
	for {
		i := indexOf(tpl, needle)
		if i < 0 {
			out = append(out, tpl...)
			break
		}
		out = append(out, tpl[:i]...)
		out = append(out, token...)
		tpl = tpl[i+len(needle):]
	}
	return string(out)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
