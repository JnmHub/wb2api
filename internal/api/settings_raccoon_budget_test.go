package api

import (
	"net/http"
	"testing"

	"wb2api/internal/store/settings"
)

func TestSettingsRaccoonDeepSeekBudgetDefaultsAndPatch(t *testing.T) {
	f := newSettingsFixture(t)

	// Defaults should be active out of the box when unset on disk.
	up := f.st.UpstreamConfig()
	if up.RaccoonDeepSeekMinMaxTokens != settings.DefaultRaccoonDeepSeekMinMaxTokens {
		t.Fatalf("default min_max_tokens = %d, want %d", up.RaccoonDeepSeekMinMaxTokens, settings.DefaultRaccoonDeepSeekMinMaxTokens)
	}
	if !up.RaccoonDeepSeekDefaultLowEffort {
		t.Fatalf("default low_effort = false, want true")
	}

	// GET snapshot exposes the new fields.
	code, snap := f.do(t, http.MethodGet, "/api/v2/settings", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v2/settings status = %d: %v", code, snap)
	}
	upstream, _ := snap["upstream"].(map[string]any)
	if upstream["raccoon_deepseek_min_max_tokens"] != float64(32768) {
		t.Fatalf("snapshot min_max_tokens = %v, want 32768", upstream["raccoon_deepseek_min_max_tokens"])
	}
	if upstream["raccoon_deepseek_default_low_effort"] != true {
		t.Fatalf("snapshot low_effort = %v, want true", upstream["raccoon_deepseek_default_low_effort"])
	}

	// PATCH can disable or customize both fields and persists them.
	code, out := f.do(t, http.MethodPatch, "/api/v2/settings", `{"upstream":{"raccoon_deepseek_min_max_tokens":0,"raccoon_deepseek_default_low_effort":false}}`)
	if code != http.StatusOK {
		t.Fatalf("PATCH disable status = %d: %v", code, out)
	}
	persisted := settings.Open(f.dir).UpstreamConfig()
	if persisted.RaccoonDeepSeekMinMaxTokens != 0 || persisted.RaccoonDeepSeekDefaultLowEffort {
		t.Fatalf("persisted = %+v, want 0 and false", persisted)
	}

	// PATCH can set custom positive floor.
	code, out = f.do(t, http.MethodPatch, "/api/v2/settings", `{"upstream":{"raccoon_deepseek_min_max_tokens":24576,"raccoon_deepseek_default_low_effort":true}}`)
	if code != http.StatusOK {
		t.Fatalf("PATCH custom status = %d: %v", code, out)
	}
	persisted = settings.Open(f.dir).UpstreamConfig()
	if persisted.RaccoonDeepSeekMinMaxTokens != 24576 || !persisted.RaccoonDeepSeekDefaultLowEffort {
		t.Fatalf("persisted custom = %+v, want 24576 and true", persisted)
	}

	// PATCH rejects invalid values.
	for _, body := range []string{
		`{"upstream":{"raccoon_deepseek_min_max_tokens":-1}}`,
		`{"upstream":{"raccoon_deepseek_min_max_tokens":200000}}`,
		`{"upstream":{"raccoon_deepseek_min_max_tokens":12.5}}`,
		`{"upstream":{"raccoon_deepseek_min_max_tokens":"32768"}}`,
		`{"upstream":{"raccoon_deepseek_default_low_effort":"yes"}}`,
	} {
		if code, _ := f.do(t, http.MethodPatch, "/api/v2/settings", body); code != http.StatusBadRequest {
			t.Fatalf("PATCH %s status = %d, want 400", body, code)
		}
	}
}
