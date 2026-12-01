package openai

import (
	"context"
	"testing"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/sched"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
)

type stubSharedLimiter struct{}

func (stubSharedLimiter) Acquire(context.Context, string, int, string) (func(), bool, error) {
	return func() {}, true, nil
}

func TestHandlerRuntimeHotReloadAndRedisToggle(t *testing.T) {
	st := settings.Open(t.TempDir())
	defs := settings.DefaultRuntimeConfig()
	defs.SchedTopK = 1
	defs.RedisInflight = 8
	defs.RedisWaitMS = 1000
	st.SetRuntimeDefaults(defs)

	p := pool.New([]*accounts.Record{
		{UID: "wb-1", Realm: realm.Intl, AccessToken: "tok", Enabled: true},
	})
	p.SetTopK(defs.SchedTopK)
	p.SetInflightResolver(func(rec *accounts.Record) int {
		return st.EffectiveAccountInflight(rec, st.RuntimeConfig().GlobalInflight())
	})
	fb := sched.NewStats(15*time.Second, 0.5)
	lim := stubSharedLimiter{}

	h := &Handler{
		Pool:                   p,
		Settings:               st,
		Sched:                  fb,
		MaxAttempts:            defs.MaxAttempts,
		MaxBody:                int64(defs.MaxBodyMB) << 20,
		AccountInflight:        defs.GlobalInflight(),
		AccountWait:            time.Duration(defs.RedisWaitMS) * time.Millisecond,
		SharedLimitFailOpen:    defs.SharedLimitFailOpen,
		DownstreamWriteTimeout: time.Duration(defs.DownstreamWriteMS) * time.Millisecond,
		FirstOutputTimeout:     time.Duration(defs.FirstOutputMS) * time.Millisecond,
		Limiter:                lim,
		SharedLimiter:          lim,
	}

	// Baseline checks.
	if h.activeLimiter() == nil {
		t.Fatalf("expected activeLimiter() to be enabled when startup redis_inflight=8")
	}
	if h.accountLimit(p.Get("wb-1")) != 8 {
		t.Fatalf("initial accountLimit = %d, want 8", h.accountLimit(p.Get("wb-1")))
	}

	// Mutate settings live: disable Redis limiter (redis_inflight=0) and change all tuning knobs.
	if _, err := st.SetRuntime(map[string]any{
		"sched_top_k":              7,
		"max_attempts":             3,
		"sticky_escape_ttft_ms":    6000,
		"sticky_escape_error_rate": 0.3,
		"per_account_inflight":     20,
		"redis_inflight":           0,
		"redis_wait_ms":            250,
		"shared_limit_fail_open":   true,
		"max_body_mb":              48,
		"first_output_ms":          3500,
		"downstream_write_ms":      -1,
	}); err != nil {
		t.Fatalf("SetRuntime failed: %v", err)
	}

	h.syncRuntime()

	if p.TopK() != 7 {
		t.Fatalf("Pool.TopK() after syncRuntime = %d, want 7", p.TopK())
	}
	if ttft, errRate := fb.EscapeThresholds(); ttft != 6*time.Second || errRate != 0.3 {
		t.Fatalf("sched.Stats thresholds = (%v, %v), want (6s, 0.3)", ttft, errRate)
	}
	if h.maxAttempts() != 3 {
		t.Fatalf("maxAttempts() = %d, want 3", h.maxAttempts())
	}
	if h.maxBody() != 48<<20 {
		t.Fatalf("maxBody() = %d, want %d", h.maxBody(), 48<<20)
	}
	if h.accountWait() != 250*time.Millisecond {
		t.Fatalf("accountWait() = %v, want 250ms", h.accountWait())
	}
	if !h.sharedLimitFailOpen() {
		t.Fatalf("sharedLimitFailOpen() = false, want true")
	}
	if h.firstOutputTimeout() != 3500*time.Millisecond {
		t.Fatalf("firstOutputTimeout() = %v, want 3500ms", h.firstOutputTimeout())
	}
	if h.downstreamWriteTimeout() >= 0 {
		t.Fatalf("downstreamWriteTimeout() = %v, want <0 (disabled)", h.downstreamWriteTimeout())
	}
	if h.activeLimiter() != nil {
		t.Fatalf("expected activeLimiter() == nil when runtime.redis_inflight=0")
	}
	if h.accountLimit(p.Get("wb-1")) != 20 {
		t.Fatalf("accountLimit after redis_inflight=0, per_account_inflight=20 = %d, want 20", h.accountLimit(p.Get("wb-1")))
	}

	// Re-enable Redis limiter live with redis_inflight=4 (even if startup Limiter was nil).
	h.Limiter = nil
	if _, err := st.SetRuntime(map[string]any{"redis_inflight": 4}); err != nil {
		t.Fatalf("SetRuntime re-enable redis failed: %v", err)
	}
	h.syncRuntime()
	if h.activeLimiter() == nil {
		t.Fatalf("expected activeLimiter() to reactivate via SharedLimiter when redis_inflight=4")
	}
	if h.accountLimit(p.Get("wb-1")) != 4 {
		t.Fatalf("accountLimit after redis_inflight=4 = %d, want 4", h.accountLimit(p.Get("wb-1")))
	}
}
