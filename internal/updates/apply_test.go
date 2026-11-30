package updates

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func waitForApplyEnd(t *testing.T, c *Checker) Status {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := c.Status()
		if !st.Applying || st.ApplyStage == "restarting" || st.ApplyStage == "error" {
			return st
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for apply: %+v", c.Status())
	return Status{}
}

func mockReleaseServer(t *testing.T, tag, assetName string, bin []byte, shaBody string) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/JnmHub/wb2api/releases":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"tag_name": tag,
					"html_url": "https://github.com/JnmHub/wb2api/releases/tag/" + tag,
					"assets": []map[string]any{
						{"name": assetName, "browser_download_url": srv.URL + "/dl/" + assetName, "size": len(bin)},
						{"name": assetName + ".sha256", "browser_download_url": srv.URL + "/dl/" + assetName + ".sha256", "size": len(shaBody)},
					},
				},
			})
		case "/dl/" + assetName:
			_, _ = w.Write(bin)
		case "/dl/" + assetName + ".sha256":
			_, _ = w.Write([]byte(shaBody))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestStartApplyVerifiesAndReplacesInPlace(t *testing.T) {
	newELF := append([]byte{0x7f, 'E', 'L', 'F'}, bytes.Repeat([]byte("A"), 2048)...)
	shaBody := sha256Hex(newELF) + "  wb2api-linux-amd64\n"
	srv := mockReleaseServer(t, "v2.14.0", "wb2api-linux-amd64", newELF, shaBody)

	dir := t.TempDir()
	fakeExe := filepath.Join(dir, "wb2api")
	if err := os.WriteFile(fakeExe, []byte{0x7f, 'E', 'L', 'F', 0, 0}, 0o755); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var upgradedPath string
	done := make(chan struct{})
	c := &Checker{
		Current:          "2.13.0",
		APIBase:          srv.URL,
		WebBase:          srv.URL,
		Client:           srv.Client(),
		DownloadClient:   srv.Client(),
		DataDir:          filepath.Join(dir, "data"),
		PlatformOverride: "linux/amd64",
		ExecPath:         func() (string, error) { return fakeExe, nil },
		OnUpgrade: func(targetBin string) error {
			mu.Lock()
			upgradedPath = targetBin
			mu.Unlock()
			close(done)
			return nil
		},
	}

	st, err := c.StartApply(context.Background(), "", false)
	if err != nil {
		t.Fatalf("StartApply: %v", err)
	}
	if !st.Applying || st.ApplyTarget != "v2.14.0" {
		t.Fatalf("initial apply status = %+v", st)
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("OnUpgrade not called; status=%+v", c.Status())
	}

	mu.Lock()
	gotPath := upgradedPath
	mu.Unlock()
	if gotPath != fakeExe {
		t.Fatalf("upgradedPath = %q, want %q", gotPath, fakeExe)
	}
	gotBytes, err := os.ReadFile(fakeExe)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBytes, newELF) {
		t.Fatalf("executable bytes not replaced")
	}
}

func TestStartApplyRejectsBadChecksumAndLeavesBinaryUntouched(t *testing.T) {
	newELF := append([]byte{0x7f, 'E', 'L', 'F'}, bytes.Repeat([]byte("B"), 1024)...)
	wrongSHA := sha256Hex([]byte("different-payload")) + "  wb2api-linux-amd64\n"
	srv := mockReleaseServer(t, "v2.14.0", "wb2api-linux-amd64", newELF, wrongSHA)

	dir := t.TempDir()
	fakeExe := filepath.Join(dir, "wb2api")
	orig := []byte{0x7f, 'E', 'L', 'F', 1, 2, 3, 4}
	if err := os.WriteFile(fakeExe, orig, 0o755); err != nil {
		t.Fatal(err)
	}

	called := false
	c := &Checker{
		Current:          "2.13.0",
		APIBase:          srv.URL,
		WebBase:          srv.URL,
		Client:           srv.Client(),
		DownloadClient:   srv.Client(),
		DataDir:          filepath.Join(dir, "data"),
		PlatformOverride: "linux/amd64",
		ExecPath:         func() (string, error) { return fakeExe, nil },
		OnUpgrade: func(string) error {
			called = true
			return nil
		},
	}

	if _, err := c.StartApply(context.Background(), "", false); err != nil {
		t.Fatalf("StartApply: %v", err)
	}
	st := waitForApplyEnd(t, c)
	if st.ApplyStage != "error" || st.ApplyError == "" {
		t.Fatalf("expected error stage on bad checksum, got %+v", st)
	}
	if called {
		t.Fatal("OnUpgrade must not be called when checksum fails")
	}
	after, _ := os.ReadFile(fakeExe)
	if !bytes.Equal(after, orig) {
		t.Fatal("original executable was modified on failed update")
	}
}

