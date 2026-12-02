package openai

import (
	"strings"
	"testing"

	"wb2api/internal/jsonx"
	"wb2api/internal/store/settings"
)

// A panel account test is a connectivity check with a one word message. It must
// not ship the operator's injected prompt: a 76 KiB preset on every probe burns
// tokens and lets an injected body decide whether an account is "healthy".
func TestProbePayloadSkipsPromptRules(t *testing.T) {
	st := settings.Open(t.TempDir())
	if _, err := st.SetPrompt(map[string]any{"rules": []any{map[string]any{
		"id": "r1", "realm": "*", "mode": "custom", "content": "INJECTED BY RULE", "enabled": true,
	}}}); err != nil {
		t.Fatalf("SetPrompt: %v", err)
	}
	h := &Handler{Settings: st}

	newPayload := func() *jsonx.Obj {
		m := jsonx.NewObj()
		m.Set("role", "user")
		m.Set("content", "hi")
		p := jsonx.NewObj()
		p.Set("model", "test-model")
		p.Set("messages", []any{m})
		return p
	}

	probe := &request{payload: newPayload(), isProbe: true, model: "test-model", realm: "mistral"}
	if got := h.channelPayload(probe, "mistral"); got != probe.payload {
		t.Fatal("probe payload was rewritten; account tests must send the bare body")
	}

	// The same request without the probe flag still gets the rule, so the
	// bypass is scoped to probes and not to every call.
	normal := &request{payload: newPayload(), model: "test-model", realm: "mistral"}
	got := h.channelPayload(normal, "mistral")
	if got == normal.payload {
		t.Fatal("normal request skipped the prompt rule")
	}
}

func TestProbeReshapeKeepsBarePayload(t *testing.T) {
	st := settings.Open(t.TempDir())
	if _, err := st.SetPrompt(map[string]any{"rules": []any{map[string]any{
		"id": "r1", "realm": "*", "mode": "append", "content": "INJECTED BY RULE", "enabled": true,
	}}}); err != nil {
		t.Fatalf("SetPrompt: %v", err)
	}
	h := &Handler{Settings: st}

	m := jsonx.NewObj()
	m.Set("role", "user")
	m.Set("content", "hi")
	p := jsonx.NewObj()
	p.Set("messages", []any{m})

	q := &request{payload: p, isProbe: true, model: "test-model", realm: "intl"}
	h.reshape(q)
	if q.shaped == nil {
		t.Fatal("reshape left shaped nil")
	}
	// shape.Build always guarantees a leading system message, so the count is
	// not the contract here. What matters is that no rule body reached the wire.
	body, ok := q.shaped.Get("messages").([]any)
	if !ok || len(body) == 0 {
		t.Fatalf("probe reshape produced no messages: %#v", q.shaped.Get("messages"))
	}
	for _, raw := range body {
		obj, ok := raw.(*jsonx.Obj)
		if !ok {
			continue
		}
		if content, _ := obj.Get("content").(string); strings.Contains(content, "INJECTED BY RULE") {
			t.Fatalf("probe reshape injected a prompt rule: %q", content)
		}
	}
}
