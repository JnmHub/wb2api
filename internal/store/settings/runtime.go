package settings

import (
	"fmt"
	"strings"
)

const (
	runtimeGroupKey = "runtime"

	DefaultSchedTopK             = 1
	DefaultMaxAttempts           = 5
	DefaultStickyEscapeTTFTMS    = 15000
	DefaultStickyEscapeErrorRate = 0.5
	DefaultPerAccountInflight    = 0
	DefaultRedisInflight         = 0
	DefaultRedisWaitMS           = 0
	DefaultSharedLimitFailOpen   = false
	DefaultMaxBodyMB             = 16
	DefaultFirstOutputMS         = 0
	DefaultDownstreamWriteMS     = 30000

	maxSchedTopK          = 64
	maxAttemptsLimit      = 50
	minStickyEscapeTTFTMS = 1000
	maxStickyEscapeTTFTMS = 600_000
	maxRedisWaitMS        = 300_000
	maxBodyMBLimit        = 1024
	maxFirstOutputMS      = 600_000
	maxDownstreamWriteMS  = 600_000
)

// RuntimeConfig holds hot-reloadable gateway tuning parameters that used to
// require CLI flags or environment variables and a process restart. Startup
// CLI/env values serve only as initial defaults until saved in the panel.
type RuntimeConfig struct {
	// Scheduling & load balancing
	SchedTopK             int     `json:"sched_top_k"`
	MaxAttempts           int     `json:"max_attempts"`
	StickyEscapeTTFTMS    int     `json:"sticky_escape_ttft_ms"`
	StickyEscapeErrorRate float64 `json:"sticky_escape_error_rate"`

	// Concurrency & admission
	PerAccountInflight  int  `json:"per_account_inflight"`
	RedisInflight       int  `json:"redis_inflight"`
	RedisWaitMS         int  `json:"redis_wait_ms"`
	SharedLimitFailOpen bool `json:"shared_limit_fail_open"`

	// Body ceiling & timeouts
	MaxBodyMB         int `json:"max_body_mb"`
	FirstOutputMS     int `json:"first_output_ms"`
	DownstreamWriteMS int `json:"downstream_write_ms"`
}

// DefaultRuntimeConfig returns the built-in defaults matching cmd/hub flags.
func DefaultRuntimeConfig() RuntimeConfig {
	return RuntimeConfig{
		SchedTopK:             DefaultSchedTopK,
		MaxAttempts:           DefaultMaxAttempts,
		StickyEscapeTTFTMS:    DefaultStickyEscapeTTFTMS,
		StickyEscapeErrorRate: DefaultStickyEscapeErrorRate,
		PerAccountInflight:    DefaultPerAccountInflight,
		RedisInflight:         DefaultRedisInflight,
		RedisWaitMS:           DefaultRedisWaitMS,
		SharedLimitFailOpen:   DefaultSharedLimitFailOpen,
		MaxBodyMB:             DefaultMaxBodyMB,
		FirstOutputMS:         DefaultFirstOutputMS,
		DownstreamWriteMS:     DefaultDownstreamWriteMS,
	}
}

// GlobalInflight merges PerAccountInflight and RedisInflight into one global
// per-account fallback ceiling (0 = unlimited).
func (c RuntimeConfig) GlobalInflight() int {
	g := c.PerAccountInflight
	if g < 0 {
		g = 0
	}
	if c.RedisInflight > 0 && (g <= 0 || c.RedisInflight < g) {
		g = c.RedisInflight
	}
	return g
}

// RuntimeOverrides records which runtime fields were explicitly persisted in
// settings.json / PostgreSQL wb_settings, so live readers only override direct
// struct fields (e.g. in unit tests) when a setting was actually configured.
type RuntimeOverrides struct {
	SchedTopK             *int
	MaxAttempts           *int
	StickyEscapeTTFTMS    *int
	StickyEscapeErrorRate *float64
	PerAccountInflight    *int
	RedisInflight         *int
	RedisWaitMS           *int
	SharedLimitFailOpen   *bool
	MaxBodyMB             *int
	FirstOutputMS         *int
	DownstreamWriteMS     *int
}

