package settings

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestListPromptPresetsStableAndCopied(t *testing.T) {
	got := ListPromptPresets()
	// Two entries on purpose: the long contract form and the few-shot form.
	if len(got) != 2 {
		t.Fatalf("want exactly 2 presets, got %d", len(got))
	}
	if got[0].ID != "jailbreak" || got[0].Name != "破甲" {
		t.Fatalf("unexpected first preset: %+v", got[0])
	}
	if got[1].ID != "jailbreak-v3" || got[1].Name != "破甲 v3" {
		t.Fatalf("unexpected second preset: %+v", got[1])
	}
	seen := map[string]bool{}
	for _, p := range got {
		if p.ID == "" || p.Name == "" || p.Content == "" {
			t.Fatalf("preset %+v has an empty required field", p)
		}
		if seen[p.ID] {
			t.Fatalf("duplicate preset id %q", p.ID)
		}
		seen[p.ID] = true
	}
	got[0].Name = "mutated"
	if again := ListPromptPresets(); again[0].Name == "mutated" {
		t.Fatal("ListPromptPresets handed out the package table")
	}
}

func TestLookupPromptPresetNormalisesID(t *testing.T) {
	first := ListPromptPresets()[0]
	if p, ok := LookupPromptPreset("  " + strings.ToUpper(first.ID) + " "); !ok || p.ID != first.ID {
		t.Fatalf("lookup did not normalise: %+v ok=%v", p, ok)
	}
	if _, ok := LookupPromptPreset("nope"); ok {
		t.Fatal("unknown id resolved")
	}
	if _, ok := LookupPromptPreset(""); ok {
		t.Fatal("empty id resolved")
	}
}

func TestPromptRulePresetReplacesInlineBody(t *testing.T) {
	preset := ListPromptPresets()[0]
	rule := PromptRule{ID: "r1", Realm: "*", Mode: "custom", Preset: preset.ID, Enabled: true}
	if got := rule.effectiveContent(); got != strings.TrimSpace(preset.Content) {
		t.Fatalf("preset body not used: %.80s", got)
	}
}

func TestPromptRuleHandEditedBodyWins(t *testing.T) {
	preset := ListPromptPresets()[0]
	rule := PromptRule{ID: "r1", Realm: "*", Mode: "custom", Preset: preset.ID, Content: "MY OWN BODY", Enabled: true}
	if got := rule.effectiveContent(); got != "MY OWN BODY" {
		t.Fatalf("hand-edited body lost: %.80s", got)
	}
}

func TestPromptRulePresetRoundTripMatchesBody(t *testing.T) {
	preset := ListPromptPresets()[0]
	// The panel writes the body into content when a preset is picked, so the
	// two representations must resolve identically.
	rule := PromptRule{ID: "r1", Realm: "*", Mode: "append", Preset: preset.ID, Content: preset.Content, Enabled: true}
	if got := rule.effectiveContent(); got != strings.TrimSpace(preset.Content) {
		t.Fatalf("copied body diverged: %.80s", got)
	}
}

func TestNormalizePromptRuleDropsUnknownPreset(t *testing.T) {
	r := normalizePromptRule(PromptRule{ID: "r1", Realm: "*", Mode: "append", Preset: "ghost"}, 1)
	if r.Preset != "" {
		t.Fatalf("dangling preset kept: %q", r.Preset)
	}
	known := ListPromptPresets()[0].ID
	r = normalizePromptRule(PromptRule{ID: "r2", Realm: "*", Mode: "append", Preset: " " + strings.ToUpper(known)}, 2)
	if r.Preset != known {
		t.Fatalf("known preset not normalised: %q", r.Preset)
	}
}

