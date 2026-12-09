package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"wb2api/internal/gateway/shape"
	"wb2api/internal/jsonx"
	"wb2api/internal/ops"
	"wb2api/internal/pool"
	"wb2api/internal/pricing"
	"wb2api/internal/realm"
	"wb2api/internal/realmswitch"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream"
)

func TestMistralDefaultInflightAndDynamicConcurrency(t *testing.T) {
	if realm.DefaultMistralInflight != 100 {
		t.Fatalf("DefaultMistralInflight = %d, want 100", realm.DefaultMistralInflight)
	}
	dir := t.TempDir()
	st := settings.Open(dir)
	p := pool.New([]*accounts.Record{
		{UID: "ms-1", Realm: realm.Mistral, AccessToken: "mstrl_abc", Enabled: true, Weight: 1},
		{UID: "ms-2", Realm: realm.Mistral, AccessToken: "mstrl_def", Enabled: true, Weight: 1, MaxInflight: 7},
	})
	p.SetInflightResolver(func(rec *accounts.Record) int {
		return st.EffectiveAccountInflight(rec, 8)
	})
	if got := p.Get("ms-1").MaxInflight(); got != 100 {
		t.Fatalf("ms-1 initial MaxInflight under global=8 = %d, want 100", got)
	}
	if got := p.Get("ms-2").MaxInflight(); got != 7 {
		t.Fatalf("ms-2 per-account MaxInflight = %d, want 7", got)
	}

	sAPI := &Settings{Store: st, Pool: p, Realm: realmswitch.Open(dir, realm.Intl), DefaultInflight: 8}
	mux := http.NewServeMux()
	sAPI.Register(mux, func(h http.Handler) http.Handler { return h })

	// GET settings must report unified effective concurrency: global/intl=8, mistral=100.
	getReq := httptest.NewRequest(http.MethodGet, "/api/v2/settings", nil)
	getW := httptest.NewRecorder()
	mux.ServeHTTP(getW, getReq)
	if getW.Code != http.StatusOK {
		t.Fatalf("GET settings status = %d: %s", getW.Code, getW.Body.String())
	}
	var snap struct {
		ChannelInflight struct {
			Effective map[string]int `json:"effective"`
		} `json:"channel_inflight"`
	}
	if err := json.Unmarshal(getW.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.ChannelInflight.Effective["global"] != 8 || snap.ChannelInflight.Effective["intl"] != 8 || snap.ChannelInflight.Effective["mistral"] != 100 {
		t.Fatalf("unexpected effective inflight map: %+v", snap.ChannelInflight.Effective)
	}

	// Patch channel_inflight for mistral -> 42
	req := httptest.NewRequest(http.MethodPatch, "/api/v2/settings", strings.NewReader(`{"channel_inflight":{"mistral":42}}`))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH settings status = %d: %s", w.Code, w.Body.String())
	}
	if got := p.Get("ms-1").MaxInflight(); got != 42 {
		t.Fatalf("ms-1 after settings patch = %d, want 42", got)
	}
	if got := p.Get("ms-2").MaxInflight(); got != 7 {
		t.Fatalf("ms-2 per-account override should stay 7, got %d", got)
	}
}

