package api

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGzipJSONCompressesAPIv2JSONAndSkipsSSE(t *testing.T) {
	payload := `{"big":"` + strings.Repeat("hello-settings-", 200) + `"}`
	h := GzipJSON(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/events" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: ok\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(payload))
	}))

	// 1. /api/v2/settings with Accept-Encoding: gzip -> compressed!
	req := httptest.NewRequest(http.MethodGet, "/api/v2/settings", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected Content-Encoding: gzip, got %q", rec.Header().Get("Content-Encoding"))
	}
	if rec.Body.Len() >= len(payload)/4 {
		t.Fatalf("expected strong compression, raw=%d gz=%d", len(payload), rec.Body.Len())
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(zr)
	_ = zr.Close()
	if err != nil || string(got) != payload {
		t.Fatalf("decompressed mismatch: err=%v len=%d", err, len(got))
	}

	// 2. /api/v2/events (SSE) -> never compressed!
	sseReq := httptest.NewRequest(http.MethodGet, "/api/v2/events", nil)
	sseReq.Header.Set("Accept-Encoding", "gzip")
	sseRec := httptest.NewRecorder()
	h.ServeHTTP(sseRec, sseReq)
	if sseRec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("SSE must not be gzipped, got %q", sseRec.Header().Get("Content-Encoding"))
	}
	if sseRec.Body.String() != "data: ok\n\n" {
		t.Fatalf("SSE body = %q", sseRec.Body.String())
	}

	// 3. /v1/chat/completions -> untouched!
	gwReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	gwReq.Header.Set("Accept-Encoding", "gzip")
	gwRec := httptest.NewRecorder()
	h.ServeHTTP(gwRec, gwReq)
	if gwRec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("/v1/* must not be gzipped by API middleware")
	}
}