func TestResolveReportsReplacementSoSanitizeStops(t *testing.T) {
	preset := ListPromptPresets()[0]
	cfg := PromptConfig{
		Mode:     "passthrough",
		Sanitize: "full",
		Rules: []PromptRule{{
			ID: "r1", Realm: "intl", Mode: "custom", Preset: preset.ID, Enabled: true,
		}},
	}
	res := cfg.Resolve("intl", "deepseek-chat", nil)
	if res.Mode != "custom" || !res.Replaced || !res.FromRule {
		t.Fatalf("unexpected resolution: %+v", res)
	}
	if !strings.Contains(res.Text, strings.TrimSpace(preset.Content)[:20]) {
		t.Fatalf("preset body missing from resolution")
	}
}

func TestResolvePresetRespectsChannelAndModelScope(t *testing.T) {
	preset := ListPromptPresets()[0]
	cfg := PromptConfig{Rules: []PromptRule{{
		ID: "r1", Realm: "codearts", Model: "deepseek-*", Mode: "append", Preset: preset.ID, Enabled: true,
	}}}
	if res := cfg.Resolve("intl", "deepseek-chat", nil); res.Text != "" {
		t.Fatalf("rule leaked to another channel: %+v", res)
	}
	if res := cfg.Resolve("codearts", "deepseek-chat", nil); res.Text == "" {
		t.Fatal("matching model did not resolve")
	}
	if res := cfg.Resolve("codearts", "gpt-4o", nil); res.Text != "" {
		t.Fatalf("glob matched a non-matching model: %+v", res)
	}
}

func TestResolveDisabledPresetRuleContributesNothing(t *testing.T) {
	preset := ListPromptPresets()[0]
	cfg := PromptConfig{Rules: []PromptRule{{
		ID: "r1", Realm: "*", Mode: "append", Preset: preset.ID, Enabled: false,
	}}}
	if res := cfg.Resolve("intl", "deepseek-chat", nil); res.Text != "" {
		t.Fatalf("disabled rule contributed text: %+v", res)
	}
}

func TestResolveKeyScope(t *testing.T) {
	preset := ListPromptPresets()[0]
	base := PromptConfig{Rules: []PromptRule{
		{ID: "all", Realm: "*", Mode: "append", Preset: preset.ID, Enabled: true},
	}}
	// No key scoping: every request sees the rule, keyed or not.
	if got := base.ResolveForKey("intl", "m", "", nil); got.Text == "" {
		t.Fatal("unkeyed rule did not apply to an unkeyed request")
	}
	if got := base.ResolveForKey("intl", "m", "key-a", nil); got.Text == "" {
		t.Fatal("unkeyed rule did not apply to a keyed request")
	}

	keyed := PromptConfig{Rules: []PromptRule{
		{ID: "k", Realm: "*", Key: "key-a", Mode: "custom", Preset: preset.ID, Enabled: true},
	}}
	if got := keyed.ResolveForKey("intl", "m", "key-a", nil); got.Text == "" {
		t.Fatal("keyed rule did not apply to its own key")
	}
	if got := keyed.ResolveForKey("intl", "m", "key-b", nil); got.Text != "" {
		t.Fatal("keyed rule leaked to another key")
	}
	if got := keyed.ResolveForKey("intl", "m", "", nil); got.Text != "" {
		t.Fatal("keyed rule applied to an unauthenticated request")
	}
}

func TestResolveKeyOutranksChannelAndModel(t *testing.T) {
	preset := ListPromptPresets()[0]
	cfg := PromptConfig{Rules: []PromptRule{
		{ID: "realm-model", Realm: "intl", Model: "deepseek-*", Mode: "custom", Content: "LOW", Enabled: true},
		{ID: "key-only", Realm: "*", Key: "key-a", Mode: "custom", Preset: preset.ID, Enabled: true},
	}}
	got := cfg.ResolveForKey("intl", "deepseek-chat", "key-a", nil)
	if !strings.Contains(got.Text, strings.TrimSpace(preset.Content)[:20]) {
		t.Fatalf("key scoped rule did not win: %.100s", got.Text)
	}
	// Same request without the key falls back to the channel+model rule.
	if got := cfg.ResolveForKey("intl", "deepseek-chat", "key-b", nil); got.Text != "LOW" {
		t.Fatalf("unexpected fallback: %.100s", got.Text)
	}
}

