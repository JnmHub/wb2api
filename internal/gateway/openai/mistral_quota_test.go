package openai

import (
	"testing"
	"time"

	"wb2api/internal/jsonx"
	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
)

func TestClassQuotaDoesNotRejectKey(t *testing.T) {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	rec := mistral.AdoptKey(&accounts.Record{UID: "ms-q1", Realm: realm.Mistral, Enabled: true, Weight: 1},
		"mstrl_quota_test_key_123456", mistral.ScopeStudio, 30)
	// Simulate both wallets already empty (vibe=0, api hitting 402 now).
	rec = mistral.MarkWalletExhausted(rec, mistral.ScopeVibe, now)
	p := pool.New([]*accounts.Record{rec})
	acc := p.Get("ms-q1")
	var persisted *accounts.Record
	h := &Handler{
		Pool: p,
		Persist: func(r *accounts.Record) error {
			persisted = r
			return nil
		},
	}
	q := &request{realm: realm.Mistral, model: "mistral-large-4"}
	body := []byte(`{"type":"billing_api_budget_exhausted","code":"2303","message":"API budget exhausted."}`)

	res, handled := h.classifyMistral(q, acc, 402, body, rec, now)
	if !handled || res.kind != retry {
		t.Fatalf("classifyMistral = (%v, %v), want (retry, true)", res.kind, handled)
	}
	live := acc.Record()
	if got := mistral.RejectedReason(live); got != "" {
		t.Fatalf("rejectedReason = %q, want empty (402 must never permanently reject key)", got)
	}
	if persisted != nil && mistral.RejectedReason(persisted) != "" {
		t.Fatalf("persisted rejectedReason = %q, want empty", mistral.RejectedReason(persisted))
	}
	wantUntil := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if acc.Ready("mistral-large-4", now.Add(time.Minute)) {
		t.Fatal("account should be cooled after both wallets exhausted")
	}
	if until := acc.BalanceCooledUntil(); !until.Equal(wantUntil) {
		t.Fatalf("balance cooldown until = %v, want %v", until, wantUntil)
	}
}

func TestSingleKey402AutoSwitchesBetweenVibeAndStudio(t *testing.T) {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	rec := mistral.AdoptKey(&accounts.Record{UID: "ms-dual", Realm: realm.Mistral, Enabled: true, Weight: 1},
		"mstrl_dual_test_key_1234567", mistral.ScopeVibe, 300)
	p := pool.New([]*accounts.Record{rec})
	acc := p.Get("ms-dual")
	h := &Handler{
		Pool:    p,
		Persist: func(*accounts.Record) error { return nil },
	}
	q := &request{realm: realm.Mistral, model: "mistral-large-4"}

	// 1. Vibe hits 402 -> same key switches to studio and returns retrySame.
	vibe402 := []byte(`{"type":"billing_vibe_budget_exhausted","message":"Vibe budget exhausted."}`)
	res1, handled1 := h.classifyMistral(q, acc, 402, vibe402, acc.Record(), now)
	if !handled1 || res1.kind != retrySame {
		t.Fatalf("first 402 = (%v, %v), want (retrySame, true)", res1.kind, handled1)
	}
	if got := mistral.ScopeOfRecord(acc.Record()); got != mistral.ScopeStudio {
		t.Fatalf("scope after vibe 402 = %q, want studio", got)
	}
	if got := mistral.RejectedReason(acc.Record()); got != "" {
		t.Fatalf("rejectedReason after first 402 = %q, want empty", got)
	}
	vibeW, apiW := mistral.DualWalletState(acc.Record())
	if vibeW.LeftUSD != 0 {
		t.Fatalf("vibe left = %v, want 0", vibeW.LeftUSD)
	}
	if apiW.LeftUSD != 30 {
		t.Fatalf("api left = %v, want 30", apiW.LeftUSD)
	}

	// 2. Studio also hits 402 in the same request -> cools to next month, still no rejectedReason.
	api402 := []byte(`{"type":"billing_api_budget_exhausted","message":"API budget exhausted."}`)
	res2, handled2 := h.classifyMistral(q, acc, 402, api402, acc.Record(), now)
	if !handled2 || res2.kind != retry {
		t.Fatalf("second 402 = (%v, %v), want (retry, true)", res2.kind, handled2)
	}
	if got := mistral.RejectedReason(acc.Record()); got != "" {
		t.Fatalf("rejectedReason after both 402 = %q, want empty", got)
	}
	wantUntil := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if until := acc.BalanceCooledUntil(); !until.Equal(wantUntil) {
		t.Fatalf("cooldown until = %v, want %v", until, wantUntil)
	}
}

func TestMistralOutboundMetadataFollowsActiveScopeWithoutMutatingPayload(t *testing.T) {
	payload, err := jsonx.UnmarshalObj([]byte(`{"model":"mistral-large-4","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	vibeRec := mistral.AdoptKey(&accounts.Record{UID: "ms-m1", Realm: realm.Mistral, Enabled: true},
		"mstrl_meta_test_key_1234567", mistral.ScopeVibe, 300)
	studioRec := mistral.SwitchScope(vibeRec, mistral.ScopeStudio)
	h := &Handler{}
	q := &request{realm: realm.Mistral, model: "mistral-large-4", payload: payload, sessionKey: "sess-1", turnID: "turn-1"}

	outVibe := h.buildOutbound(q, vibeRec, "req-vibe")
	if outVibe.err != nil {
		t.Fatalf("vibe outbound err: %v", outVibe.err)
	}
	vibeObj, err := jsonx.UnmarshalObj(outVibe.body)
	if err != nil {
		t.Fatal(err)
	}
	if !mistral.HasRoutingMetadata(vibeObj) {
		t.Fatalf("vibe outbound missing routing metadata: %s", outVibe.body)
	}
	// Original q.payload must remain untouched.
	if payload.Has("metadata") {
		t.Fatal("vibe outbound mutated q.payload with metadata")
	}

	outStudio := h.buildOutbound(q, studioRec, "req-studio")
	if outStudio.err != nil {
		t.Fatalf("studio outbound err: %v", outStudio.err)
	}
	studioObj, err := jsonx.UnmarshalObj(outStudio.body)
	if err != nil {
		t.Fatal(err)
	}
	if mistral.HasRoutingMetadata(studioObj) {
		t.Fatalf("studio outbound must not stamp vibe routing metadata: %s", outStudio.body)
	}
}
