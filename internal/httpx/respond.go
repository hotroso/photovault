package httpx

import (
	"encoding/json"
	"log/slog"
	"net/http"
)

// JSON encodes v as JSON with the given HTTP status code.
func JSON(w http.ResponseWriter, logger *slog.Logger, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		logger.Error("failed to encode JSON response", "err", err)
	}
}

// OCSMeta is the standard "meta" envelope in Nextcloud OCS responses.
type OCSMeta struct {
	Status     string `json:"status"`
	StatusCode int    `json:"statuscode"`
	Message    string `json:"message"`
}

// OCSResponse wraps data in the { "ocs": { "meta": ..., "data": ... } } shape
// expected by Nextcloud clients calling /ocs/... endpoints.
type OCSResponse struct {
	OCS ocsBody `json:"ocs"`
}

type ocsBody struct {
	Meta OCSMeta `json:"meta"`
	Data any     `json:"data"`
}

// OCS writes a successful OCS JSON response (status "ok", statuscode 200) wrapping data.
func OCS(w http.ResponseWriter, logger *slog.Logger, data any) {
	JSON(w, logger, http.StatusOK, OCSResponse{
		OCS: ocsBody{
			Meta: OCSMeta{Status: "ok", StatusCode: 200, Message: "OK"},
			Data: data,
		},
	})
}
