package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/logging"
)

// errorResponse is the one error shape of the API (errorResponseSchema in packages/shared).
type errorResponse struct {
	Code    apperr.Code `json:"code"`
	Message string      `json:"message"`
}

// respond writes v as JSON with status. It is encoded as JSON.stringify would: no escaping of
// <, > and &, and no trailing newline. Content-Length is set, so a HEAD request gets it too.
func respond(w http.ResponseWriter, status int, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	body := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	// A failed write is a client that went away; there is no one left to answer.
	_, _ = w.Write(body)
	return nil
}

// respondError answers err in the error shape, as the Node api's error handler does: a business
// error with its own status, a refused body as bad_request with Fastify's status, and anything
// else as a logged 500 that tells the client nothing more.
func respondError(w http.ResponseWriter, r *http.Request, err error) {
	var appErr *apperr.Error
	var bodyErr *parseError
	switch {
	case errors.As(err, &appErr):
		writeErrorBody(w, appErr.Status(), appErr.Code, appErr.Message)
	case errors.As(err, &bodyErr):
		if bodyErr.close {
			w.Header().Set("Connection", "close")
		}
		writeErrorBody(w, bodyErr.status, apperr.BadRequest, apperr.New(apperr.BadRequest).Message)
	default:
		logging.FromContext(r.Context()).LogAttrs(r.Context(), slog.LevelError, "unhandled error",
			logging.Err(err))
		internal := apperr.New(apperr.InternalError)
		writeErrorBody(w, internal.Status(), internal.Code, internal.Message)
	}
}

func writeErrorBody(w http.ResponseWriter, status int, code apperr.Code, message string) {
	// Encoding two strings cannot fail.
	_ = respond(w, status, errorResponse{Code: code, Message: message})
}