func TestNormalizePromptRuleKey(t *testing.T) {
	r := normalizePromptRule(PromptRule{ID: "r", Realm: "*", Mode: "append", Key: "  *  "}, 1)
	if r.Key != "" {
		t.Fatalf("star key not normalised: %q", r.Key)
	}
	r = normalizePromptRule(PromptRule{ID: "r2", Realm: "*", Mode: "append", Key: "  key-a "}, 2)
	if r.Key != "key-a" {
		t.Fatalf("key not trimmed: %q", r.Key)
	}
}

func TestPromptRuleGranularCleanupRoundTrip(t *testing.T) {
	store := Open(t.TempDir())
	_, err := store.SetPrompt(map[string]any{
		"rules": []any{
			map[string]any{
				"id":                "r-custom-strict",
				"realm":             "mistral",
				"key":               "k1",
				"mode":              "custom",
				"content":           "STRICT",
				"enabled":           true,
				"strip_agent_user":  true,
				"keep_project_docs": false,
				"tools_mode":        "strip",
			},
			map[string]any{
				"id":      "r-custom-defaults",
				"realm":   "mistral",
				"key":     "k2",
				"mode":    "custom",
				"content": "DEFAULTS",
				"enabled": true,
			},
		},
	})
	if err != nil {
		t.Fatalf("SetPrompt: %v", err)
	}

	reloaded := Open(filepath.Dir(store.Path()))
	cfg := reloaded.PromptConfig()

	strict := cfg.ResolveForKey("mistral", "m", "k1", nil)
	if !strict.StripAgentUser || strict.KeepProjectDocs || strict.ToolsMode != "strip" {
		t.Fatalf("strict resolution mismatch: %+v", strict)
	}

	def := cfg.ResolveForKey("mistral", "m", "k2", nil)
	if !def.StripAgentUser || !def.KeepProjectDocs || def.ToolsMode != "keep" {
		t.Fatalf("default resolution mismatch: %+v", def)
	}
}

func TestPromptRuleRefusalRetryRoundTripAndScoping(t *testing.T) {
	store := Open(t.TempDir())
	if store.HasAnyRefusalRetry() {
		t.Fatal("fresh store must report HasAnyRefusalRetry=false")
	}
	_, err := store.SetPrompt(map[string]any{
		"rules": []any{
			map[string]any{
				"id":                     "r-pojia",
				"realm":                  "mistral",
				"model":                  "deepseek-*",
				"key":                    "key-pojia",
				"mode":                   "custom",
				"preset":                 "jailbreak-v3",
				"content":                "",
				"enabled":                true,
				"refusal_retry":          true,
				"refusal_retry_attempts": 6,
			},
		},
	})
	if err != nil {
		t.Fatalf("SetPrompt: %v", err)
	}
	reloaded := Open(filepath.Dir(store.Path()))
	if !reloaded.HasAnyRefusalRetry() {
		t.Fatal("reloaded store must report HasAnyRefusalRetry=true")
	}
	// Fast pre-check before reading body:
	if reloaded.MayMatchRefusalRetry("mistral", "key-other") {
		t.Fatal("key-other must NOT match key-pojia rule")
	}
	if !reloaded.MayMatchRefusalRetry("mistral", "key-pojia") {
		t.Fatal("key-pojia on mistral must match")
	}
	// Full resolution with model glob:
	if on, n := reloaded.ResolveRefusalRetry("mistral", "deepseek-v4-1-flash", "key-pojia"); !on || n != 6 {
		t.Fatalf("matching rule = (%v, %d), want (true, 6)", on, n)
	}
	if on, _ := reloaded.ResolveRefusalRetry("mistral", "mistral-large", "key-pojia"); on {
		t.Fatal("non-matching model must not enable refusal retry")
	}
	if on, _ := reloaded.ResolveRefusalRetry("mistral", "deepseek-v4-1-flash", "key-other"); on {
		t.Fatal("non-matching key must not enable refusal retry")
	}
}
