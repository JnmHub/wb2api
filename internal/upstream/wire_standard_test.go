package upstream

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wb2api/internal/upstream/identity"
)

func TestWireStandardHTTPH2AndGzip(t *testing.T) {
	var sawProto atomic.Int32
	var sawAuth atomic.Value
	var sawConv atomic.Value
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawProto.Store(int32(r.ProtoMajor))
		sawAuth.Store(r.Header.Get("Authorization"))
		sawConv.Store(r.Header.Get("X-Conversation-Id"))
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", "application/json")
			gz := gzip.NewWriter(w)
			_, _ = gz.Write(body)
			_ = gz.Close()
			return
		}
		_, _ = w.Write(body)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	w := NewWire(testTimeouts(), nil)
	w.Roots = roots
	defer w.CloseIdle()

	const concurrency = 16
	payload := []byte(`{"model":"mistral-large-4","messages":[{"role":"user","content":"ping"}]}`)
	var wg sync.WaitGroup
	errs := make(chan error, concurrency)
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hdrs := identity.Headers{}
			hdrs.Set("Authorization", "Bearer mstrl_test_key")
			hdrs.Set("Content-Type", "application/json")
			hdrs.Set("X-Conversation-Id", "conv-123")
			resp, err := w.Do(context.Background(), Request{
				Method:       http.MethodPost,
				URL:          srv.URL + "/v1/chat/completions",
				Headers:      hdrs,
				Body:         payload,
				StandardHTTP: true,
			})
			if err != nil {
				errs <- err
				return
			}
			got, rerr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if rerr != nil {
				errs <- rerr
				return
			}
			if !bytes.Equal(got, payload) {
				errs <- errors.New("response body mismatch: " + string(got))
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if sawProto.Load() != 2 {
		t.Fatalf("expected HTTP/2 negotiation, got HTTP/%d", sawProto.Load())
	}
	if sawAuth.Load() != "Bearer mstrl_test_key" || sawConv.Load() != "conv-123" {
		t.Fatalf("headers not preserved: auth=%v conv=%v", sawAuth.Load(), sawConv.Load())
	}
}

func TestWireStandardHTTPHeaderTimeoutMarksAmbiguous(t *testing.T) {
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(unblock)
		srv.Close()
	}()

	w := NewWire(testTimeouts(), nil)
	defer w.CloseIdle()

	_, err := w.Do(context.Background(), Request{
		Method:        http.MethodPost,
		URL:           srv.URL + "/v1/chat/completions",
		Body:          []byte(`{"model":"mistral-small-latest"}`),
		HeaderTimeout: 80 * time.Millisecond,
		StandardHTTP:  true,
	})
	if err == nil {
		t.Fatal("expected header timeout error, got nil")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if !IsAmbiguousRequest(err) {
		t.Fatalf("expected AmbiguousRequestError after request write, got %T: %v", err, err)
	}
}

func TestWireLargeBodyZeroCopyWritePreservesPayload(t *testing.T) {
	srv := newRawServer(t, ok200)
	w := NewWire(testTimeouts(), nil)
	defer w.CloseIdle()

	// Exceed inlineBodyThreshold (4096 bytes) to exercise the separate body write path.
	large := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KiB
	hs := identity.Headers{
		identity.P("Content-Type", "application/json"),
		identity.P("Authorization", "Bearer tok"),
	}
	resp, err := w.Do(context.Background(), Request{
		Method:  http.MethodPost,
		URL:     srv.url(),
		Headers: hs,
		Body:    large,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.requests) != 1 {
		t.Fatalf("expected 1 request, got %d", len(srv.requests))
	}
	idx := bytes.Index(srv.requests[0], []byte("\r\n\r\n"))
	if idx < 0 {
		t.Fatalf("missing header separator")
	}
	gotBody := srv.requests[0][idx+4:]
	if !bytes.Equal(gotBody, large) {
		t.Fatalf("body mismatch: got %d bytes, want %d bytes", len(gotBody), len(large))
	}
}