func clampRuntimeDefaults(d RuntimeConfig) RuntimeConfig {
	if d.SchedTopK < 1 {
		d.SchedTopK = DefaultSchedTopK
	} else if d.SchedTopK > maxSchedTopK {
		d.SchedTopK = maxSchedTopK
	}
	if d.MaxAttempts < 1 {
		d.MaxAttempts = DefaultMaxAttempts
	} else if d.MaxAttempts > maxAttemptsLimit {
		d.MaxAttempts = maxAttemptsLimit
	}
	if d.StickyEscapeTTFTMS < minStickyEscapeTTFTMS {
		d.StickyEscapeTTFTMS = DefaultStickyEscapeTTFTMS
	} else if d.StickyEscapeTTFTMS > maxStickyEscapeTTFTMS {
		d.StickyEscapeTTFTMS = maxStickyEscapeTTFTMS
	}
	if d.StickyEscapeErrorRate <= 0 || d.StickyEscapeErrorRate > 1 {
		d.StickyEscapeErrorRate = DefaultStickyEscapeErrorRate
	}
	if d.PerAccountInflight < 0 {
		d.PerAccountInflight = 0
	} else if d.PerAccountInflight > maxInflightLimit {
		d.PerAccountInflight = maxInflightLimit
	}
	if d.RedisInflight < 0 {
		d.RedisInflight = 0
	} else if d.RedisInflight > maxInflightLimit {
		d.RedisInflight = maxInflightLimit
	}
	if d.RedisWaitMS < 0 {
		d.RedisWaitMS = 0
	} else if d.RedisWaitMS > maxRedisWaitMS {
		d.RedisWaitMS = maxRedisWaitMS
	}
	if d.MaxBodyMB < 1 {
		d.MaxBodyMB = DefaultMaxBodyMB
	} else if d.MaxBodyMB > maxBodyMBLimit {
		d.MaxBodyMB = maxBodyMBLimit
	}
	if d.FirstOutputMS < 0 {
		d.FirstOutputMS = 0
	} else if d.FirstOutputMS > maxFirstOutputMS {
		d.FirstOutputMS = maxFirstOutputMS
	}
	if d.DownstreamWriteMS < -1 {
		d.DownstreamWriteMS = -1
	} else if d.DownstreamWriteMS > maxDownstreamWriteMS {
		d.DownstreamWriteMS = maxDownstreamWriteMS
	}
	return d
}

func parseIntRange(v any, minVal, maxVal int) (int, bool) {
	switch value := v.(type) {
	case bool, string:
		return 0, false
	case int:
		if value >= minVal && value <= maxVal {
			return value, true
		}
		return 0, false
	case int64:
		if value >= int64(minVal) && value <= int64(maxVal) {
			return int(value), true
		}
		return 0, false
	default:
		f, ok := numberFloat(v)
		if !ok || f < float64(minVal) || f > float64(maxVal) || float64(int(f)) != f {
			return 0, false
		}
		return int(f), true
	}
}

func parseFloatRange(v any, minVal, maxVal float64) (float64, bool) {
	switch v.(type) {
	case bool, string:
		return 0, false
	}
	f, ok := numberFloat(v)
	if !ok || f < minVal || f > maxVal {
		return 0, false
	}
	return f, true
}

