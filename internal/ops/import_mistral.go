package ops

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"wb2api/internal/realm"
	"wb2api/internal/upstream/mistral"
)

// A mistral account is one API key, not a JWT identity: there is no subject
// claim to derive a uid from and no e-mail the key itself reports. The uid is
// therefore derived from the key's SHA-256 prefix ("ms-" + 16 hex), which is
// stable across re-imports (so a re-import replaces instead of duplicating) and
// never reveals the key.
//
// Accepted row shapes:
//
//	flat            {"realm":"mistral","accessToken":"mstrl_...","scope":"vibe"}
//	provider block  {"realm":"mistral","mistral":{"apiKey":"...","account":"a@b"}}
//	panel export    {"uid":"ms-1a2b...","realm":"mistral","mistral":{...}}
//	key only        {"apiKey":"mstrl_..."}                      (realm forced)
func isMistralRow(row Row) bool {
	if strings.EqualFold(str(row["realm"]), realm.Mistral) || strings.EqualFold(str(row["provider"]), realm.Mistral) {
		return true
	}
	if asRow(row[mistral.ExtraKey]) != nil || asRow(asRow(row["extra"])[mistral.ExtraKey]) != nil {
		return true
	}
	return mistral.LooksLikeKey(str(firstStr(row["apiKey"], row["api_key"])))
}

func normaliseMistralRow(row Row) (Row, error) {
	extra := asRow(row["extra"])
	fields := maps.Clone(asRow(row[mistral.ExtraKey]))
	if fields == nil {
		fields = maps.Clone(asRow(extra[mistral.ExtraKey]))
	}
	if fields == nil {
		fields = make(Row)
	}
	pick := func(keys ...string) string {
		for _, layer := range []Row{row, asRow(row["auth"]), fields, extra} {
			for _, key := range keys {
				if value := str(layer[key]); value != "" {
					return value
				}
			}
		}
		return ""
	}
	key := mistral.StripBearer(pick("apiKey", "api_key", "accessToken", "access_token", "key", "token"))
	if key == "" {
		return nil, fmt.Errorf("缺少 mistral API Key")
	}
	if !mistral.LooksLikeKey(key) {
		return nil, fmt.Errorf("mistral API Key 格式无效（不接受 JWT）")
	}
	uid := str(row["uid"])
	if uid == "" {
		// A panel export may carry the operator's own id; anything else is
		// derived from the key so a re-import lands on the same record.
		sum := sha256.Sum256([]byte(key))
		uid = "ms-" + hex.EncodeToString(sum[:8])
	}
	if strings.Trim(uidClean.ReplaceAllString(uid, "_"), "_ ") != uid {
		return nil, fmt.Errorf("invalid mistral account UID")
	}
	out := maps.Clone(row)
	for k, v := range extra {
		if _, exists := out[k]; !exists {
			out[k] = v
		}
	}
	// The scope decides which budget this key spends from. An explicit value
	// wins; otherwise the face value decides, exactly like the upstream plugin.
	scope := mistral.ScopeName(pick("scope", "kind"))
	face := pick("faceUsd", "face_usd", "face")
	faceValue := 0.0
	if face != "" {
		if f, err := strconv.ParseFloat(face, 64); err == nil && f >= 0 {
			faceValue = f
		}
	}
	if scope == "" {
		if faceValue >= 100 {
			scope = mistral.ScopeVibe
		} else {
			scope = mistral.ScopeStudio
		}
	}
	if faceValue <= 0 {
		faceValue = float64(mistral.DefaultFaceStudio)
		if scope == mistral.ScopeVibe {
			faceValue = float64(mistral.DefaultFaceVibe)
		}
	}
	face = strconv.FormatFloat(faceValue, 'f', -1, 64)
	for _, k := range []string{"account", "email", "memo", "note"} {
		if v := pick(k); v != "" {
			fields[k] = v
		}
	}
	fields["scope"] = scope
	fields["faceUsd"] = face
	fields["apiKey"] = key
	for _, k := range []string{"key", "token", "access_token", "accessToken", "api_key"} {
		delete(out, k)
		delete(fields, k)
	}
	delete(out, "extra")
	delete(out, "auth")
	out["uid"], out["realm"], out["platform"], out["accessToken"] = uid, realm.Mistral, realm.Mistral, key
	out["refreshToken"] = ""
	// An API key has no expiry; 0 means "never refresh".
	out["expiresAt"] = 0
	if str(out["source"]) == "" {
		out["source"] = "mistral-import"
	}
	out[mistral.ExtraKey] = fields
	return out, nil
}
