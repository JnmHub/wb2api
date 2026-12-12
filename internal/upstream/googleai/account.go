package googleai

import (
	"maps"
	"strings"

	"wb2api/internal/store/accounts"
)

const extraKey = "google_ai_plan"

// Credential holds the OAuth tokens and RFC 9449 DPoP binding for one Google
// AI Ultra plan account.
type Credential struct {
	Sub          string
	Email        string
	AccessToken  string
	RefreshToken string
	ExpiresAt    int64
	DPoPKey      DPoPKey
	DPoPNonce    string
}

// CredentialOf extracts the Google AI Ultra plan credential from rec.
func CredentialOf(rec *accounts.Record) Credential {
	if rec == nil {
		return Credential{}
	}
	c := Credential{
		AccessToken:  strings.TrimSpace(rec.AccessToken),
		RefreshToken: strings.TrimSpace(rec.RefreshToken),
		ExpiresAt:    rec.ExpiresAt,
	}
	raw, _ := rec.Extra[extraKey].(map[string]any)
	if raw == nil {
		return c
	}
	c.Sub = strField(raw["sub"])
	c.Email = strField(raw["email"])
	c.DPoPNonce = strField(raw["dpop_nonce"])
	if km, ok := raw["dpop_key"].(map[string]any); ok {
		c.DPoPKey = DPoPKey{
			Kty: strField(km["kty"]),
			Crv: strField(km["crv"]),
			X:   strField(km["x"]),
			Y:   strField(km["y"]),
			D:   strField(km["d"]),
		}
	}
	return c
}

// ApplyCredential returns a shallow-cloned record updated with c's tokens and
// DPoP metadata, preserving all unrelated fields.
func ApplyCredential(rec *accounts.Record, c Credential) *accounts.Record {
	next := &accounts.Record{}
	if rec != nil {
		*next = *rec
	}
	if c.AccessToken != "" {
		next.AccessToken = c.AccessToken
	}
	if c.RefreshToken != "" {
		next.RefreshToken = c.RefreshToken
	}
	if c.ExpiresAt > 0 {
		next.ExpiresAt = c.ExpiresAt
	}
	if c.Email != "" && strings.TrimSpace(next.Nickname) == "" {
		next.Nickname = c.Email
	}
	extra := map[string]any{}
	if rec != nil && rec.Extra != nil {
		maps.Copy(extra, rec.Extra)
	}
	meta := map[string]any{}
	if prev, ok := extra[extraKey].(map[string]any); ok {
		maps.Copy(meta, prev)
	}
	if c.Sub != "" {
		meta["sub"] = c.Sub
	}
	if c.Email != "" {
		meta["email"] = c.Email
	}
	if c.DPoPKey.Valid() {
		meta["dpop_key"] = map[string]any{
			"kty": c.DPoPKey.Kty,
			"crv": c.DPoPKey.Crv,
			"x":   c.DPoPKey.X,
			"y":   c.DPoPKey.Y,
			"d":   c.DPoPKey.D,
		}
	}
	if c.DPoPNonce != "" {
		meta["dpop_nonce"] = c.DPoPNonce
	}
	extra[extraKey] = meta
	next.Extra = extra
	return next
}

// UIDForSub builds a stable, channel-scoped UID from Google's OIDC subject.
func UIDForSub(sub string) string {
	return "gaip-" + strings.TrimSpace(sub)
}

func strField(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}
