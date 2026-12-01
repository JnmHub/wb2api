package upstream

import (
	"context"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// Model a peer that leaves a socket apparently healthy but closes it when a
// second request arrives. An idle socket probe cannot detect this case.
func TestGenerationFreshConnection(t *testing.T) {
	for _, profile := range []string{"go", "openssl"} {
		t.Run(profile, func(t *testing.T) {
			t.Setenv("WB_TLS_PROFILE", profile)
			var mu sync.Mutex
			used := map[string]bool{}
			seen := map[string]int{}
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				label := string(b)
				mu.Lock()
				reused := used[r.RemoteAddr]
				used[r.RemoteAddr] = true
				seen[label]++
				mu.Unlock()
				if reused || label == "disconnect-after-accept" {
					c, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					c.Close()
					return
				}
				if label == "generation" && !r.Close {
					t.Error("generation did not request close")
				}
				_, _ = io.WriteString(w, "ok")
			}))
			defer srv.Close()
			w := NewWire(testTimeouts(), nil)
			defer w.CloseIdle()
			w.Roots = x509.NewCertPool()
			w.Roots.AddCert(srv.Certificate())
			call := func(label string, fresh bool) error {
				resp, err := w.Do(context.Background(), Request{URL: srv.URL, Body: []byte(label), FreshConnection: fresh})
				if err != nil {
					return err
				}
				_, err = io.ReadAll(resp.Body)
				cerr := resp.Body.Close()
				if err != nil {
					return err
				}
				return cerr
			}
			// Pool one ordinary socket. Each independent generation must reach
			// the peer once and leave that ordinary idle socket untouched.
			if err := call("ordinary", false); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				if err := call("generation", true); err != nil {
					t.Fatal(err)
				}
			}
			// A fresh socket can still lose a response after acceptance.
			if err := call("disconnect-after-accept", true); !IsAmbiguousRequest(err) {
				t.Fatalf("unconfirmed fresh POST: %v", err)
			}
			// A stale pooled socket closed by the peer retries once on a fresh socket and succeeds.
			if err := call("ordinary-reuse", false); err != nil {
				t.Fatalf("ordinary pooled stale retry should recover: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(used) != 5 || seen["generation"] != 2 || seen["ordinary"] != 1 || seen["ordinary-reuse"] != 2 || seen["disconnect-after-accept"] != 1 {
				t.Fatalf("unexpected network activity: connections=%d, requests=%v", len(used), seen)
			}
		})
	}
}
