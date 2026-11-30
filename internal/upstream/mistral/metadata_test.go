package mistral

import (
	"encoding/json"
	"testing"

	"wb2api/internal/jsonx"
)

// The routing block is what makes a chat call spend the Vibe allowance instead
// of the Studio one. Measured 2026-11-30 by capturing vibe-acp 3.1.5 and
// replaying its body over plain HTTP: with any of call_type / call_source /
// agent_entrypoint present, vibe_budget moved and api_budget stayed at
// +0.0000000%; with no metadata block at all the same call answered
// 402 billing_api_budget_exhausted once the Studio allowance was spent.
func TestCallMetadataCarriesTheRoutingKeys(t *testing.T) {
	m := CallMetadata("session-1", "message-1")
	for _, key := range []string{"call_type", "call_source", "agent_entrypoint"} {
		v, ok := m.Str(key)
		if !ok || v == "" {
			t.Fatalf("routing key %q missing from the metadata block", key)
		}
	}
	if v, _ := m.Str("session_id"); v != "session-1" {
		t.Fatalf("session_id = %q, want the caller's affinity value", v)
	}
	if v, _ := m.Str("message_id"); v != "message-1" {
		t.Fatalf("message_id = %q", v)
	}
	// The block must survive a JSON round trip: it is written to the wire body.
	raw, err := jsonx.MarshalPy(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded["call_type"] != VibeCallType {
		t.Fatalf("wire call_type = %v", decoded["call_type"])
	}
}

// Empty identifiers are fine: the block only needs to be well-formed.
func TestCallMetadataGeneratesIdentifiers(t *testing.T) {
	m := CallMetadata("", "")
	sid, _ := m.Str("session_id")
	mid, _ := m.Str("message_id")
	if len(sid) != 36 || len(mid) != 36 {
		t.Fatalf("expected uuid-shaped ids, got %q / %q", sid, mid)
	}
	if sid == mid {
		t.Fatal("session and message ids must differ")
	}
}

// StampMetadata is what the gateway calls on every outbound body. A body with
// no metadata gets the full block; one that already carries client metadata
// keeps its own keys and gains the routing ones.
func TestStampMetadataAddsAndMerges(t *testing.T) {
	body := jsonx.NewObj()
	body.Set("model", "mistral-large-4")
	StampMetadata(body, "s1", "m1")
	if !HasRoutingMetadata(body) {
		t.Fatal("a stamped body must carry routing metadata")
	}

	withOwn := jsonx.NewObj()
	own := jsonx.NewObj()
	own.Set("client_name", "their-client")
	own.Set("trace", "abc")
	withOwn.Set(MetadataKey, own)
	StampMetadata(withOwn, "s2", "m2")
	merged, ok := withOwn.Obj(MetadataKey)
	if !ok || merged == nil {
		t.Fatal("metadata was dropped")
	}
	if v, _ := merged.Str("client_name"); v != "their-client" {
		t.Fatalf("caller metadata was overwritten: %q", v)
	}
	if v, _ := merged.Str("trace"); v != "abc" {
		t.Fatal("caller metadata key was lost in the merge")
	}
	if v, _ := merged.Str("call_type"); v != VibeCallType {
		t.Fatalf("routing key not added: %q", v)
	}
}

// A client cannot strip routing by sending an empty or non-string call_type:
// that would silently push the account back onto the Studio allowance.
func TestStampMetadataRepairsAnEmptyRoutingKey(t *testing.T) {
	body := jsonx.NewObj()
	own := jsonx.NewObj()
	own.Set("call_type", "  ")
	body.Set(MetadataKey, own)
	StampMetadata(body, "s3", "m3")
	merged, _ := body.Obj(MetadataKey)
	if v, _ := merged.Str("call_type"); v != VibeCallType {
		t.Fatalf("call_type = %q, want %q", v, VibeCallType)
	}
}

// Sanitising must not eat the block: metadata is a documented passthrough on
// this channel, and dropping it would change which allowance pays.
func TestNormalizeBodyKeepsMetadata(t *testing.T) {
	payload := jsonx.NewObj()
	payload.Set("model", "mistral-large-4")
	msgs := []any{map[string]any{"role": "user", "content": "hi"}}
	payload.Set("messages", msgs)
	StampMetadata(payload, "s4", "m4")

	out := NormalizeBody(payload, "mistral-large-4")
	if out == nil {
		t.Fatal("nil body")
	}
	if !HasRoutingMetadata(out) {
		t.Fatal("NormalizeBody dropped the routing metadata")
	}
}

// HasRoutingMetadata is the diagnostic the panel and tests read; an empty block
// must not claim routing.
func TestHasRoutingMetadataRejectsEmpty(t *testing.T) {
	body := jsonx.NewObj()
	if HasRoutingMetadata(body) {
		t.Fatal("a body without metadata cannot claim routing")
	}
	body.Set(MetadataKey, jsonx.NewObj())
	if HasRoutingMetadata(body) {
		t.Fatal("an empty metadata block cannot claim routing")
	}
}
