package googleai

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// ErrNeedsLogin signals that Google permanently rejected the refresh token or
// DPoP binding and the operator must sign in again.
var ErrNeedsLogin = errors.New("Google AI Ultra sign-in expired; sign in again")

// ErrMissingRefreshToken signals that Google did not return a refresh_token
// (so the next attempt must pass prompt=consent).
var ErrMissingRefreshToken = errors.New("Google didn't return a refresh token; sign in again to approve access")

// Session holds the per-attempt PKCE, OIDC nonce and DPoP device key for one
// browser sign-in.
type Session struct {
	Port        int
	RedirectURI string
	State       string
	Nonce       string
	Verifier    string
	Challenge   string
	Key         DPoPKey
	Reconsent   bool
}

// NewSession generates a fresh OAuth + PKCE + DPoP login session bound to
// http://127.0.0.1:<port>/oauth2callback.
func NewSession(port int, reconsent bool) (*Session, error) {
	if err := checkOAuthConfig(); err != nil {
		return nil, err
	}
	key, err := GenerateDPoPKey()
	if err != nil {
		return nil, err
	}
	verifier, err := randomBase64URL(32)
	if err != nil {
		return nil, err
	}
	state, err := randomBase64URL(32)
	if err != nil {
		return nil, err
	}
	nonce, err := randomBase64URL(32)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	return &Session{
		Port:        port,
		RedirectURI: fmt.Sprintf("http://127.0.0.1:%d%s", port, CallbackPath),
		State:       state,
		Nonce:       nonce,
		Verifier:    verifier,
		Challenge:   challenge,
		Key:         key,
		Reconsent:   reconsent,
	}, nil
}

// AuthorizeURL builds the Google OAuth 2.0 authorization URL matching OpenCode's
// exact parameter set.
func (s *Session) AuthorizeURL() string {
	params := []formField{
		{key: "client_id", value: clientID()},
		{key: "redirect_uri", value: s.RedirectURI},
		{key: "response_type", value: "code"},
		{key: "scope", value: Scope},
		{key: "access_type", value: "offline"},
		{key: "code_challenge", value: s.Challenge},
		{key: "code_challenge_method", value: "S256"},
		{key: "state", value: s.State},
		{key: "nonce", value: s.Nonce},
	}
	if s.Reconsent {
		params = append(params, formField{key: "prompt", value: "consent"})
	}
	return AuthURL + "?" + encodeForm(params)
}

// CodeFromInput extracts the authorization code from either a full pasted
// callback URL (http://127.0.0.1:<port>/oauth2callback?code=...&state=...) or a
// bare authorization code.
func CodeFromInput(raw, expectedState string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("missing authorization code")
	}
	if strings.Contains(raw, "://") || strings.Contains(raw, "?") || strings.Contains(raw, "code=") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("invalid callback URL: %w", err)
		}
		q := u.Query()
		if !strings.Contains(raw, "://") && !strings.Contains(raw, "?") {
			q, _ = url.ParseQuery(raw)
		}
		if errParam := strings.TrimSpace(q.Get("error")); errParam != "" {
			if errParam == "access_denied" {
				return "", errors.New("Google sign-in was cancelled")
			}
			return "", fmt.Errorf("Google sign-in failed: %s", errParam)
		}
		gotState := strings.TrimSpace(q.Get("state"))
		if expectedState != "" && (gotState == "" || gotState != expectedState) {
			return "", errors.New("OAuth state mismatch; start a fresh sign-in")
		}
		code := strings.TrimSpace(q.Get("code"))
		if code == "" {
			return "", errors.New("callback URL does not contain an authorization code")
		}
		return code, nil
	}
	return raw, nil
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	IDToken      string `json:"id_token"`
	Scope        string `json:"scope"`
}

type tokenErrorResponse struct {
	Error            any    `json:"error"`
	ErrorDescription string `json:"error_description"`
}

type idTokenClaims struct {
	Iss   string `json:"iss"`
	Aud   string `json:"aud"`
	Exp   int64  `json:"exp"`
	Sub   string `json:"sub"`
	Email string `json:"email"`
	Nonce string `json:"nonce"`
}

