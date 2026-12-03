package settings

import "testing"

func TestAnswerRetryDefaultsOff(t *testing.T) {
	s := Open(t.TempDir())
	cfg := s.AnswerRetryConfig()
	if cfg.Enabled {
		t.Fatal("fresh install must default to off")
	}
	if cfg.Attempts != DefaultAnswerRetryAttempts {
		t.Fatalf("default attempts = %d", cfg.Attempts)
	}
}

func TestAnswerRetryScopePrecedence(t *testing.T) {
	cfg := AnswerRetryConfig{Enabled: false, Attempts: 8}

	if on, n := cfg.Resolve("mistral", "deepseek-v4-1-flash-1017"); on || n != 8 {
		t.Fatalf("empty config: %v %d", on, n)
	}

	// channel-only rule
	cfg.Rules = []AnswerRetryRule{{ID: "r1", Realm: "mistral", Enabled: true, Attempts: 5}}
	if on, n := cfg.Resolve("mistral", "any-model"); !on || n != 5 {
		t.Fatalf("channel rule: %v %d", on, n)
	}
	if on, _ := cfg.Resolve("codearts", "any-model"); on {
		t.Fatal("channel rule leaked to another channel")
	}

	// model rule outranks the channel rule
	cfg.Rules = append(cfg.Rules, AnswerRetryRule{ID: "r2", Realm: "mistral", Model: "deepseek-*", Enabled: false})
	if on, _ := cfg.Resolve("mistral", "deepseek-v4-1-flash-1017"); on {
		t.Fatal("model rule should outrank the channel rule")
	}
	if on, _ := cfg.Resolve("mistral", "mistral-large-4"); !on {
		t.Fatal("a different model in the channel must keep the channel rule")
	}

	// "*" realm rule still applies to an unknown channel
	cfg.Rules = append(cfg.Rules, AnswerRetryRule{ID: "r3", Realm: "", Model: "global-*", Enabled: true, Attempts: 3})
	if on, n := cfg.Resolve("whatever", "global-model"); !on || n != 3 {
		t.Fatalf("wildcard realm rule: %v %d", on, n)
	}
}

func TestAnswerRetrySetAndReload(t *testing.T) {
	dir := t.TempDir()
	s := Open(dir)
	if _, changed, err := s.SetAnswerRetryConfig(map[string]any{
		"enabled":  true,
		"attempts": 6,
		"rules": []any{
			map[string]any{"id": "k1", "realm": "mistral", "model": "deepseek-*", "enabled": true, "attempts": 4},
		},
	}); err != nil || !changed {
		t.Fatalf("set: %v %v", changed, err)
	}

	again := Open(dir).AnswerRetryConfig()
	if !again.Enabled || again.Attempts != 6 {
		t.Fatalf("reload lost defaults: %+v", again)
	}
	if len(again.Rules) != 1 || again.Rules[0].Realm != "mistral" || again.Rules[0].Attempts != 4 {
		t.Fatalf("reload lost rule: %+v", again.Rules)
	}
	if on, n := again.Resolve("mistral", "deepseek-v4-1-flash-1017"); !on || n != 4 {
		t.Fatalf("resolved: %v %d", on, n)
	}
}

func TestAnswerRetryAttemptClamp(t *testing.T) {
	s := Open(t.TempDir())
	if _, _, err := s.SetAnswerRetryConfig(map[string]any{"attempts": 99}); err != nil {
		t.Fatal(err)
	}
	if got := s.AnswerRetryConfig().Attempts; got != 10 {
		t.Fatalf("attempts not clamped: %d", got)
	}
}

func TestRealmOfAPIKey(t *testing.T) {
	s := Open(t.TempDir())
	key, err := s.CreateKey(KeyInput{Name: strPtr("k"), Realm: strPtr("mistral")})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.RealmOfAPIKey(key.Key); got != "mistral" {
		t.Fatalf("realm = %q", got)
	}
	if got := s.RealmOfAPIKey("nope"); got != "" {
		t.Fatalf("unknown key realm = %q", got)
	}
}

func strPtr(s string) *string { return &s }
