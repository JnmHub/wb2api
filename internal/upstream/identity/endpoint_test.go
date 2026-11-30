package identity

import (
	"testing"

	"wb2api/internal/realm"
)

// Every channel that is not a WorkBuddy exit must resolve its own host. A
// channel missing from Endpoint falls through to the WorkBuddy exit below, so
// its credential travels to www.workbuddy.ai and every call answers
// {"error_msg":"404 Route Not Found"} -- exactly what the mistral channel did
// until 2026-11-30, including the panel's 测试账号 button.
func TestEndpointServesEveryChannelFromItsOwnHost(t *testing.T) {
	cases := []struct {
		realm string
		want  string
	}{
		{realm.CodeArts, realm.CodeArtsChatBase},
		{realm.Raccoon, realm.RaccoonLLMBase()},
		{realm.Mistral, realm.MistralLLMBase()},
	}
	for _, c := range cases {
		got, domain := Endpoint(c.realm, ProductDesktop)
		if got != c.want {
			t.Errorf("Endpoint(%q) base = %q, want %q", c.realm, got, c.want)
		}
		// None of these channels sends the WorkBuddy X-Domain header.
		if domain != "" {
			t.Errorf("Endpoint(%q) domain = %q, want empty", c.realm, domain)
		}
	}
	// And the WorkBuddy exits keep their hosts.
	if got, _ := Endpoint(realm.Intl, ProductDesktop); got != "https://www.workbuddy.ai" {
		t.Errorf("intl base = %q", got)
	}
}

// WB_MISTRAL_BASE must move the channel, because that is how an operator points
// it at a proxy; the override has to reach Endpoint, not only the client.
func TestMistralEndpointHonoursTheBaseOverride(t *testing.T) {
	t.Setenv("WB_MISTRAL_BASE", "http://127.0.0.1:9999/")
	got, _ := Endpoint(realm.Mistral, ProductDesktop)
	if got != "http://127.0.0.1:9999" {
		t.Fatalf("Endpoint(mistral) = %q", got)
	}
}
