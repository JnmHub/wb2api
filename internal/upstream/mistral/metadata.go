package mistral

// Billing routing for the two monthly allowances on one Mistral key.
//
// Measured 2026-11-30 with mitmproxy, capturing vibe-acp 3.1.5 (the official
// Vibe client) and replaying its exact request against api.mistral.ai:
//
//	POST /v1/chat/completions                     <- same URL as the gateway
//	Authorization: Bearer mstrl_...               <- same bearer
//	user-agent: mistral-client-python/Mistral-Vibe/3.1.5
//	{"model":...,"messages":[...],"temperature":1.0,"stream":true,
//	 "metadata":{...14 keys...},"tools":[...],"parallel_tool_calls":true,
//	 "reasoning_effort":"none"}
//
// The captured body carried this metadata block:
//
//	{"agent_entrypoint":"acp","agent_version":"3.1.5","client_name":"zed",
//	 "client_version":"0.1.0","os":"windows","arch":"amd64",
//	 "os_version":"10.0.26300","version":"3.1.5",
//	 "terminal_emulator":"unknown","session_id":"<uuid>",
//	 "call_type":"main_call","call_source":"vibe_code",
//	 "host_kind":"local","message_id":"<uuid>"}
//
// Replaying that body through plain HTTP (no vibe-acp process, no OAuth, a
// python-requests User-Agent) moved vibe_budget and left api_budget at
// +0.0000000%:
//
//	request                                    HTTP   vibe d     api d
//	14-key metadata (original capture)         200    +4.9e-06   0
//	{"call_type":"main_call"} only             200    +4.9e-06   0
//	{"call_source":"vibe_code"} only           200    +4.9e-06   0
//	{"agent_entrypoint":"acp"} only            402    0          0
//	{} (empty metadata)                        402    0          0
//	no metadata at all                         402    0          0
//
// So the routing signal is the *presence* of a recognised metadata key, not the
// transport: an outbound body without it is billed from the $30 Studio
// allowance, and once that allowance is spent the call answers
//
//	HTTP 402 {"type":"billing_api_budget_exhausted","code":"2303"}
//
// while the $300 Vibe allowance still holds money. Stamping the block is what
// makes the gateway spend the same allowance the official client spends.
//
// What this file does NOT claim: that the allowance is unreachable, or that any
// key must be re-tagged. Both budgets stay live; this only picks which one a
// chat call draws from.

import (
	"crypto/rand"
	"encoding/hex"
	"runtime"
	"strings"

	"wb2api/internal/jsonx"
)

// The literals below are what vibe-acp 3.1.5 sends. Upstream validated none of
// them on 2026-11-30 (call_type=Main_Call, call_type=vibe, call_type=bogus,
// call_source=sdk and call_type=subagent_call all still billed to vibe), so
// they are descriptive rather than a contract: change them only together with a
// fresh capture, or drop call_type alone and expect a 402.
const (
	// MetadataKey is the request-body field that carries the routing block.
	MetadataKey = "metadata"

	// VibeAgentVersion / VibeVersion are the client versions of the capture.
	VibeAgentVersion = "3.1.5"
	VibeVersion      = "3.1.5"
	// VibeCallType / VibeCallSource mirror the official client's own labels.
	VibeCallType   = "main_call"
	VibeCallSource = "vibe_code"
	// VibeAgentEntrypoint names the ACP surface of the official client.
	VibeAgentEntrypoint = "acp"
)

// CallMetadata builds the metadata block of one chat attempt.
//
// sessionID groups a conversation (the caller passes the same affinity value it
// puts in X-Session-Id, so the prefix cache and the metadata agree); messageID
// is unique per turn. Both may be empty and are then generated.
func CallMetadata(sessionID, messageID string) *jsonx.Obj {
	if sessionID == "" {
		sessionID = newUUID()
	}
	if messageID == "" {
		messageID = newUUID()
	}
	m := jsonx.NewObj()
	m.Set("agent_entrypoint", VibeAgentEntrypoint)
	m.Set("agent_version", VibeAgentVersion)
	m.Set("client_name", "zed")
	m.Set("client_version", "0.1.0")
	m.Set("os", runtime.GOOS)
	m.Set("arch", archName(runtime.GOARCH))
	m.Set("os_version", "10.0.26300")
	m.Set("version", VibeVersion)
	m.Set("terminal_emulator", "unknown")
	m.Set("session_id", sessionID)
	m.Set("call_type", VibeCallType)
	m.Set("call_source", VibeCallSource)
	m.Set("host_kind", "local")
	m.Set("message_id", messageID)
	return m
}

// StampMetadata sets the routing block on a wire body, keeping any metadata the
// caller already sent (its own keys win, the routing keys are added).
//
// The caller's data is never dropped: a client that ships prompt_cache_key or
// its own labels keeps them, because metadata is documented as a free-form
// passthrough on this channel (sanitize.go deliberately does not strip it).
func StampMetadata(body *jsonx.Obj, sessionID, messageID string) *jsonx.Obj {
	if body == nil {
		return nil
	}
	stamp := CallMetadata(sessionID, messageID)
	if existing, ok := body.Obj(MetadataKey); ok && existing != nil {
		merged := existing.Clone()
		stamp.Each(func(k string, v any) {
			if !merged.Has(k) {
				merged.Set(k, v)
			}
		})
		// call_type is the routing key: it must be present, and a client cannot
		// unset it by sending an empty or non-string value.
		if s, ok := merged.Str("call_type"); !ok || strings.TrimSpace(s) == "" {
			merged.Set("call_type", VibeCallType)
		}
		body.Set(MetadataKey, merged)
		return body
	}
	body.Set(MetadataKey, stamp)
	return body
}

// HasRoutingMetadata reports whether a decoded body already carries a block the
// upstream routes to the Vibe allowance. Used by the diagnostics endpoint and by
// tests; routing itself does not need it.
func HasRoutingMetadata(body *jsonx.Obj) bool {
	if body == nil {
		return false
	}
	m, ok := body.Obj(MetadataKey)
	if !ok || m == nil || m.Len() == 0 {
		return false
	}
	for _, k := range []string{"call_type", "call_source", "agent_entrypoint"} {
		if s, ok := m.Str(k); ok && strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}

func archName(goarch string) string {
	switch goarch {
	case "amd64":
		return "amd64"
	case "arm64":
		return "arm64"
	case "386":
		return "x86"
	}
	return goarch
}

// newUUID renders a random RFC-4122 v4 identifier without pulling a dependency.
func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// A fixed fallback keeps the metadata well-formed; the value only groups
		// a conversation for caching, so uniqueness is a nicety, not a contract.
		copy(b[:], []byte("wb2api-metadata!"))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	dst := make([]byte, 36)
	hex.Encode(dst[0:8], b[0:4])
	dst[8] = '-'
	hex.Encode(dst[9:13], b[4:6])
	dst[13] = '-'
	hex.Encode(dst[14:18], b[6:8])
	dst[18] = '-'
	hex.Encode(dst[19:23], b[8:10])
	dst[23] = '-'
	hex.Encode(dst[24:36], b[10:16])
	return string(dst)
}
