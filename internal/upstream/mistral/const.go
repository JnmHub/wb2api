// Package mistral implements the Mistral (mistral.ai) upstream: a plain
// OpenAI-compatible chat endpoint plus the two billing reads the platform
// exposes to an API key.
//
// Two credential families live here, because they are billed from two separate
// budgets on the same account:
//
//	Vibe    - the $300/month Vibe allowance, spent by Mistral's own products
//	          (vibe-acp / the IDE clients). The Vibe CLI's own system prompt is
//	          what makes a call count as a product call.
//	Studio  - the $30/month ordinary API allowance, spent by anything else.
//
// From 2026-12-01 UTC a third-party client (this gateway) is billed from Studio
// even when it presents a Vibe key, so the channel keeps both kinds in one pool
// and lets the operator choose which one a request may spend
// (see internal/pool/mistral.go and docs/MISTRAL_CHANNEL.md).
//
// Credentials are opaque API keys (\"mstrl_...\"), not JWTs: there is no token
// refresh, no expiry and no per-account identity upstream. The only exact
// budget signal an API key gets is HTTP 402; everything else is a local
// estimate priced from a per-million-token table.
package mistral

import (
	"os"
	"strings"
	"time"

	"wb2api/internal/realm"
)

const (
	// ChatPath is the chat endpoint, relative to LlmBase().
	ChatPath = "/v1/chat/completions"
	// ResponsesPath is the Responses API endpoint (used by the direct route of
	// the upstream plugin; the gateway speaks chat to this channel).
	ResponsesPath = "/v1/responses"
	// ModelsPath lists the model catalogue for the key.
	ModelsPath = "/v1/models"
	// BudgetPath reports real-time Vibe & API monthly budget usage (mistral-vibe official API).
	BudgetPath = "/v1/billing/budget"
	// SubscriptionPath reports the plan of a Studio key.
	SubscriptionPath = "/v1/billing/subscription"
	// UsagePath reports month-to-date spend (only routed on some deployments).
	UsagePath = "/v1/billing/usage"
	// BalancePath reports the wallet balance on deployments that route it.
	BalancePath = "/v1/billing/balance"

	// ExtraKey is the accounts.Record.Extra key holding the mistral metadata.
	ExtraKey = "mistral"

	// KeyVibe / KeyStudio are the scope names the panel and the store use.
	KeyVibe   = "vibe"
	KeyStudio = "studio"

	// ProbeModel is the model the panel's "test account" button sends when the
	// operator leaves the field empty: the cheap, always-listed chat model.
	ProbeModel = "mistral-small-latest"

	// DefaultFaceVibe is the monthly Vibe allowance in USD.
	DefaultFaceVibe = 300
	// DefaultFaceStudio is the monthly ordinary API allowance in USD.
	DefaultFaceStudio = 30
	// DirectAPICutoffMS is when third-party Vibe-key traffic starts counting
	// against the $30 Studio pool instead of the $300 Vibe pool.
	DirectAPICutoff = "2026-12-01T00:00:00Z"

	// CachedDiscount is what a cached prompt token costs relative to a fresh
	// one (Mistral bills about a tenth). Costing cache hits at the input rate
	// inflates a cache-heavy session by an order of magnitude.
	CachedDiscount = 0.1
	// CNYPerUSD is the fallback rate the upstream plugin uses when no live
	// exchange rate is available.
	CNYPerUSD = 6.79
)

// DirectAPIStart is the parsed DirectAPICutoff.
func DirectAPIStart() time.Time {
	t, err := time.Parse(time.RFC3339, DirectAPICutoff)
	if err != nil {
		return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	}
	return t
}

// Scopes a key may spend from.
const (
	ScopeVibe   = "vibe"
	ScopeStudio = "studio"
)

// ScopeName normalises a stored/bound scope. Anything unknown means \"no
// restriction\", which is the pre-cutoff behaviour.
func ScopeName(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case ScopeVibe, "vibe300":
		return ScopeVibe
	case ScopeStudio, "api", "api30":
		return ScopeStudio
	}
	return ""
}

// DefaultBase is the public API root; WB_MISTRAL_BASE overrides it so an
// operator can point an account at a proxy or a staging host.
const defaultBase = "https://api.mistral.ai"

// LlmBase is the chat/billing root.
func LlmBase() string {
	raw := strings.TrimSpace(os.Getenv("WB_MISTRAL_BASE"))
	if raw == "" {
		return defaultBase
	}
	return strings.TrimRight(raw, "/")
}

// InflightFor narrows a global per-account concurrency limit with the
// channel's own ceiling. Mistral takes several parallel chats per key; the
// ceiling exists so one key is not hammered into a 429 storm.
func InflightFor(global int) int {
	const ch = DefaultInflight
	if ch <= 0 {
		return global
	}
	if global <= 0 || ch < global {
		return ch
	}
	return global
}

// DefaultInflight is how many turns one key may run at once.
const DefaultInflight = 100

// Base returns the upstream root for a record's channel (they are all mistral).
func Base() string { return LlmBase() }

// IsChannel reports whether r is the mistral channel.
func IsChannel(r string) bool { return realm.IsMistral(r) }
