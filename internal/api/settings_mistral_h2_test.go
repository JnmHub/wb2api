package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"wb2api/internal/pool"
	"wb2api/internal/realmswitch"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream"
)

func TestSettingsMistralH2DefaultAndLiveHotReload(t *testing.T) {
	t.Setenv("WB_MISTRAL_H2_CONNS", "")
	t.Setenv("WB_UPSTREAM_H2_CONNS", "")

	dir := t.TempDir()
	st := settings.Open(dir)
	p := pool.New(nil)
	up := upstream.NewManager(upstream.DefaultTimeouts())
	up.SetStandardH2Shards(st.UpstreamConfig().EffectiveMistralH2Shards())
	sw := realmswitch.Open(dir, "intl")

	mux := http.NewServeMux()
	(&Settings{Store: st, Pool: p, Up: up, Realm: sw}).Register(mux, func(h http.Handler) http.Handler { return h })

	// 1. Default GET returns mistral_h2_enabled=true and mistral_h2_conns=4.
	getSnapshot := func() map[string]any {
		rw := httptest.NewRecorder()
		mux.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, "/api/v2/settings", nil))
		if rw.Code != http.StatusOK {
			t.Fatalf("GET /api/v2/settings status=%d body=%s", rw.Code, rw.Body.String())
		}
		var doc map[string]any
		if err := json.Unmarshal(rw.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		return doc["upstream"].(map[string]any)
	}
	u := getSnapshot()
	if u["mistral_h2_enabled"] != true || u["mistral_h2_conns"] != float64(4) {
		t.Fatalf("unexpected defaults: enabled=%v conns=%v", u["mistral_h2_enabled"], u["mistral_h2_conns"])
	}

	// 2. PATCH switches H2 off (HTTP/1.1 mode) immediately without restart.
	patchUpstream := func(body string, wantCode int) map[string]any {
		req := httptest.NewRequest(http.MethodPatch, "/api/v2/settings", bytes.NewBufferString(body))
		rw := httptest.NewRecorder()
		mux.ServeHTTP(rw, req)
		if rw.Code != wantCode {
			t.Fatalf("PATCH %s status=%d want=%d body=%s", body, rw.Code, wantCode, rw.Body.String())
		}
		if wantCode != http.StatusOK {
			return nil
		}
		var doc map[string]any
		_ = json.Unmarshal(rw.Body.Bytes(), &doc)
		return doc["upstream"].(map[string]any)
	}

	u = patchUpstream(`{"upstream":{"mistral_h2_enabled":false}}`, http.StatusOK)
	if u["mistral_h2_enabled"] != false || u["mistral_h2_conns"] != float64(4) {
		t.Fatalf("after disable: enabled=%v conns=%v", u["mistral_h2_enabled"], u["mistral_h2_conns"])
	}
	if got := st.UpstreamConfig().EffectiveMistralH2Shards(); got != 0 {
		t.Fatalf("EffectiveMistralH2Shards when disabled = %d, want 0", got)
	}

	// 3. PATCH re-enables H2 with 8 shards and persists cleanly.
	u = patchUpstream(`{"upstream":{"mistral_h2_enabled":true,"mistral_h2_conns":8}}`, http.StatusOK)
	if u["mistral_h2_enabled"] != true || u["mistral_h2_conns"] != float64(8) {
		t.Fatalf("after enable(8): enabled=%v conns=%v", u["mistral_h2_enabled"], u["mistral_h2_conns"])
	}
	if persisted := settings.Open(dir).UpstreamConfig(); !persisted.MistralH2Enabled || persisted.MistralH2Conns != 8 || persisted.EffectiveMistralH2Shards() != 8 {
		t.Fatalf("persisted mismatch: %+v", persisted)
	}

	// 4. Invalid shard counts are rejected with 400.
	patchUpstream(`{"upstream":{"mistral_h2_conns":0}}`, http.StatusBadRequest)
	patchUpstream(`{"upstream":{"mistral_h2_conns":65}}`, http.StatusBadRequest)
}
