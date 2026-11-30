package ops

import (
	"strings"
	"testing"

	"wb2api/internal/realm"
	"wb2api/internal/upstream/mistral"
)

func TestNormaliseMistralRowDerivesStableUID(t *testing.T) {
	row := Row{
		"realm":       realm.Mistral,
		"accessToken": "mstrl_abcdefghijklmnopqrst",
		"account":     "ops@example.com",
	}
	first, err := NormaliseRow(row, "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := NormaliseRow(row, "")
	if err != nil {
		t.Fatal(err)
	}
	if first["uid"] != second["uid"] {
		t.Fatalf("uid not stable: %v vs %v", first["uid"], second["uid"])
	}
	if !strings.HasPrefix(first["uid"].(string), "ms-") {
		t.Fatalf("uid = %v, want ms- prefix", first["uid"])
	}
	if first["realm"] != realm.Mistral || first["accessToken"] != "mstrl_abcdefghijklmnopqrst" {
		t.Fatalf("row not normalised: %v", first)
	}
	fields, ok := first[mistral.ExtraKey].(map[string]any)
	if !ok {
		t.Fatalf("provider block missing: %v", first)
	}
	if fields["scope"] != mistral.ScopeStudio {
		t.Fatalf("scope = %v, want studio", fields["scope"])
	}
	if _, leaked := fields["accessToken"]; leaked {
		t.Fatal("the provider block must not duplicate the key under accessToken")
	}
}

func TestNormaliseMistralRowReadsFaceValue(t *testing.T) {
	row := Row{"realm": realm.Mistral, "apiKey": "mstrl_abcdefghijklmnopqrst", "faceUsd": "300"}
	out, err := NormaliseRow(row, "")
	if err != nil {
		t.Fatal(err)
	}
	fields := out[mistral.ExtraKey].(map[string]any)
	if fields["scope"] != mistral.ScopeVibe {
		t.Fatalf("face 300 -> %v, want vibe", fields["scope"])
	}
}

func TestNormaliseMistralRowRejectsJWT(t *testing.T) {
	row := Row{"realm": realm.Mistral, "accessToken": "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ4In0.sig"}
	if _, err := NormaliseRow(row, ""); err == nil {
		t.Fatal("a JWT must not be accepted as a mistral key")
	}
}

func TestNormaliseMistralRowForcedRealm(t *testing.T) {
	row := Row{"apiKey": "mstrl_abcdefghijklmnopqrst"}
	out, err := NormaliseRow(row, realm.Mistral)
	if err != nil {
		t.Fatal(err)
	}
	if out["realm"] != realm.Mistral {
		t.Fatalf("forced realm = %v", out["realm"])
	}
}
