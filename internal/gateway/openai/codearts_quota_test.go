package openai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream"
)

const codeartsCreditsExhausted400 = `{"text":"[DONE]","error_code":"TM.00001050","error_msg":"您的积分已耗尽，请关注活动积分领取活动或者[升级套餐](https://console.huaweicloud.com/devcloud/)。"}`

func makeCodeArtsQuotaAccount(uid string, remain float64) *accounts.Record {
	return &accounts.Record{
		UID:         uid,
		Nickname:    uid,
		Realm:       realm.CodeArts,
		AccessToken: "STS-" + uid,
		ExpiresAt:   time.Now().Add(48 * time.Hour).Unix(),
		Credits: map[string]any{
			"source": "codearts",
			"remain": remain,
			"total":  6600.0,
			"used":   6600.0 - remain,
		},
		Extra: map[string]any{"codearts": map[string]any{
			"access_key_id":     "AK-" + uid,
			"secret_access_key": "SK-" + uid,
			"models":            []any{"deepseek-v4.1-flash"},
		}},
	}
}

func TestCodeArtsTM1050CreditsExhaustedParksZeroesAndFailsOver(t *testing.T) {
	var hits atomic.Int32
	var persistedMu sync.Mutex
	persisted := map[string]*accounts.Record{}

	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("X-Auth-Token") == "STS-hw-empty" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(codeartsCreditsExhausted400))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"cmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(upSrv.Close)

	recs := []*accounts.Record{
		makeCodeArtsQuotaAccount("hw-empty", 100),
		makeCodeArtsQuotaAccount("hw-live", 100),
	}
	h := &Handler{
		Pool:             pool.New(recs),
		Up:               upstream.NewManager(upstream.DefaultTimeouts()),
		Settings:         settings.Open(t.TempDir()),
		UpstreamOverride: upSrv.URL,
		MaxAttempts:      4,
		Persist: func(rec *accounts.Record) error {
			persistedMu.Lock()
			persisted[rec.UID] = rec
			persistedMu.Unlock()
			return nil
		},
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	post := func() (int, string) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Realm", realm.CodeArts)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	emptyAcc := h.Pool.Get("hw-empty")
	liveAcc := h.Pool.Get("hw-live")
	if emptyAcc == nil || liveAcc == nil {
		t.Fatal("missing test accounts")
	}

	hitEmpty := false
	for i := 0; i < 8; i++ {
		code, body := post()
		if code != http.StatusOK {
			t.Fatalf("req %d status = %d, body = %s", i, code, body)
		}
		if remain, ok := emptyAcc.CreditRemain(); ok && remain == 0 {
			hitEmpty = true
			break
		}
	}
	if !hitEmpty {
		t.Fatal("hw-empty was never attempted")
	}

	now := time.Now()
	if st := emptyAcc.State(now); st != pool.StatusNoCredit {
		t.Fatalf("exhausted CodeArts account state = %s, want no_credit", st)
	}
	if emptyAcc.Ready("deepseek-v4.1-flash", now) {
		t.Fatal("exhausted CodeArts account must not remain ready")
	}
	if remain, ok := emptyAcc.CreditRemain(); !ok || remain != 0 {
		t.Fatalf("cached credit remain = (%v, %v), want (0, true)", remain, ok)
	}
	persistedMu.Lock()
	saved := persisted["hw-empty"]
	persistedMu.Unlock()
	if saved == nil || saved.Credits["remain"] != 0.0 {
		t.Fatalf("persisted credits = %+v, want remain=0", saved)
	}

	// Subsequent requests must go straight to hw-live with exactly 1 upstream hit.
	before := hits.Load()
	code, body := post()
	if code != http.StatusOK {
		t.Fatalf("post-park status = %d, body = %s", code, body)
	}
	if got := hits.Load() - before; got != 1 {
		t.Fatalf("upstream hits after parking = %d, want 1", got)
	}
}

func TestCodeArtsTM1050CreditsExhaustedAllEmptyReturns402Not400(t *testing.T) {
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(codeartsCreditsExhausted400))
	}))
	t.Cleanup(upSrv.Close)

	h := &Handler{
		Pool:             pool.New([]*accounts.Record{makeCodeArtsQuotaAccount("hw-only", 100)}),
		Up:               upstream.NewManager(upstream.DefaultTimeouts()),
		Settings:         settings.Open(t.TempDir()),
		UpstreamOverride: upSrv.URL,
		MaxAttempts:      2,
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Realm", realm.CodeArts)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402 (body: %s)", resp.StatusCode, string(b))
	}
	if !strings.Contains(string(b), "insufficient account credits") {
		t.Fatalf("body = %s, want insufficient account credits", string(b))
	}
	if remain, ok := h.Pool.Get("hw-only").CreditRemain(); !ok || remain != 0 {
		t.Fatalf("remain = (%v, %v), want (0, true)", remain, ok)
	}
}

func TestCodeArtsPlainTM1050DoesNotZeroCredits(t *testing.T) {
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error_code":"TM.00001050","error_msg":"invalid request parameters"}`))
	}))
	t.Cleanup(upSrv.Close)

	h := &Handler{
		Pool:             pool.New([]*accounts.Record{makeCodeArtsQuotaAccount("hw-plain", 100)}),
		Up:               upstream.NewManager(upstream.DefaultTimeouts()),
		Settings:         settings.Open(t.TempDir()),
		UpstreamOverride: upSrv.URL,
		MaxAttempts:      1,
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Realm", realm.CodeArts)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if remain, ok := h.Pool.Get("hw-plain").CreditRemain(); !ok || remain != 100 {
		t.Fatalf("plain TM.00001050 must preserve cached credits, got (%v, %v)", remain, ok)
	}
}
