package openai

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"wb2api/internal/debuglog"
	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream"
)

func TestDebugModeCapturesOnlyDebugKey(t *testing.T) {
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"cmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello debug\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"cmpl-1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer upSrv.Close()

	st := settings.Open(t.TempDir())
	if _, err := st.SetPrompt(map[string]any{
		"rules": []map[string]any{
			{
				"id":      "r1",
				"realm":   realm.Intl,
				"mode":    "custom",
				"content": "CUSTOM_SYSTEM_PROMPT",
				"enabled": true,
			},
		},
	}); err != nil {
		t.Fatalf("SetPrompt: %v", err)
	}
	trueVal := true
	falseVal := false
	dbgName, normName := "debug-key", "normal-key"
	dbgSecret, normSecret := "wb-debug-secret-1234", "wb-normal-secret-5678"
	dbgKey, err := st.CreateKey(settings.KeyInput{Name: &dbgName, Key: &dbgSecret, Debug: &trueVal})
	if err != nil {
		t.Fatalf("CreateKey debug: %v", err)
	}
	if _, err := st.CreateKey(settings.KeyInput{Name: &normName, Key: &normSecret, Debug: &falseVal}); err != nil {
		t.Fatalf("CreateKey normal: %v", err)
	}

	p := pool.New([]*accounts.Record{
		{UID: "acc-1", Nickname: "acct-one", Realm: realm.Intl, AccessToken: "tok-secret-value", Enabled: true},
	})
	dbgStore := debuglog.New(20)
	h := &Handler{
		Pool:             p,
		Up:               upstream.NewManager(upstream.DefaultTimeouts()),
		Settings:         st,
		UpstreamOverride: upSrv.URL,
		DebugLog:         dbgStore,
	}

	reqBody := `{"model":"glm-5","stream":true,"messages":[{"role":"system","content":"AGENT_SYS"},{"role":"user","content":"hi there"}]}`

	// 1. Non-debug key must NOT record anything.
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(reqBody))
	req1.Header.Set("Authorization", "Bearer "+normSecret)
	req1.Header.Set("Content-Type", "application/json")
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("normal key status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if _, total := dbgStore.List(debuglog.Query{}); total != 0 {
		t.Fatalf("expected 0 debug entries for non-debug key, got %d", total)
	}

	// 2. Debug key records client request, prompt rule trace, upstream request (uncompressed), and upstream response.
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(reqBody))
	req2.Header.Set("Authorization", "Bearer "+dbgSecret)
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("debug key status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	list, total := dbgStore.List(debuglog.Query{})
	if total != 1 || len(list) != 1 {
		t.Fatalf("expected 1 debug entry, got total=%d", total)
	}
	entry, ok := dbgStore.Get(list[0].ID)
	if !ok {
		t.Fatalf("Get(%d) failed", list[0].ID)
	}
	if entry.KeyID != dbgKey.ID || entry.KeyName != dbgName {
		t.Fatalf("unexpected key metadata: %+v", entry)
	}
	if entry.Prompt == nil || entry.Prompt.Mode != "custom" || !entry.Prompt.FromRule || !entry.Prompt.Replaced {
		t.Fatalf("unexpected prompt trace: %+v", entry.Prompt)
	}
	if !strings.Contains(entry.ClientBody, "AGENT_SYS") {
		t.Fatalf("client body missing original system prompt: %s", entry.ClientBody)
	}
	if strings.Contains(entry.ClientHeaders["Authorization"], dbgSecret) {
		t.Fatalf("client Authorization header was not redacted: %q", entry.ClientHeaders["Authorization"])
	}
	if len(entry.Attempts) != 1 {
		t.Fatalf("expected 1 upstream attempt, got %d", len(entry.Attempts))
	}
	att := entry.Attempts[0]
	if att.Status != http.StatusOK {
		t.Fatalf("attempt status=%d, want 200", att.Status)
	}
	if !strings.Contains(att.RequestBody, "CUSTOM_SYSTEM_PROMPT") {
		t.Fatalf("upstream request body should contain replaced prompt, got: %s", att.RequestBody)
	}
	if strings.Contains(att.RequestBody, "AGENT_SYS") {
		t.Fatalf("upstream request body should NOT contain replaced AGENT_SYS, got: %s", att.RequestBody)
	}
	if !strings.Contains(att.ResponseBody, "hello debug") {
		t.Fatalf("upstream response body missing streamed content, got: %s", att.ResponseBody)
	}

	// 3. Even when auth_disabled=true, a presented valid debug key (including
	// lowercase "bearer ") must still be identified so debug logs & key-scoped
	// prompt rules continue to apply.
	if err := st.SetSwitch("auth_disabled", true); err != nil {
		t.Fatalf("SetSwitch auth_disabled: %v", err)
	}
	req3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(reqBody))
	req3.Header.Set("Authorization", "bearer "+dbgSecret)
	req3.Header.Set("Content-Type", "application/json")
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("auth_disabled debug key status=%d body=%s", rec3.Code, rec3.Body.String())
	}
	if _, total := dbgStore.List(debuglog.Query{KeyID: dbgKey.ID}); total != 2 {
		t.Fatalf("expected 2 debug entries after auth_disabled request with valid key, got %d", total)
	}
	for _, tc := range []struct {
		terms string
		want  int
	}{{"CUSTOM_SYSTEM_PROMPT\nhello debug", 2}, {"HI THERE", 3}, {"", 4}} {
		if err := st.Update(func(d settings.Doc) error { d["debug_capture_keywords"] = tc.terms; return nil }); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
		r.Header.Set("Authorization", "Bearer "+dbgSecret)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		list, total := dbgStore.List(debuglog.Query{})
		if w.Code != 200 || total != tc.want {
			t.Fatalf("filter %q: HTTP %d, %d records", tc.terms, w.Code, total)
		}
		if tc.want == 3 {
			e, _ := dbgStore.Get(list[0].ID)
			if len(e.MatchedPassages) != 1 || e.MatchedPassages[0] != "hi there" {
				t.Fatal(e.MatchedPassages)
			}
		}
	}
}