type tokenPostResult struct {
	status     int
	tokens     *tokenResponse
	errCode    string
	dpopNonce  string
	serverTime int64
}

// ExchangeCode redeems the single-use authorization code using PKCE + DPoP,
// verifies the OIDC id_token and peruserquota scope, and immediately runs one
// refresh check (matching OpenCode's signIn flow).
func ExchangeCode(ctx context.Context, client *http.Client, tokenURL string, sess *Session, code string, now time.Time) (Credential, error) {
	if err := checkOAuthConfig(); err != nil {
		return Credential{}, err
	}
	if sess == nil || !sess.Key.Valid() {
		return Credential{}, errors.New("invalid Google OAuth session")
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return Credential{}, errors.New("missing authorization code")
	}
	if tokenURL == "" {
		tokenURL = TokenURL
	}
	if now.IsZero() {
		now = time.Now()
	}

	// OpenCode binds the code-exchange proof jti to base64url(sha256(code)).
	codeHash := sha256.Sum256([]byte(code))
	jti := base64.RawURLEncoding.EncodeToString(codeHash[:])

	form := []formField{
		{key: "grant_type", value: "authorization_code"},
		{key: "code", value: code},
		{key: "code_verifier", value: sess.Verifier},
		{key: "redirect_uri", value: sess.RedirectURI},
	}
	res, err := postToken(ctx, client, tokenURL, form, sess.Key, jti, "", now.Unix())
	if err != nil {
		return Credential{}, err
	}
	if res.tokens == nil {
		msg := res.errCode
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", res.status)
		}
		return Credential{}, fmt.Errorf("Google sign-in failed: %s", msg)
	}
	if strings.TrimSpace(res.tokens.RefreshToken) == "" {
		return Credential{}, ErrMissingRefreshToken
	}
	if strings.TrimSpace(res.tokens.IDToken) == "" {
		return Credential{}, errors.New("Google didn't return the expected id_token; sign in again")
	}
	if !slices.Contains(strings.Fields(res.tokens.Scope), QuotaScope) {
		return Credential{}, errors.New("Google didn't grant access to your Google AI plan; sign in again and approve access")
	}
	claims, err := verifyIDToken(ctx, client, res.tokens.IDToken)
	if err != nil ||
		(claims.Iss != "https://accounts.google.com" && claims.Iss != "accounts.google.com") ||
		claims.Aud != clientID() ||
		claims.Nonce != sess.Nonce ||
		claims.Sub == "" ||
		claims.Exp < now.Unix()-60 {
		return Credential{}, errors.New("Google returned an unexpected identity; sign in again")
	}

	initial := Credential{
		Sub:          claims.Sub,
		Email:        claims.Email,
		AccessToken:  res.tokens.AccessToken,
		RefreshToken: res.tokens.RefreshToken,
		ExpiresAt:    now.Unix() + res.tokens.ExpiresIn,
		DPoPKey:      sess.Key,
		DPoPNonce:    res.dpopNonce,
	}
	// Google's guidance (mirrored from OpenCode): refresh once right away so a
	// bad device key or DPoP proof fails during sign-in instead of an hour later.
	return RefreshToken(ctx, client, tokenURL, initial, now)
}

