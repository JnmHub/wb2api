// Package googleai implements Google AI Ultra plan OAuth (PKCE + RFC 9449 DPoP)
// and the Google Interactions per-user-quota wire protocol.
package googleai

import (
	"errors"
	"os"
	"strings"
	"time"

	"wb2api/internal/upstream/identity"
)

const (
	AuthURL   = "https://accounts.google.com/o/oauth2/v2/auth"
	TokenURL  = "https://oauth2.googleapis.com/token"
	RevokeURL = "https://oauth2.googleapis.com/revoke"

	QuotaScope   = "https://www.googleapis.com/auth/generative-language.peruserquota"
	Scope        = "openid email profile " + QuotaScope
	CallbackPath = "/oauth2callback"

	DefaultBaseURL   = "https://generativelanguage.googleapis.com/v1beta"
	InteractionsPath = "/interactions:createPerUserQuota"

	DefaultOpenCodeVersion = "2.5.1"
	DefaultBunVersion      = "1.4.4"
	ProbeModel             = "gemini-3.5-flash-lite"
	DefaultModel           = "gemini-4-hydrogen"
	StreamTimeout          = time.Hour

	// Used when replaying OpenAI tool calls without a Gemini thought signature.
	SkipThoughtSignatureValidator = "skip_thought_signature_validator"
)

func clientID() string     { return strings.TrimSpace(os.Getenv("WB_GOOGLE_AI_PLAN_CLIENT_ID")) }
func clientSecret() string { return strings.TrimSpace(os.Getenv("WB_GOOGLE_AI_PLAN_CLIENT_SECRET")) }

func checkOAuthConfig() error {
	if clientID() == "" || clientSecret() == "" {
		return errors.New("Google AI Ultra requires WB_GOOGLE_AI_PLAN_CLIENT_ID and WB_GOOGLE_AI_PLAN_CLIENT_SECRET")
	}
	return nil
}

// ModelInfo describes one model exposed by the Google AI Ultra plan endpoint.
type ModelInfo struct {
	ID          string
	DisplayName string
}

// ReleaseModels lists the per-user-quota models in OpenCode's display order.
var ReleaseModels = []ModelInfo{
	{ID: "gemini-4-hydrogen", DisplayName: "Gemini 4 Hydrogen"},
	{ID: "gemini-4-neon", DisplayName: "Gemini 4 Neon"},
	{ID: "gemini-4-carbon", DisplayName: "Gemini 4 Carbon"},
	{ID: "gemini-3.5-flash-lite", DisplayName: "Gemini 3.5 Flash-Lite"},
	{ID: "gemini-flash-lite-latest", DisplayName: "Gemini Flash-Lite Latest"},
}

var releaseModelIndex = func() map[string]ModelInfo {
	m := make(map[string]ModelInfo, len(ReleaseModels))
	for _, info := range ReleaseModels {
		m[strings.ToLower(info.ID)] = info
	}
	return m
}()

func UserAgent() string      { return "opencode/" + DefaultOpenCodeVersion }
func OAuthUserAgent() string { return "Bun/" + DefaultBunVersion }

func AllowsModel(model string) bool {
	_, ok := releaseModelIndex[strings.ToLower(strings.TrimSpace(model))]
	return ok
}

func CanonicalModel(model string) string {
	norm := strings.ToLower(strings.TrimSpace(model))
	if info, ok := releaseModelIndex[norm]; ok {
		return info.ID
	}
	return strings.TrimSpace(model)
}

// ChatHeaders uses bearer authentication rather than an API key.
func ChatHeaders(accessToken string) identity.Headers {
	h := identity.Headers{}
	if tok := strings.TrimSpace(accessToken); tok != "" {
		h.Set("Authorization", "Bearer "+tok)
	}
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "text/event-stream")
	h.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	h.Set("User-Agent", UserAgent())
	return h
}
