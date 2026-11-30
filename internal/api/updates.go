package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"wb2api/internal/updates"
)

// Updates serves update status, manual check, and verified zero-downtime apply.
type Updates struct{ Checker *updates.Checker }

func (u *Updates) get(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, u.Checker.Status())
}

func (u *Updates) check(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, u.Checker.Check(r.Context(), true))
}

func (u *Updates) apply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Version string `json:"version"`
		Force   bool   `json:"force"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
	}
	st, err := u.Checker.StartApply(r.Context(), body.Version, body.Force)
	if err != nil {
		switch {
		case errors.Is(err, updates.ErrApplyInProgress):
			writeErr(w, http.StatusConflict, err.Error())
		case errors.Is(err, updates.ErrAlreadyUpToDate),
			errors.Is(err, updates.ErrInvalidVersion),
			errors.Is(err, updates.ErrUnsupportedTarget),
			errors.Is(err, updates.ErrSelfUpdateDisabled):
			writeErr(w, http.StatusBadRequest, err.Error())
		default:
			writeErr(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusAccepted, st)
}

// Register mounts the routes; wrap is the panel authentication.
func (u *Updates) Register(mux *http.ServeMux, wrap func(http.Handler) http.Handler) {
	if u.Checker == nil {
		return
	}
	h := func(f http.HandlerFunc) http.Handler { return wrap(f) }
	mux.Handle("GET /api/v2/updates", h(u.get))
	mux.Handle("POST /api/v2/updates/check", h(u.check))
	mux.Handle("POST /api/v2/updates/apply", h(u.apply))
}