// RefreshToken renews a Google AI Ultra plan OAuth token using its DPoP device
// key, handling both use_dpop_nonce and invalid_dpop_proof (clock skew) retries.
func RefreshToken(ctx context.Context, client *http.Client, tokenURL string, cred Credential, now time.Time) (Credential, error) {
	if err := checkOAuthConfig(); err != nil {
		return Credential{}, err
	}
	if strings.TrimSpace(cred.RefreshToken) == "" || !cred.DPoPKey.Valid() {
		return Credential{}, ErrNeedsLogin
	}
	if tokenURL == "" {
		tokenURL = TokenURL
	}
	if now.IsZero() {
		now = time.Now()
	}

	form := []formField{
		{key: "grant_type", value: "refresh_token"},
		{key: "refresh_token", value: cred.RefreshToken},
	}
	nonce := cred.DPoPNonce
	iat := now.Unix()
	adjustedIAT := false

	jti, err := randomBase64URL(24)
	if err != nil {
		return Credential{}, err
	}
	res, err := postToken(ctx, client, tokenURL, form, cred.DPoPKey, jti, nonce, iat)
	if err != nil {
		return Credential{}, err
	}
	for retry := 0; retry < 2; retry++ {
		if res.errCode == "use_dpop_nonce" && res.dpopNonce != "" && nonce != res.dpopNonce {
			nonce = res.dpopNonce
		} else if res.errCode == "invalid_dpop_proof" && !adjustedIAT && res.serverTime > 0 {
			iat = res.serverTime
			adjustedIAT = true
		} else {
			break
		}
		jti, err = randomBase64URL(24)
		if err != nil {
			return Credential{}, err
		}
		res, err = postToken(ctx, client, tokenURL, form, cred.DPoPKey, jti, nonce, iat)
		if err != nil {
			return Credential{}, err
		}
	}
	if res.errCode == "invalid_grant" || res.errCode == "unauthorized_client" {
		return Credential{}, fmt.Errorf("%w (%s)", ErrNeedsLogin, res.errCode)
	}
	if res.tokens == nil || strings.TrimSpace(res.tokens.AccessToken) == "" {
		msg := res.errCode
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", res.status)
		}
		return Credential{}, fmt.Errorf("Google token refresh failed: %s", msg)
	}

	out := cred
	out.AccessToken = res.tokens.AccessToken
	if rt := strings.TrimSpace(res.tokens.RefreshToken); rt != "" {
		out.RefreshToken = rt
	}
	if res.tokens.ExpiresIn > 0 {
		out.ExpiresAt = now.Unix() + res.tokens.ExpiresIn
	}
	if res.dpopNonce != "" {
		out.DPoPNonce = res.dpopNonce
	} else {
		out.DPoPNonce = nonce
	}
	return out, nil
}

// RevokeToken revokes the refresh token at Google's revocation endpoint (no
// DPoP header, 5 s timeout when ctx has no earlier deadline).
func RevokeToken(ctx context.Context, client *http.Client, revokeURL, refreshToken string) error {
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return nil
	}
	if revokeURL == "" {
		revokeURL = RevokeURL
	}
	if client == nil {
		client = http.DefaultClient
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	form := url.Values{"token": {refreshToken}}
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, revokeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	req.Header.Set("User-Agent", OAuthUserAgent())
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Google revoke failed: HTTP %d", resp.StatusCode)
	}
	return nil
}

type formField struct {
	key   string
	value string
}

func encodeForm(fields []formField) string {
	var b strings.Builder
	for i, field := range fields {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(field.key))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(field.value))
	}
	return b.String()
}

