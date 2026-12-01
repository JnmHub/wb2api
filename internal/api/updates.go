package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"wb2api/internal/updates"
)

// ErrRestartBusy is returned when a zero-downtime restart or upgrade is already
// in progress.
var ErrRestartBusy = errors.New("restart or upgrade already scheduled")

// Updates serves update status, manual check, verified zero-downtime apply,
// and in-place zero-downtime restart.
type Updates struct {
	Checker   *updates.Checker
	OnRestart func() error
}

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

func (u *Updates) restart(w http.ResponseWriter, r *http.Request) {
	if u.OnRestart == nil {
		writeErr(w, http.StatusNotImplemented, "zero-downtime restart is not available in this mode")
		return
	}
	if err := u.OnRestart(); err != nil {
		if errors.Is(err, ErrRestartBusy) {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":      true,
		"message": "已触发零停机重启（继承监听端口并排空在飞请求），服务将在数秒内完成切换。",
	})
}

// Register mounts the routes; wrap is the panel authentication.
func (u *Updates) Register(mux *http.ServeMux, wrap func(http.Handler) http.Handler) {
	if u.Checker == nil && u.OnRestart == nil {
		return
	}
	h := func(f http.HandlerFunc) http.Handler { return wrap(f) }
	if u.Checker != nil {
		mux.Handle("GET /api/v2/updates", h(u.get))
		mux.Handle("POST /api/v2/updates/check", h(u.check))
		mux.Handle("POST /api/v2/updates/apply", h(u.apply))
	}
	mux.Handle("POST /api/v2/updates/restart", h(u.restart))
}
