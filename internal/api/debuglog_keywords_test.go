package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"wb2api/internal/debuglog"
	"wb2api/internal/store/settings"
)

func TestDebugCaptureKeywordsSaveReloadClear(t *testing.T) {
	dir := t.TempDir()
	d := DebugLogs{Store: debuglog.New(2), Settings: settings.Open(dir)}
	mux := http.NewServeMux()
	d.Register(mux, func(h http.Handler) http.Handler { return h })
	for _, tc := range []struct {
		body   string
		status int
		count  int
	}{{`{"keywords":"one\nTwo\nONE"}`, 200, 2}, {`{}`, 400, 2}, {`{"keywords":""}`, 200, 0}} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("PUT", "/api/v2/debug-logs/keywords", strings.NewReader(tc.body)))
		if w.Code != tc.status || len(keywords(settings.Open(dir))) != tc.count {
			t.Fatalf("save: %d %s", w.Code, w.Body.String())
		}
	}
}
