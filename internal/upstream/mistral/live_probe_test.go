package mistral

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"
)

// TestLiveProbe exercises the real upstream with a real key. It is skipped
// unless WB_MISTRAL_LIVE_KEY is set, so the normal test run never touches the
// network:
//
//	WB_MISTRAL_LIVE_KEY=mstrl_... go test ./internal/upstream/mistral/ -run Live -v
func TestLiveProbe(t *testing.T) {
	key := StripBearer(os.Getenv("WB_MISTRAL_LIVE_KEY"))
	if key == "" {
		t.Skip("WB_MISTRAL_LIVE_KEY not set")
	}
	if !LooksLikeKey(key) {
		t.Fatalf("LooksLikeKey(%q) = false", key[:4]+"...")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c := New(&http.Client{Timeout: 60 * time.Second})

	models, err := c.Models(ctx, key)
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if len(models) == 0 {
		t.Fatal("Models returned no entries")
	}
	t.Logf("catalogue: %d models, first=%s ctx=%d", len(models), models[0].ID, models[0].ContextWindow)

	plan, err := c.Subscription(ctx, key)
	if err != nil {
		t.Fatalf("Subscription: %v", err)
	}
	t.Logf("plan=%q status=%q credit=%.2f (has=%v)", plan.Name, plan.Status, plan.CreditUSD, plan.HasCredit)

	// ResolveChatModel semantics: a preset id and an alias must both be allowed.
	for _, id := range []string{"mistral-small-latest", "zai-glm-5-3", "deepseek-v4.1-flash"} {
		if !AllowsModel(ModelsOfModels(models), id) {
			t.Fatalf("AllowsModel(%q) = false, want true", id)
		}
	}
}

// ModelsOfModels adapts the client catalogue to the id list AllowsModel takes.
func ModelsOfModels(list []Model) []string {
	out := make([]string, 0, len(list))
	for _, m := range list {
		out = append(out, m.ID)
	}
	return out
}