func postToken(ctx context.Context, client *http.Client, tokenURL string, form []formField, key DPoPKey, jti, nonce string, iat int64) (tokenPostResult, error) {
	if client == nil {
		client = http.DefaultClient
	}
	dpop, err := SignDPoP(key, tokenURL, jti, nonce, iat)
	if err != nil {
		return tokenPostResult{}, err
	}
	fields := append([]formField(nil), form...)
	fields = append(fields,
		formField{key: "client_id", value: clientID()},
		formField{key: "client_secret", value: clientSecret()},
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(encodeForm(fields)))
	if err != nil {
		return tokenPostResult{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	req.Header.Set("DPoP", dpop)
	req.Header.Set("User-Agent", OAuthUserAgent())

	resp, err := client.Do(req)
	if err != nil {
		return tokenPostResult{}, fmt.Errorf("couldn't reach Google token endpoint: %w", err)
	}
	defer resp.Body.Close()
	decoded, err := DecodeBody(resp.Body, resp.Header.Get("Content-Encoding"))
	if err != nil {
		return tokenPostResult{}, err
	}
	defer decoded.Close()
	raw, err := io.ReadAll(io.LimitReader(decoded, 64<<10))
	if err != nil {
		return tokenPostResult{}, err
	}

	out := tokenPostResult{
		status:    resp.StatusCode,
		dpopNonce: strings.TrimSpace(resp.Header.Get("DPoP-Nonce")),
	}
	if dateHdr := strings.TrimSpace(resp.Header.Get("Date")); dateHdr != "" {
		if t, parseErr := http.ParseTime(dateHdr); parseErr == nil {
			out.serverTime = t.Unix()
		}
	}
	if resp.StatusCode == http.StatusOK {
		var tok tokenResponse
		if json.Unmarshal(raw, &tok) == nil && tok.AccessToken != "" {
			out.tokens = &tok
		}
	} else {
		var er tokenErrorResponse
		if json.Unmarshal(raw, &er) == nil {
			if s, ok := er.Error.(string); ok {
				out.errCode = s
			}
		}
	}
	return out, nil
}

type googleJWKSet struct {
	Keys []struct {
		KID string `json:"kid"`
		KTY string `json:"kty"`
		Alg string `json:"alg"`
		N   string `json:"n"`
		E   string `json:"e"`
	} `json:"keys"`
}

func verifyIDToken(ctx context.Context, client *http.Client, jwt string) (idTokenClaims, error) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return idTokenClaims{}, errors.New("malformed id_token")
	}
	var header struct {
		Alg string `json:"alg"`
		KID string `json:"kid"`
	}
	headerRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(headerRaw, &header) != nil || header.Alg != "RS256" || header.KID == "" {
		return idTokenClaims{}, errors.New("unsupported id_token signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return idTokenClaims{}, err
	}
	var c idTokenClaims
	if err := json.Unmarshal(raw, &c); err != nil {
		return idTokenClaims{}, err
	}
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.googleapis.com/oauth2/v3/certs", nil)
	if err != nil {
		return idTokenClaims{}, err
	}
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	req.Header.Set("User-Agent", OAuthUserAgent())
	resp, err := client.Do(req)
	if err != nil {
		return idTokenClaims{}, fmt.Errorf("couldn't verify Google id_token: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return idTokenClaims{}, fmt.Errorf("couldn't verify Google id_token: HTTP %d", resp.StatusCode)
	}
	decoded, err := DecodeBody(resp.Body, resp.Header.Get("Content-Encoding"))
	if err != nil {
		return idTokenClaims{}, err
	}
	defer decoded.Close()
	var keys googleJWKSet
	if err := json.NewDecoder(io.LimitReader(decoded, 1<<20)).Decode(&keys); err != nil {
		return idTokenClaims{}, fmt.Errorf("couldn't decode Google signing keys: %w", err)
	}
	var publicKey *rsa.PublicKey
	for _, key := range keys.Keys {
		if key.KID != header.KID && key.KTY == "RSA" && key.Alg == "RS256" {
			continue
		}
		if key.KID != header.KID || key.KTY != "RSA" || (key.Alg != "" && key.Alg != "RS256") {
			continue
		}
		modulus, decodeErr := base64.RawURLEncoding.DecodeString(key.N)
		if decodeErr != nil {
			continue
		}
		exponent, decodeErr := base64.RawURLEncoding.DecodeString(key.E)
		if decodeErr != nil || len(exponent) == 0 {
			continue
		}
		e := 0
		for _, b := range exponent {
			e = e<<8 | int(b)
		}
		if e < 3 || e%2 == 0 || len(modulus) < 256 {
			continue
		}
		publicKey = &rsa.PublicKey{N: new(big.Int).SetBytes(modulus), E: e}
		break
	}
	if publicKey == nil {
		return idTokenClaims{}, errors.New("Google id_token signing key not found")
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return idTokenClaims{}, errors.New("malformed id_token signature")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(publicKey, crypto.SHA256, digest[:], signature); err != nil {
		return idTokenClaims{}, errors.New("Google id_token signature verification failed")
	}
	return c, nil
}

func randomBase64URL(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