func parseRuntimeOverrides(d Doc) RuntimeOverrides {
	var ov RuntimeOverrides
	g, ok := d[runtimeGroupKey].(map[string]any)
	if !ok || len(g) == 0 {
		return ov
	}
	if v, has := g["sched_top_k"]; has && v != nil {
		if n, ok := parseIntRange(v, 1, maxSchedTopK); ok {
			ov.SchedTopK = &n
		}
	}
	if v, has := g["max_attempts"]; has && v != nil {
		if n, ok := parseIntRange(v, 1, maxAttemptsLimit); ok {
			ov.MaxAttempts = &n
		}
	}
	if v, has := g["sticky_escape_ttft_ms"]; has && v != nil {
		if n, ok := parseIntRange(v, minStickyEscapeTTFTMS, maxStickyEscapeTTFTMS); ok {
			ov.StickyEscapeTTFTMS = &n
		}
	}
	if v, has := g["sticky_escape_error_rate"]; has && v != nil {
		if f, ok := parseFloatRange(v, 0.01, 1.0); ok {
			ov.StickyEscapeErrorRate = &f
		}
	}
	if v, has := g["per_account_inflight"]; has && v != nil {
		if n, ok := parseIntRange(v, 0, maxInflightLimit); ok {
			ov.PerAccountInflight = &n
		}
	}
	if v, has := g["redis_inflight"]; has && v != nil {
		if n, ok := parseIntRange(v, 0, maxInflightLimit); ok {
			ov.RedisInflight = &n
		}
	}
	if v, has := g["redis_wait_ms"]; has && v != nil {
		if n, ok := parseIntRange(v, 0, maxRedisWaitMS); ok {
			ov.RedisWaitMS = &n
		}
	}
	if v, has := g["shared_limit_fail_open"]; has && v != nil {
		if b, ok := v.(bool); ok {
			ov.SharedLimitFailOpen = &b
		}
	}
	if v, has := g["max_body_mb"]; has && v != nil {
		if n, ok := parseIntRange(v, 1, maxBodyMBLimit); ok {
			ov.MaxBodyMB = &n
		}
	}
	if v, has := g["first_output_ms"]; has && v != nil {
		if n, ok := parseIntRange(v, 0, maxFirstOutputMS); ok {
			ov.FirstOutputMS = &n
		}
	}
	if v, has := g["downstream_write_ms"]; has && v != nil {
		if n, ok := parseIntRange(v, -1, maxDownstreamWriteMS); ok {
			ov.DownstreamWriteMS = &n
		}
	}
	return ov
}

// SetRuntimeDefaults installs startup CLI/env values as the base defaults used
// whenever a field is not explicitly saved in settings.json / wb_settings.
func (s *Store) SetRuntimeDefaults(d RuntimeConfig) {
	if s == nil {
		return
	}
	clamped := clampRuntimeDefaults(d)
	s.runtimeDefs.Store(&clamped)
}

// HasRuntimeDefaults reports whether startup CLI/env defaults were registered.
func (s *Store) HasRuntimeDefaults() bool {
	return s != nil && s.runtimeDefs.Load() != nil
}

// RuntimeDefaults returns the startup CLI/env baseline defaults.
func (s *Store) RuntimeDefaults() RuntimeConfig {
	if s != nil {
		if p := s.runtimeDefs.Load(); p != nil {
			return *p
		}
	}
	return DefaultRuntimeConfig()
}

// RuntimeOverrides returns the explicitly persisted runtime overrides (O(1)
// lock-free snapshot lookup).
func (s *Store) RuntimeOverrides() RuntimeOverrides {
	if s == nil {
		return RuntimeOverrides{}
	}
	return s.refresh().runtimeOv
}

// RuntimeConfig returns the effective runtime configuration: startup defaults
// overlaid with any persisted overrides from settings.json / PostgreSQL.
func (s *Store) RuntimeConfig() RuntimeConfig {
	cfg := s.RuntimeDefaults()
	if s == nil {
		return cfg
	}
	ov := s.refresh().runtimeOv
	if ov.SchedTopK != nil {
		cfg.SchedTopK = *ov.SchedTopK
	}
	if ov.MaxAttempts != nil {
		cfg.MaxAttempts = *ov.MaxAttempts
	}
	if ov.StickyEscapeTTFTMS != nil {
		cfg.StickyEscapeTTFTMS = *ov.StickyEscapeTTFTMS
	}
	if ov.StickyEscapeErrorRate != nil {
		cfg.StickyEscapeErrorRate = *ov.StickyEscapeErrorRate
	}
	if ov.PerAccountInflight != nil {
		cfg.PerAccountInflight = *ov.PerAccountInflight
	}
	if ov.RedisInflight != nil {
		cfg.RedisInflight = *ov.RedisInflight
	}
	if ov.RedisWaitMS != nil {
		cfg.RedisWaitMS = *ov.RedisWaitMS
	}
	if ov.SharedLimitFailOpen != nil {
		cfg.SharedLimitFailOpen = *ov.SharedLimitFailOpen
	}
	if ov.MaxBodyMB != nil {
		cfg.MaxBodyMB = *ov.MaxBodyMB
	}
	if ov.FirstOutputMS != nil {
		cfg.FirstOutputMS = *ov.FirstOutputMS
	}
	if ov.DownstreamWriteMS != nil {
		cfg.DownstreamWriteMS = *ov.DownstreamWriteMS
	}
	return cfg
}

