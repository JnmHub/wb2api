package settings

import (
	"testing"
)

func TestRuntimeDefaultsOverridesAndReset(t *testing.T) {
	dir := t.TempDir()
	st := Open(dir)

	// Built-in defaults before SetRuntimeDefaults.
	got := st.RuntimeConfig()
	if got.SchedTopK != DefaultSchedTopK || got.MaxAttempts != DefaultMaxAttempts || got.MaxBodyMB != DefaultMaxBodyMB {
		t.Fatalf("unexpected built-in defaults: %+v", got)
	}
	if st.HasRuntimeDefaults() {
		t.Fatalf("expected HasRuntimeDefaults() == false before registration")
	}

	// Register startup CLI/env defaults.
	defs := DefaultRuntimeConfig()
	defs.SchedTopK = 4
	defs.RedisInflight = 8
	defs.RedisWaitMS = 2500
	defs.MaxBodyMB = 32
	st.SetRuntimeDefaults(defs)
	if !st.HasRuntimeDefaults() {
		t.Fatalf("expected HasRuntimeDefaults() == true after registration")
	}

	got = st.RuntimeConfig()
	if got.SchedTopK != 4 || got.RedisInflight != 8 || got.RedisWaitMS != 2500 || got.MaxBodyMB != 32 {
		t.Fatalf("expected startup defaults to apply, got %+v", got)
	}
	if got.GlobalInflight() != 8 {
		t.Fatalf("GlobalInflight() = %d, want 8", got.GlobalInflight())
	}

	// Persist panel overrides; setting redis_inflight=0 disables Redis inflight ceiling.
	updated, err := st.SetRuntime(map[string]any{
		"sched_top_k":              6,
		"max_attempts":             9,
		"sticky_escape_ttft_ms":    8000,
		"sticky_escape_error_rate": 0.25,
		"per_account_inflight":     12,
		"redis_inflight":           0,
		"redis_wait_ms":            500,
		"shared_limit_fail_open":   true,
		"max_body_mb":              64,
		"first_output_ms":          4500,
		"downstream_write_ms":      -1,
	})
	if err != nil {
		t.Fatalf("SetRuntime failed: %v", err)
	}
	if updated.SchedTopK != 6 || updated.MaxAttempts != 9 || updated.StickyEscapeTTFTMS != 8000 ||
		updated.StickyEscapeErrorRate != 0.25 || updated.PerAccountInflight != 12 || updated.RedisInflight != 0 ||
		updated.RedisWaitMS != 500 || !updated.SharedLimitFailOpen || updated.MaxBodyMB != 64 ||
		updated.FirstOutputMS != 4500 || updated.DownstreamWriteMS != -1 {
		t.Fatalf("unexpected updated runtime config: %+v", updated)
	}
	if updated.GlobalInflight() != 12 {
		t.Fatalf("GlobalInflight() after redis_inflight=0 = %d, want 12", updated.GlobalInflight())
	}

	// Re-open from disk with same startup defaults: persisted overrides must win.
	reopened := Open(dir)
	reopened.SetRuntimeDefaults(defs)
	persisted := reopened.RuntimeConfig()
	if persisted != updated {
		t.Fatalf("reopened runtime mismatch:\ngot:  %+v\nwant: %+v", persisted, updated)
	}

	// Clearing overrides via nil reverts to startup CLI/env defaults.
	reverted, err := reopened.SetRuntime(map[string]any{
		"sched_top_k":          nil,
		"redis_inflight":       nil,
		"per_account_inflight": nil,
	})
	if err != nil {
		t.Fatalf("clear overrides failed: %v", err)
	}
	if reverted.SchedTopK != 4 || reverted.RedisInflight != 8 || reverted.PerAccountInflight != 0 {
		t.Fatalf("expected cleared fields to revert to startup defaults, got %+v", reverted)
	}
	if reverted.MaxBodyMB != 64 {
		t.Fatalf("untouched override should remain 64, got %d", reverted.MaxBodyMB)
	}
}

func TestRuntimeValidationRejectsInvalidValues(t *testing.T) {
	st := Open(t.TempDir())
	cases := []map[string]any{
		{"sched_top_k": 0},
		{"sched_top_k": 65},
		{"max_attempts": 0},
		{"sticky_escape_ttft_ms": 500},
		{"sticky_escape_error_rate": 0.0},
		{"sticky_escape_error_rate": 1.5},
		{"per_account_inflight": -1},
		{"redis_inflight": -2},
		{"redis_wait_ms": -1},
		{"shared_limit_fail_open": "true"},
		{"max_body_mb": 0},
		{"max_body_mb": 2048},
		{"first_output_ms": -1},
		{"downstream_write_ms": -2},
		{"unknown_knob": 1},
	}
	for _, tc := range cases {
		if _, err := st.SetRuntime(tc); err == nil {
			t.Fatalf("expected validation error for %+v", tc)
		}
	}
}
