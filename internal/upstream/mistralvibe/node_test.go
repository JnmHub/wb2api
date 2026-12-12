package mistralvibe

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Opt in explicitly: this test downloads the pinned release into a temporary
// data directory. The second resolution must work without network access.
func TestNodeFirstUseAndOfflineReuse(t *testing.T) {
	if os.Getenv("WB_TEST_NODE_INSTALL") != "1" {
		t.Skip("set WB_TEST_NODE_INSTALL=1 to test the distribution download")
	}
	oldDir := dataDir
	defer func() { dataDir = oldDir }()
	SetDataDir(t.TempDir())
	t.Setenv("PATH", t.TempDir())
	path, err := resolveNode(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if rel, err := filepath.Rel(dataDir, path); err != nil || !filepath.IsLocal(rel) {
		t.Fatalf("unexpected node location: %s", path)
	}
	out, err := exec.CommandContext(t.Context(), path, "--version").Output()
	if err != nil || strings.TrimSpace(string(out)) != nodeVersion {
		t.Fatalf("downloaded runtime: %q, %v", out, err)
	}
	oldClient := http.DefaultClient
	defer func() { http.DefaultClient = oldClient }()
	http.DefaultClient = &http.Client{Transport: offlineNodeTransport{}}
	cached, err := resolveNode(t.Context())
	if err != nil || cached != path {
		t.Fatalf("cache not reused: %q, %v", cached, err)
	}
}

type offlineNodeTransport struct{}

func (offlineNodeTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected download on second startup")
}

func TestNodeVersionSelection(t *testing.T) {
	for v, want := range map[string]bool{"v20.19.0": false, "v21.9.1": false, "v22.0.0\r\n": true, "v24.21.0": true, "unknown": false} {
		if supportedNodeVersion(v) != want {
			t.Errorf("unexpected version decision for %q", v)
		}
	}
}

func TestNodeArchiveExtractsOnlyRuntime(t *testing.T) {
	asset, err := nodeRelease("linux/arm64")
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range []string{"../unexpected", asset.member} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0755, Size: int64(len(name))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	asset.digest = fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))
	dir := t.TempDir()
	stage, err := os.MkdirTemp(dir, "stage-")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(stage, "node")
	if err := unpackNode(&buf, asset, path); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != asset.member {
		t.Fatalf("runtime: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "unexpected")); !os.IsNotExist(err) {
		t.Fatal("unexpected archive entry was written")
	}
}

func TestNodeChecksumFailurePreservesCache(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("truncated download")) }))
	defer server.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "node.exe")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	asset, err := nodeRelease("windows/amd64")
	if err != nil {
		t.Fatal(err)
	}
	asset.url = server.URL
	if err := installNode(t.Context(), asset, path); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("expected checksum rejection, got %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "old" {
		t.Fatal("existing installation changed")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
		t.Fatal("staging directory leaked")
	}
}
