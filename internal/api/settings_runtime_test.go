package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/realmswitch"
	"wb2api/internal/sched"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
)

func TestSettingsRuntimeHotReloadAPI(t *testing.T) {
	dir := t.TempDir()
	st := settings.Open(dir)
	defs := settings.DefaultRuntimeConfig()
	defs.SchedTopK = 2
	defs.RedisInflight = 8
	defs.StickyEscapeTTFTMS = 12000
	defs.StickyEscapeErrorRate = 0.4
	st.SetRuntimeDefaults(defs)

	p := pool.New([]*accounts.Record{
		{UID: "wb-1", Realm: realm.Intl, AccessToken: "tok", Enabled: true},
		{UID: "m-1", Realm: realm.Mistral, AccessToken: "tok", Enabled: true},
	})
	p.SetTopK(defs.SchedTopK)
	p.SetInflightResolver(func(rec *accounts.Record) int {
		return st.EffectiveAccountInflight(rec, st.RuntimeConfig().GlobalInflight())
	})
	fb := sched.NewStats(time.Duration(defs.StickyEscapeTTFTMS)*time.Millisecond, defs.StickyEscapeErrorRate)

	sAPI := &Settings{
		Store:           st,
		Pool:            p,
		Realm:           realmswitch.Open(dir, realm.Intl),
		Sched:           fb,
		HasRedis:        true,
		DefaultInflight: defs.GlobalInflight(),
	}
	mux := http.NewServeMux()
	sAPI.Register(mux, func(h http.Handler) http.Handler { return h })

	// Initial GET exposes runtime, runtime_defaults, redis_connected.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v2/settings", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v2/settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	var snap struct {
		Runtime         settings.RuntimeConfig `json:"runtime"`
		RuntimeDefaults settings.RuntimeConfig `json:"runtime_defaults"`
		RedisConnected  bool                   `json:"redis_connected"`
		ChannelInflight struct {
			Effective map[string]int `json:"effective"`
		} `json:"channel_inflight"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode GET snapshot: %v", err)
	}
	if !snap.RedisConnected || snap.Runtime.SchedTopK != 2 || snap.RuntimeDefaults.RedisInflight != 8 {
		t.Fatalf("unexpected initial runtime snapshot: %+v", snap)
	}
	if snap.ChannelInflight.Effective["intl"] != 8 || snap.ChannelInflight.Effective["mistral"] != 100 {
		t.Fatalf("unexpected initial effective inflight: %+v", snap.ChannelInflight.Effective)
	}

	// PATCH runtime knobs -> pool TopK, pool account inflight, and sched.Stats thresholds update immediately.
	patchBody := `{"runtime":{"sched_top_k":5,"sticky_escape_ttft_ms":7000,"sticky_escape_error_rate":0.2,"redis_inflight":0,"per_account_inflight":16}}`
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/api/v2/settings", bytes.NewBufferString(patchBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/v2/settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	if p.TopK() != 5 {
		t.Fatalf("Pool.TopK() = %d, want 5", p.TopK())
	}
	if ttft, errRate := fb.EscapeThresholds(); ttft != 7*time.Second || errRate != 0.2 {
		t.Fatalf("sched.Stats thresholds = (%v, %v), want (7s, 0.2)", ttft, errRate)
	}
	if got := p.Get("wb-1").MaxInflight(); got != 16 {
		t.Fatalf("wb-1 MaxInflight = %d, want 16", got)
	}
	if got := p.Get("m-1").MaxInflight(); got != 100 {
		t.Fatalf("m-1 MaxInflight = %d, want 100 (Mistral built-in default)", got)
	}

	// Clearing overrides via null restores startup defaults live.
	clearBody := `{"runtime":{"sched_top_k":null,"sticky_escape_ttft_ms":null,"sticky_escape_error_rate":null,"redis_inflight":null,"per_account_inflight":null}}`
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/api/v2/settings", bytes.NewBufferString(clearBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH clear status=%d body=%s", rec.Code, rec.Body.String())
	}
	if p.TopK() != 2 {
		t.Fatalf("Pool.TopK() after reset = %d, want 2", p.TopK())
	}
	if ttft, errRate := fb.EscapeThresholds(); ttft != 12*time.Second || errRate != 0.4 {
		t.Fatalf("sched.Stats thresholds after reset = (%v, %v), want (12s, 0.4)", ttft, errRate)
	}
	if got := p.Get("wb-1").MaxInflight(); got != 8 {
		t.Fatalf("wb-1 MaxInflight after reset = %d, want 8", got)
	}
}

func TestUpdatesZeroDowntimeRestartEndpoint(t *testing.T) {
	calls := 0
	u := &Updates{
		OnRestart: func() error {
			calls++
			if calls > 1 {
				return ErrRestartBusy
			}
			return nil
		},
	}
	mux := http.NewServeMux()
	u.Register(mux, func(h http.Handler) http.Handler { return h })

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v2/updates/restart", nil))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("first restart status = %d, want 202 (%s)", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v2/updates/restart", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate restart status = %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
}
