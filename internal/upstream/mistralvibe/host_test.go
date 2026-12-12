package mistralvibe

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestHostAccountCatalogIsolation(t *testing.T) {
	if path, err := exec.LookPath("node"); err != nil || !nodeReady(t.Context(), path) {
		t.Skip("Node.js 22+ not installed")
	}
	dir := t.TempDir()
	t.Setenv("LOCALAPPDATA", dir)
	t.Setenv("XDG_DATA_HOME", dir)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/model-catalog?surface=vibe-code" {
			t.Errorf("unexpected catalog path %q", r.URL.RequestURI())
			w.WriteHeader(404)
			return
		}
		id := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		_ = json.NewEncoder(w).Encode(map[string]any{"models": []any{map[string]any{"id": id, "label": id, "capabilities": map[string]bool{"function_calling": true}}}})
	}))
	defer server.Close()
	t.Setenv("VIBE_BRIDGE_API", server.URL)
	defer Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, key := range []string{"model-one", "model-two", "model-one"} {
		models, err := Models(ctx, key, false)
		if err != nil || len(models) != 1 || models[0].ID != key {
			t.Fatalf("catalog for %q: %+v, %v", key, models, err)
		}
	}
}