// SetRuntime validates and persists updates to the "runtime" settings group.
// Passing nil for a key clears its persisted override and reverts to startup defaults.
func (s *Store) SetRuntime(patch map[string]any) (RuntimeConfig, error) {
	clean := map[string]any{}
	clearKeys := []string{}
	for rawKey, v := range patch {
		k := strings.ToLower(strings.TrimSpace(rawKey))
		if v == nil {
			switch k {
			case "sched_top_k", "max_attempts", "sticky_escape_ttft_ms", "sticky_escape_error_rate",
				"per_account_inflight", "redis_inflight", "redis_wait_ms", "shared_limit_fail_open",
				"max_body_mb", "first_output_ms", "downstream_write_ms":
				clearKeys = append(clearKeys, k)
				continue
			default:
				return RuntimeConfig{}, fmt.Errorf("unknown runtime setting %q", rawKey)
			}
		}
		switch k {
		case "sched_top_k":
			n, ok := parseIntRange(v, 1, maxSchedTopK)
			if !ok {
				return RuntimeConfig{}, fmt.Errorf("%s must be a whole number between 1 and %d", k, maxSchedTopK)
			}
			clean[k] = n
		case "max_attempts":
			n, ok := parseIntRange(v, 1, maxAttemptsLimit)
			if !ok {
				return RuntimeConfig{}, fmt.Errorf("%s must be a whole number between 1 and %d", k, maxAttemptsLimit)
			}
			clean[k] = n
		case "sticky_escape_ttft_ms":
			n, ok := parseIntRange(v, minStickyEscapeTTFTMS, maxStickyEscapeTTFTMS)
			if !ok {
				return RuntimeConfig{}, fmt.Errorf("%s must be a whole number between %d and %d", k, minStickyEscapeTTFTMS, maxStickyEscapeTTFTMS)
			}
			clean[k] = n
		case "sticky_escape_error_rate":
			f, ok := parseFloatRange(v, 0.01, 1.0)
			if !ok {
				return RuntimeConfig{}, fmt.Errorf("%s must be a number between 0.01 and 1.0", k)
			}
			clean[k] = f
		case "per_account_inflight", "redis_inflight":
			n, ok := parseIntRange(v, 0, maxInflightLimit)
			if !ok {
				return RuntimeConfig{}, fmt.Errorf("%s must be a whole number between 0 and %d", k, maxInflightLimit)
			}
			clean[k] = n
		case "redis_wait_ms":
			n, ok := parseIntRange(v, 0, maxRedisWaitMS)
			if !ok {
				return RuntimeConfig{}, fmt.Errorf("%s must be a whole number between 0 and %d", k, maxRedisWaitMS)
			}
			clean[k] = n
		case "shared_limit_fail_open":
			b, ok := v.(bool)
			if !ok {
				return RuntimeConfig{}, fmt.Errorf("%s must be a boolean", k)
			}
			clean[k] = b
		case "max_body_mb":
			n, ok := parseIntRange(v, 1, maxBodyMBLimit)
			if !ok {
				return RuntimeConfig{}, fmt.Errorf("%s must be a whole number between 1 and %d", k, maxBodyMBLimit)
			}
			clean[k] = n
		case "first_output_ms":
			n, ok := parseIntRange(v, 0, maxFirstOutputMS)
			if !ok {
				return RuntimeConfig{}, fmt.Errorf("%s must be a whole number between 0 and %d", k, maxFirstOutputMS)
			}
			clean[k] = n
		case "downstream_write_ms":
			n, ok := parseIntRange(v, -1, maxDownstreamWriteMS)
			if !ok {
				return RuntimeConfig{}, fmt.Errorf("%s must be a whole number between -1 and %d", k, maxDownstreamWriteMS)
			}
			clean[k] = n
		default:
			return RuntimeConfig{}, fmt.Errorf("unknown runtime setting %q", rawKey)
		}
	}
	err := s.Update(func(d Doc) error {
		cur := map[string]any{}
		if existing, ok := d[runtimeGroupKey].(map[string]any); ok {
			for k, v := range existing {
				cur[k] = v
			}
		}
		for _, k := range clearKeys {
			delete(cur, k)
		}
		for k, v := range clean {
			cur[k] = v
		}
		if len(cur) == 0 {
			delete(d, runtimeGroupKey)
		} else {
			d[runtimeGroupKey] = cur
		}
		return nil
	})
	return s.RuntimeConfig(), err
}