func TestOpenDesignChannelPreset(t *testing.T) {
	t.Cleanup(func() { realm.SetCustomChannels(nil) })
	dir := t.TempDir()
	st := settings.Open(dir)
	st.SyncCustomChannels()
	ch, ok := st.CustomChannel("opendesign")
	if !ok || !ch.Enabled || !realm.IsCustom(ch.ID) || ch.DefaultBaseURL != "https://amr-link.open-design.ai/v1" || ch.PlatformType != "opendesign" {
		t.Fatalf("invalid OpenDesign preset: %+v", ch)
	}
	ch.Enabled = false
	if _, err := st.SaveCustomChannel(ch, true); err != nil {
		t.Fatal(err)
	}
	if saved, ok := settings.Open(dir).CustomChannel(ch.ID); !ok || saved.Enabled {
		t.Fatal("OpenDesign operator override lost on restart")
	}
	if err := st.DeleteCustomChannel(ch.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := settings.Open(dir).CustomChannel(ch.ID); ok {
		t.Fatal("deleted preset returned after restart")
	}
}

func TestCustomChannelLifecycleImportAndRandomModelFetch(t *testing.T) {
	t.Cleanup(func() { realm.SetCustomChannels(nil) })

	var seenHeader string
	var seenAuths []string
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		seenHeader = r.Header.Get("X-Override")
		seenAuths = append(seenAuths, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"zako-pro","owned_by":"zako"},{"id":"zako-mini","owned_by":"zako"}]}`))
	}))
	defer upSrv.Close()

	dir := t.TempDir()
	st := settings.Open(dir)
	p := pool.New(nil)
	p.SetInflightResolver(func(rec *accounts.Record) int {
		return st.EffectiveAccountInflight(rec, 0)
	})
	sw := realmswitch.Open(dir, realm.Intl)
	pr := pricing.Open(dir)
	up := upstream.NewManager(upstream.DefaultTimeouts())

	mux := http.NewServeMux()
	passthrough := func(h http.Handler) http.Handler { return h }
	ccAPI := &CustomChannels{Store: st, Pool: p, Realm: sw, Up: up}
	ccAPI.Register(mux, passthrough)
	sAPI := &Settings{Store: st, Pool: p, Realm: sw, Pricing: pr}
	sAPI.Register(mux, passthrough)
	opsCli := &ops.Client{Pool: p, Settings: st, Up: up}
	opsAPI := &Operations{Ops: opsCli, Pool: p}
	opsAPI.Register(mux, passthrough)

	// 1. Create custom channel
	createBody := `{"id":"zako","name":"Zako Relay","default_inflight":12,"max_request_images":4,"headers":{"X-Override":"yes"}}`
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v2/custom-channels", strings.NewReader(createBody)))
	if w.Code != http.StatusCreated {
		t.Fatalf("create custom channel = %d: %s", w.Code, w.Body.String())
	}

	// 2. Import URL----KEY text lines targeting "zako"
	doc := upSrv.URL + "----sk-key-one\n" + upSrv.URL + "----sk-key-two\n"
	impPayload, _ := json.Marshal(map[string]any{"document": doc, "realm": "zako", "overwrite": false, "dry_run": false})
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v2/accounts/import", bytes.NewReader(impPayload)))
	if w.Code != http.StatusOK {
		t.Fatalf("import status = %d: %s", w.Code, w.Body.String())
	}
	var impResp struct {
		Count  int `json:"count"`
		Result struct {
			Added []string `json:"added"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &impResp); err != nil {
		t.Fatal(err)
	}
	if impResp.Count != 2 || len(impResp.Result.Added) != 2 {
		t.Fatalf("unexpected import response: %+v", impResp)
	}
	for _, uid := range impResp.Result.Added {
		if got := p.Get(uid).MaxInflight(); got != 12 {
			t.Fatalf("account %s MaxInflight = %d, want channel default 12", uid, got)
		}
	}

	// 3. Refresh models via random key
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v2/custom-channels/zako/models/refresh", strings.NewReader(`{}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("refresh models status = %d: %s", w.Code, w.Body.String())
	}
	if seenHeader != "yes" {
		t.Fatalf("expected X-Override=yes, got %q", seenHeader)
	}
	if len(seenAuths) != 1 || (seenAuths[0] != "Bearer sk-key-one" && seenAuths[0] != "Bearer sk-key-two") {
		t.Fatalf("unexpected auths used: %v", seenAuths)
	}

	// 4. Custom pricing policy reflected in /api/v2/models
	inPrice, outPrice := 0.25, 1.5
	if err := pr.SetPolicy("zako-pro", pricing.Policy{Mode: "manual", Input: &inPrice, Output: &outPrice}); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v2/models?realm=zako", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET models status = %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"zako-pro"`) || !strings.Contains(w.Body.String(), `"in":0.25`) {
		t.Fatalf("expected custom pricing in models output: %s", w.Body.String())
	}
}

