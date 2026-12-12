package googleai

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
)

// DPoPKey is a P-256 device private key in JWK form, bound to a Google AI plan
// OAuth refresh token per RFC 9449.
type DPoPKey struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	D   string `json:"d"`
}

// Valid reports whether the key carries all required P-256 JWK fields.
func (k DPoPKey) Valid() bool {
	return k.Kty == "EC" && k.Crv == "P-256" && k.X != "" && k.Y != "" && k.D != ""
}

// GenerateDPoPKey creates a fresh ECDSA P-256 device key for DPoP proofs.
func GenerateDPoPKey() (DPoPKey, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return DPoPKey{}, err
	}
	return DPoPKey{
		Kty: "EC",
		Crv: "P-256",
		X:   base64.RawURLEncoding.EncodeToString(pad32(priv.PublicKey.X)),
		Y:   base64.RawURLEncoding.EncodeToString(pad32(priv.PublicKey.Y)),
		D:   base64.RawURLEncoding.EncodeToString(pad32(priv.D)),
	}, nil
}

// SignDPoP signs an RFC 9449 DPoP proof JWT (ES256, raw R || S signature) for a
// POST request to targetURL. Only public JWK members (kty, crv, x, y) are
// placed in the JOSE header, matching OpenCode's OauthDPoP.proof.
func SignDPoP(key DPoPKey, targetURL, jti, nonce string, iat int64) (string, error) {
	if !key.Valid() {
		return "", errors.New("invalid DPoP P-256 key")
	}
	priv, err := parseDPoPPrivateKey(key)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(targetURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid DPoP target URL: %q", targetURL)
	}
	htu := u.Scheme + "://" + u.Host + u.Path

	header := struct {
		Typ string `json:"typ"`
		Alg string `json:"alg"`
		JWK struct {
			Kty string `json:"kty"`
			Crv string `json:"crv"`
			X   string `json:"x"`
			Y   string `json:"y"`
		} `json:"jwk"`
	}{
		Typ: "dpop+jwt",
		Alg: "ES256",
	}
	header.JWK.Kty = key.Kty
	header.JWK.Crv = key.Crv
	header.JWK.X = key.X
	header.JWK.Y = key.Y

	claims := struct {
		JTI   string `json:"jti"`
		HTM   string `json:"htm"`
		HTU   string `json:"htu"`
		IAT   int64  `json:"iat"`
		Nonce string `json:"nonce,omitempty"`
	}{
		JTI:   jti,
		HTM:   "POST",
		HTU:   htu,
		IAT:   iat,
		Nonce: nonce,
	}

	hb, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
	sum := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, priv, sum[:])
	if err != nil {
		return "", err
	}
	rawSig := make([]byte, 64)
	copy(rawSig[:32], pad32(r))
	copy(rawSig[32:], pad32(s))
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(rawSig), nil
}

func parseDPoPPrivateKey(k DPoPKey) (*ecdsa.PrivateKey, error) {
	xb, err := base64.RawURLEncoding.DecodeString(k.X)
	if err != nil {
		return nil, fmt.Errorf("invalid DPoP key x: %w", err)
	}
	yb, err := base64.RawURLEncoding.DecodeString(k.Y)
	if err != nil {
		return nil, fmt.Errorf("invalid DPoP key y: %w", err)
	}
	db, err := base64.RawURLEncoding.DecodeString(k.D)
	if err != nil {
		return nil, fmt.Errorf("invalid DPoP key d: %w", err)
	}
	curve := elliptic.P256()
	x := new(big.Int).SetBytes(xb)
	y := new(big.Int).SetBytes(yb)
	d := new(big.Int).SetBytes(db)
	if !curve.IsOnCurve(x, y) {
		return nil, errors.New("DPoP key point is not on P-256 curve")
	}
	return &ecdsa.PrivateKey{
		PublicKey: ecdsa.PublicKey{Curve: curve, X: x, Y: y},
		D:         d,
	}, nil
}

func pad32(v *big.Int) []byte {
	out := make([]byte, 32)
	b := v.Bytes()
	if len(b) > 32 {
		b = b[len(b)-32:]
	}
	copy(out[32-len(b):], b)
	return out
}
