package googleai

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestCodeFromInputRequiresCallbackState(t *testing.T) {
	t.Setenv("WB_GOOGLE_AI_PLAN_CLIENT_ID", "test-client")
	t.Setenv("WB_GOOGLE_AI_PLAN_CLIENT_SECRET", "test-only")
	for _, raw := range []string{
		"http://127.0.0.1/oauth2callback?code=abc",
		"code=abc",
	} {
		if _, err := CodeFromInput(raw, "expected"); err == nil {
			t.Fatalf("CodeFromInput(%q) accepted callback without state", raw)
		}
	}
	got, err := CodeFromInput("http://127.0.0.1/oauth2callback?code=abc&state=expected", "expected")
	if err != nil || got != "abc" {
		t.Fatalf("CodeFromInput() = %q, %v; want abc, nil", got, err)
	}
}

func TestOpenCodeRequestFingerprint(t *testing.T) {
	h := ChatHeaders("access-token")
	for name, want := range map[string]string{
		"Authorization":   "Bearer access-token",
		"Content-Type":    "application/json",
		"Accept":          "text/event-stream",
		"Accept-Encoding": "gzip, deflate, br, zstd",
		"User-Agent":      "opencode/2.5.1",
	} {
		if got, ok := h.Get(name); !ok || got != want {
			t.Errorf("header %s = %q (present %t), want %q", name, got, ok, want)
		}
	}
	if _, ok := h.Get("x-goog-api-key"); ok {
		t.Fatal("Google plan request must authenticate with Bearer, not x-goog-api-key")
	}
	if got := OAuthUserAgent(); got != "Bun/1.4.4" {
		t.Fatalf("OAuth User-Agent = %q, want Bun/1.4.4", got)
	}
	if InteractionsPath != "/interactions:createPerUserQuota" {
		t.Fatalf("InteractionsPath = %q", InteractionsPath)
	}
}

func TestMissingOAuthConfiguration(t *testing.T) {
	t.Setenv("WB_GOOGLE_AI_PLAN_CLIENT_ID", "test-client")
	t.Setenv("WB_GOOGLE_AI_PLAN_CLIENT_SECRET", "")
	if _, err := NewSession(52917, false); err == nil {
		t.Fatal("login accepted missing client secret")
	}
	t.Setenv("WB_GOOGLE_AI_PLAN_CLIENT_SECRET", "test-only")
	t.Setenv("WB_GOOGLE_AI_PLAN_CLIENT_ID", "")
	if _, err := NewSession(52917, false); err == nil {
		t.Fatal("login accepted missing client ID")
	}
}

func TestAuthorizeURLAndDPoPFingerprint(t *testing.T) {
	t.Setenv("WB_GOOGLE_AI_PLAN_CLIENT_ID", "test-client")
	t.Setenv("WB_GOOGLE_AI_PLAN_CLIENT_SECRET", "test-only")
	session, err := NewSession(52917, false)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(session.AuthorizeURL())
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	want := map[string]string{
		"client_id":             "test-client",
		"redirect_uri":          "http://127.0.0.1:52917/oauth2callback",
		"response_type":         "code",
		"scope":                 Scope,
		"access_type":           "offline",
		"code_challenge":        session.Challenge,
		"code_challenge_method": "S256",
		"state":                 session.State,
		"nonce":                 session.Nonce,
	}
	if parsed.Scheme != "https" || parsed.Host != "accounts.google.com" || parsed.Path != "/o/oauth2/v2/auth" {
		t.Fatalf("authorization endpoint = %s", parsed)
	}
	for key, value := range want {
		if query.Get(key) != value {
			t.Errorf("authorization parameter %s = %q, want %q", key, query.Get(key), value)
		}
	}
	if len(query) != len(want) {
		t.Fatalf("authorization parameters = %v, want exactly %d fields", query, len(want))
	}

	proof, err := SignDPoP(session.Key, "https://oauth2.googleapis.com/token?ignored=yes", "code-hash", "server-nonce", 1_800_000_000)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(proof, ".")
	if len(parts) != 3 {
		t.Fatalf("DPoP proof has %d JWT sections", len(parts))
	}
	var header map[string]any
	var claims map[string]any
	headerBytes, _ := base64.RawURLEncoding.DecodeString(parts[0])
	claimsBytes, _ := base64.RawURLEncoding.DecodeString(parts[1])
	_ = json.Unmarshal(headerBytes, &header)
	_ = json.Unmarshal(claimsBytes, &claims)
	if header["typ"] != "dpop+jwt" || header["alg"] != "ES256" {
		t.Fatalf("DPoP JOSE header = %#v", header)
	}
	jwk, ok := header["jwk"].(map[string]any)
	if !ok || jwk["d"] != nil || jwk["kty"] != "EC" || jwk["crv"] != "P-256" {
		t.Fatalf("DPoP public JWK = %#v", header["jwk"])
	}
	if claims["jti"] != "code-hash" || claims["htm"] != "POST" || claims["htu"] != TokenURL || claims["nonce"] != "server-nonce" {
		t.Fatalf("DPoP claims = %#v", claims)
	}
	if _, ok := claims["iat"].(float64); !ok {
		t.Fatalf("DPoP iat has type %T", claims["iat"])
	}
	if !verifyDPoPSignature(t, parts, session.Key) {
		t.Fatal("DPoP signature did not verify")
	}
}

func verifyDPoPSignature(t *testing.T, parts []string, key DPoPKey) bool {
	t.Helper()
	x, _ := base64.RawURLEncoding.DecodeString(key.X)
	y, _ := base64.RawURLEncoding.DecodeString(key.Y)
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(signature) != 64 {
		return false
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	return ecdsa.Verify(&ecdsa.PublicKey{
		Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y),
	}, digest[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:]))
}

func TestVerifyIDTokenChecksSignature(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	encodeInt := func(v int) string {
		b := big.NewInt(int64(v)).Bytes()
		return base64.RawURLEncoding.EncodeToString(b)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{
			"kid": "test-key", "kty": "RSA", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(privateKey.N.Bytes()), "e": encodeInt(privateKey.E),
		}}})
	}))
	defer server.Close()
	originalURL := "https://www.googleapis.com/oauth2/v3/certs"
	client := server.Client()
	client.Transport = rewriteURLTransport{base: client.Transport, from: originalURL, to: server.URL}

	header, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "test-key"})
	claims, _ := json.Marshal(idTokenClaims{Iss: "https://accounts.google.com", Aud: "test-client", Exp: time.Now().Add(time.Hour).Unix(), Sub: "subject"})
	unsigned := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, privateKey, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	valid := unsigned + "." + base64.RawURLEncoding.EncodeToString(signature)
	if _, err := verifyIDToken(context.Background(), client, valid); err != nil {
		t.Fatalf("verifyIDToken(valid) failed: %v", err)
	}
	tampered := strings.Replace(valid, "subject", "attacker", 1)
	if tampered == valid {
		// The claim is base64 encoded; changing its signature is sufficient to
		// verify that altered signed bytes are rejected.
		tampered = unsigned + "." + base64.RawURLEncoding.EncodeToString(make([]byte, len(signature)))
	}
	if _, err := verifyIDToken(context.Background(), client, tampered); err == nil {
		t.Fatal("verifyIDToken() accepted an invalid signature")
	}
}

type rewriteURLTransport struct {
	base http.RoundTripper
	from string
	to   string
}

func (r rewriteURLTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if strings.HasPrefix(clone.URL.String(), r.from) {
		clone.URL.Scheme = "http"
		clone.URL.Host = strings.TrimPrefix(r.to, "http://")
	}
	return r.base.RoundTrip(clone)
}