func TestPerChannelSanitizeAndMultiRuleInlinePrompts(t *testing.T) {
	t.Cleanup(func() { realm.SetCustomChannels(nil) })
	dir := t.TempDir()
	st := settings.Open(dir)
	if _, err := st.SaveCustomChannel(settings.CustomChannel{ID: "mych", Name: "MyCh", Enabled: true}, false); err != nil {
		t.Fatal(err)
	}
	// Default sanitize: only workbuddy defaults to identity; all others default to off.
	cfg := st.PromptConfig()
	if cfg.SanitizeFor(realm.Intl) != "identity" || cfg.SanitizeFor(realm.CN) != "identity" {
		t.Fatalf("workbuddy sanitize defaults wrong: intl=%s cn=%s", cfg.SanitizeFor(realm.Intl), cfg.SanitizeFor(realm.CN))
	}
	for _, r := range []string{realm.CodeArts, realm.Raccoon, realm.Mistral, "mych"} {
		if cfg.SanitizeFor(r) != "off" {
			t.Fatalf("non-workbuddy channel %s should default sanitize=off, got %s", r, cfg.SanitizeFor(r))
		}
	}
	// Configure per-channel sanitize + multiple inline prompt rules (channel + channel/model).
	cfg, err := st.SetPrompt(map[string]any{
		"sanitize_by_realm": map[string]any{"mych": "identity", "intl": "off"},
		"rules": []map[string]any{
			{"id": "r1", "realm": "mych", "model": "", "mode": "append", "content": "CHANNEL_RULE", "enabled": true},
			{"id": "r2", "realm": "mych", "model": "gpt-*", "mode": "append", "content": "MODEL_RULE", "enabled": true},
			{"id": "r3", "realm": "mych", "model": "claude-special", "mode": "custom", "content": "CUSTOM_ONLY", "enabled": true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SanitizeFor("mych") != "identity" || cfg.SanitizeFor(realm.Intl) != "off" {
		t.Fatalf("override sanitize failed: mych=%s intl=%s", cfg.SanitizeFor("mych"), cfg.SanitizeFor(realm.Intl))
	}
	m1, t1 := cfg.ResolvePromptFor("mych", "gpt-5", nil)
	if m1 != "append" || t1 != "CHANNEL_RULE\n\nMODEL_RULE" {
		t.Fatalf("ResolvePromptFor(mych, gpt-5) = (%q, %q)", m1, t1)
	}
	m2, t2 := cfg.ResolvePromptFor("mych", "claude-special", nil)
	if m2 != "custom" || t2 != "CUSTOM_ONLY" {
		t.Fatalf("ResolvePromptFor(mych, claude-special) = (%q, %q)", m2, t2)
	}

	// Verify ApplyChannelPrompt applies both identity sanitization and append rule.
	raw := []byte(`{"model":"gpt-5","messages":[{"role":"system","content":"You are Claude Code, Anthropic's official CLI for Claude."},{"role":"user","content":"hi"}]}`)
	obj, _ := jsonx.UnmarshalObj(raw)
	shaped := shape.ApplyChannelPrompt(obj, m1, t1, cfg.SanitizeFor("mych"))
	msgs := shaped.Get("messages").([]any)
	sysContent := msgs[0].(*jsonx.Obj).Get("content").(string)
	if strings.Contains(sysContent, "Anthropic's official CLI") {
		t.Fatalf("expected identity sanitized, got %q", sysContent)
	}
	if !strings.Contains(sysContent, "CHANNEL_RULE") || !strings.Contains(sysContent, "MODEL_RULE") {
		t.Fatalf("expected appended rules, got %q", sysContent)
	}
}

func TestProxyRandomEvenAssignAndClearChannel(t *testing.T) {
	dir := t.TempDir()
	st := settings.Open(dir)
	slots, err := st.SetProxySlots([]settings.ProxySlot{
		{Name: "p1", URL: "http://1.1.1.1:8080", Enabled: true},
		{Name: "p2", URL: "http://2.2.2.2:8080", Enabled: true},
		{Name: "p3", URL: "http://3.3.3.3:8080", Enabled: true},
		{Name: "p4-off", URL: "http://4.4.4.4:8080", Enabled: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	recs := make([]*accounts.Record, 0, 12)
	for i := 0; i < 10; i++ {
		recs = append(recs, &accounts.Record{
			UID: "m-" + string(rune('a'+i)), Realm: realm.Mistral, AccessToken: "mstrl_tok",
			Enabled: true, Weight: 1, ProxyLegacy: "http://old-proxy:9999", AddedAt: float64(time.Now().Unix()),
		})
	}
	// Another channel account that must remain untouched.
	recs = append(recs, &accounts.Record{
		UID: "intl-1", Realm: realm.Intl, AccessToken: "tok", Enabled: true, Weight: 1,
		ProxySlot: slots[0].ID, ProxyLegacy: "http://keep-me:8080",
	})
	p := pool.New(recs)
	accAPI := &Accounts{Pool: p, Store: st, Today: &Today{}}
	mux := http.NewServeMux()
	accAPI.Register(mux, func(h http.Handler) http.Handler { return h })

	// Disabled proxy slot must be rejected cleanly.
	badAssign, _ := json.Marshal(map[string]any{
		"slot_ids": []string{slots[3].ID},
		"realm":    realm.Mistral,
	})
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v2/proxy-slots/assign", bytes.NewReader(badAssign)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("disabled slot assign expected 400, got %d: %s", w.Code, w.Body.String())
	}

	// Assign 3 enabled slots evenly to 10 mistral accounts -> counts should be 4, 3, 3.
	assignBody, _ := json.Marshal(map[string]any{
		"slot_ids": []string{slots[0].ID, slots[1].ID, slots[2].ID},
		"realm":    realm.Mistral,
	})
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v2/proxy-slots/assign", bytes.NewReader(assignBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("assign status = %d: %s", w.Code, w.Body.String())
	}
	var assignRes struct {
		Updated      int            `json:"updated"`
		Distribution map[string]int `json:"distribution"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &assignRes); err != nil {
		t.Fatal(err)
	}
	if assignRes.Updated != 10 {
		t.Fatalf("updated = %d, want 10", assignRes.Updated)
	}
	for _, sl := range slots[:3] {
		n := assignRes.Distribution[sl.ID]
		if n < 3 || n > 4 {
			t.Fatalf("uneven distribution for %s: %v", sl.ID, assignRes.Distribution)
		}
	}
	// Re-add a legacy proxy on one account so clear is verified on both ProxySlot and ProxyLegacy.
	p.Update("m-a", func(rec *accounts.Record) { rec.ProxyLegacy = "http://legacy-direct:8080" })

	// Clear all mistral proxies (both ProxySlot and ProxyLegacy).
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v2/proxy-slots/clear", strings.NewReader(`{"realm":"mistral"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("clear status = %d: %s", w.Code, w.Body.String())
	}
	for _, a := range p.All() {
		rec := a.Record()
		if rec.Realm == realm.Mistral && (rec.ProxySlot != "" || rec.ProxyLegacy != "") {
			t.Fatalf("mistral account %s still has proxy: slot=%q legacy=%q", rec.UID, rec.ProxySlot, rec.ProxyLegacy)
		}
		if rec.Realm == realm.Intl && (rec.ProxySlot != slots[0].ID || rec.ProxyLegacy != "http://keep-me:8080") {
			t.Fatalf("intl account should be untouched: slot=%q legacy=%q", rec.ProxySlot, rec.ProxyLegacy)
		}
	}
}

func TestPushAPIAndPerModelImageLimit(t *testing.T) {
	t.Cleanup(func() { realm.SetCustomChannels(nil) })
	dir := t.TempDir()
	st := settings.Open(dir)
	p := pool.New(nil)
	up := upstream.NewManager(upstream.DefaultTimeouts())
	oc := &ops.Client{Pool: p, Settings: st}
	accAPI := &Accounts{Pool: p, Store: st, Today: &Today{}, Ops: oc}
	ccAPI := &CustomChannels{Store: st, Pool: p, Up: up}
	opAPI := &Operations{Ops: oc, Pool: p, Push: accAPI.PushHandler()}
	mux := http.NewServeMux()
	pass := func(h http.Handler) http.Handler { return h }
	accAPI.Register(mux, pass)
	ccAPI.Register(mux, pass)
	opAPI.Register(mux, pass)

	// Create custom channel.
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v2/custom-channels", strings.NewReader(`{
		"id":"zako","name":"Zako","default_inflight":10,"max_request_images":0,
		"models":[{"id":"zako-pro"},{"id":"zako-vision"}]
	}`)))
	if w.Code != http.StatusCreated {
		t.Fatalf("create custom channel: %d %s", w.Code, w.Body.String())
	}

	// Set per-model image limit via dedicated PATCH endpoint.
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/api/v2/custom-channels/zako/models/image-limit",
		strings.NewReader(`{"model":"zako-vision","max_request_images":3}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("patch model image limit: %d %s", w.Code, w.Body.String())
	}
	ch, _ := st.CustomChannel("zako")
	if ch.MaxImagesFor("zako-vision") != 3 || ch.MaxImagesFor("zako-pro") != 0 {
		t.Fatalf("per-model image limit mismatch: vision=%d pro=%d", ch.MaxImagesFor("zako-vision"), ch.MaxImagesFor("zako-pro"))
	}

	// 1. Push plain-text URL----KEY lines with ?realm=zako (loopback auth when no keys exist).
	req := httptest.NewRequest(http.MethodPost, "/api/v2/accounts/push?realm=zako",
		strings.NewReader("https://zako.example----sk-push-1\nhttps://zako.example----sk-push-2\n"))
	req.RemoteAddr = "127.0.0.1:12345"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"count":2`) {
		t.Fatalf("push text lines failed: %d %s", w.Code, w.Body.String())
	}

	// 2. Push JSON envelope with {"realm":"zako","document":"..."}.
	req = httptest.NewRequest(http.MethodPost, "/api/v2/accounts/push",
		strings.NewReader(`{"realm":"zako","document":"https://zako.example----sk-push-3"}`))
	req.RemoteAddr = "127.0.0.1:12345"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"count":1`) {
		t.Fatalf("push JSON envelope failed: %d %s", w.Code, w.Body.String())
	}

	// 3. Push single custom account JSON object without uid.
	req = httptest.NewRequest(http.MethodPost, "/api/v2/accounts/push",
		strings.NewReader(`{"realm":"zako","url":"https://zako.example","key":"sk-push-4","max_inflight":7}`))
	req.RemoteAddr = "127.0.0.1:12345"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"count":1`) {
		t.Fatalf("push single custom object failed: %d %s", w.Code, w.Body.String())
	}
	if p.Len() != 4 {
		t.Fatalf("expected 4 accounts in pool after pushes, got %d", p.Len())
	}
}
