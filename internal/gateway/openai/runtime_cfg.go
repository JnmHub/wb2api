package openai

import (
	"time"
)

type escapeThresholdSetter interface {
	SetEscapeThresholds(ttftLimit time.Duration, errLimit float64)
}

// syncRuntime mirrors hot-reloaded settings from Settings into the Pool,
// Scheduler feedback, and Upstream manager whenever settings.json or
// PostgreSQL wb_settings advances its revision. Steady-state cost is a single
// atomic load.
func (h *Handler) syncRuntime() {
	if h.Settings == nil {
		return
	}
	rev := h.Settings.Rev()
	if rev == 0 || h.runtimeRev.Load() == rev {
		return
	}
	if h.runtimeRev.Swap(rev) == rev {
		return
	}
	ov := h.Settings.RuntimeOverrides()
	rc := h.Settings.RuntimeConfig()
	hasDefaults := h.Settings.HasRuntimeDefaults()
	if h.Pool != nil {
		if hasDefaults || ov.SchedTopK != nil {
			h.Pool.SetTopK(rc.SchedTopK)
		}
		h.Pool.RefreshInflight()
	}
	if setter, ok := h.Sched.(escapeThresholdSetter); ok {
		if hasDefaults || ov.StickyEscapeTTFTMS != nil || ov.StickyEscapeErrorRate != nil {
			setter.SetEscapeThresholds(time.Duration(rc.StickyEscapeTTFTMS)*time.Millisecond, rc.StickyEscapeErrorRate)
		}
	}
	if h.Up != nil {
		h.Up.SetStandardH2Shards(h.Settings.UpstreamConfig().EffectiveMistralH2Shards())
	}
}

func (h *Handler) maxBody() int64 {
	if h.Settings != nil {
		if ov := h.Settings.RuntimeOverrides(); ov.MaxBodyMB != nil && *ov.MaxBodyMB > 0 {
			return int64(*ov.MaxBodyMB) << 20
		}
	}
	if h.MaxBody > 0 {
		return h.MaxBody
	}
	return 16 << 20
}

func (h *Handler) maxAttempts() int {
	if h.Settings != nil {
		if ov := h.Settings.RuntimeOverrides(); ov.MaxAttempts != nil && *ov.MaxAttempts > 0 {
			return *ov.MaxAttempts
		}
	}
	if h.MaxAttempts > 0 {
		return h.MaxAttempts
	}
	return 5
}

func (h *Handler) accountWait() time.Duration {
	if h.Settings != nil {
		if ov := h.Settings.RuntimeOverrides(); ov.RedisWaitMS != nil {
			if *ov.RedisWaitMS <= 0 {
				return 0
			}
			return time.Duration(*ov.RedisWaitMS) * time.Millisecond
		}
	}
	return h.AccountWait
}

func (h *Handler) sharedLimitFailOpen() bool {
	if h.Settings != nil {
		if ov := h.Settings.RuntimeOverrides(); ov.SharedLimitFailOpen != nil {
			return *ov.SharedLimitFailOpen
		}
	}
	return h.SharedLimitFailOpen
}

func (h *Handler) firstOutputTimeout() time.Duration {
	if h.Settings != nil {
		if ov := h.Settings.RuntimeOverrides(); ov.FirstOutputMS != nil {
			if *ov.FirstOutputMS <= 0 {
				return 0
			}
			return time.Duration(*ov.FirstOutputMS) * time.Millisecond
		}
	}
	return h.FirstOutputTimeout
}

func (h *Handler) downstreamWriteTimeout() time.Duration {
	if h.Settings != nil {
		if ov := h.Settings.RuntimeOverrides(); ov.DownstreamWriteMS != nil {
			if *ov.DownstreamWriteMS < 0 {
				return -1
			}
			if *ov.DownstreamWriteMS == 0 {
				return 30 * time.Second
			}
			return time.Duration(*ov.DownstreamWriteMS) * time.Millisecond
		}
	}
	if h.DownstreamWriteTimeout == 0 {
		return 30 * time.Second
	}
	return h.DownstreamWriteTimeout
}

func (h *Handler) globalInflightFallback() int {
	if h.Settings != nil {
		ov := h.Settings.RuntimeOverrides()
		if ov.PerAccountInflight != nil || ov.RedisInflight != nil {
			return h.Settings.RuntimeConfig().GlobalInflight()
		}
		if g := h.Settings.RuntimeConfig().GlobalInflight(); g > 0 {
			return g
		}
	}
	return h.AccountInflight
}

// activeLimiter returns the cross-process per-account slot limiter when active.
// Setting runtime.redis_inflight to 0 in the panel disables it immediately
// without restarting; setting it > 0 activates SharedLimiter if Redis is
// connected.
func (h *Handler) activeLimiter() InflightLimiter {
	if h.Settings != nil {
		if ov := h.Settings.RuntimeOverrides(); ov.RedisInflight != nil {
			if *ov.RedisInflight <= 0 {
				return nil
			}
			if h.SharedLimiter != nil {
				return h.SharedLimiter
			}
			return h.Limiter
		}
	}
	return h.Limiter
}