func TestStartApplyRejectsInvalidBinaryMagic(t *testing.T) {
	notELF := []byte("<html>not a binary</html>")
	shaBody := sha256Hex(notELF) + "  wb2api-linux-amd64\n"
	srv := mockReleaseServer(t, "v2.14.0", "wb2api-linux-amd64", notELF, shaBody)

	dir := t.TempDir()
	c := &Checker{
		Current:          "2.13.0",
		APIBase:          srv.URL,
		WebBase:          srv.URL,
		Client:           srv.Client(),
		DownloadClient:   srv.Client(),
		DataDir:          filepath.Join(dir, "data"),
		PlatformOverride: "linux/amd64",
		ExecPath:         func() (string, error) { return "", errors.New("readonly") },
		OnUpgrade:        func(string) error { return nil },
	}
	if _, err := c.StartApply(context.Background(), "", false); err != nil {
		t.Fatalf("StartApply: %v", err)
	}
	st := waitForApplyEnd(t, c)
	if st.ApplyStage != "error" {
		t.Fatalf("expected error stage for non-ELF payload, got %+v", st)
	}
}

func TestStartApplyDockerFallbackAndBootstrap(t *testing.T) {
	newELF := append([]byte{0x7f, 'E', 'L', 'F'}, bytes.Repeat([]byte("D"), 1024)...)
	shaBody := sha256Hex(newELF) + "  wb2api-linux-amd64\n"
	srv := mockReleaseServer(t, "v2.14.0", "wb2api-linux-amd64", newELF, shaBody)

	dataDir := t.TempDir()
	done := make(chan string, 1)
	c := &Checker{
		Current:          "2.13.0",
		APIBase:          srv.URL,
		WebBase:          srv.URL,
		Client:           srv.Client(),
		DownloadClient:   srv.Client(),
		DataDir:          dataDir,
		PlatformOverride: "linux/amd64",
		// Simulate non-writable /usr/local/bin/wb2api inside a non-root Docker container.
		ExecPath: func() (string, error) { return "", errors.New("permission denied") },
		OnUpgrade: func(targetBin string) error {
			done <- targetBin
			return nil
		},
	}

	if _, err := c.StartApply(context.Background(), "", false); err != nil {
		t.Fatalf("StartApply: %v", err)
	}
	var targetBin string
	select {
	case targetBin = <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("OnUpgrade not called; status=%+v", c.Status())
	}

	// Container restart with older baked-in image 2.13.0 must bootstrap the cached 2.14.0 binary.
	boot, ok := BootstrapBinary(dataDir, "2.13.0")
	if !ok || boot != targetBin {
		t.Fatalf("BootstrapBinary(2.13.0) = (%q, %v), want (%q, true)", boot, ok, targetBin)
	}

	// Container image upgraded to 2.14.0 must NOT bootstrap older/equal cached binary and must clear active.json.
	if boot2, ok2 := BootstrapBinary(dataDir, "2.14.0"); ok2 || boot2 != "" {
		t.Fatalf("BootstrapBinary(2.14.0) = (%q, %v), want empty/false", boot2, ok2)
	}
}

func TestStartApplyGuardsAlreadyUpToDate(t *testing.T) {
	srv := mockReleaseServer(t, "v2.13.0", "wb2api-linux-amd64", []byte{0x7f, 'E', 'L', 'F'}, "")
	c := &Checker{
		Current:          "2.13.0",
		APIBase:          srv.URL,
		WebBase:          srv.URL,
		Client:           srv.Client(),
		PlatformOverride: "linux/amd64",
		OnUpgrade:        func(string) error { return nil },
	}
	if _, err := c.StartApply(context.Background(), "", false); !errors.Is(err, ErrAlreadyUpToDate) {
		t.Fatalf("expected ErrAlreadyUpToDate, got %v", err)
	}
}
