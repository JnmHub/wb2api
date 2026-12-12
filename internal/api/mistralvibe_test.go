package api

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream/mistralvibe"
)

func requireVibeNode(t *testing.T) {
	t.Helper()
	if err := exec.CommandContext(t.Context(), "node", "-e", "process.exit(parseInt(process.versions.node) >= 22 ? 0 : 1)").Run(); err != nil {
		t.Skip("requires Node.js 22+")
	}
}

func TestVibePrewarmActionReusesSession(t *testing.T) {
	requireVibeNode(t)
	dir := t.TempDir()
	stub, err := filepath.Abs("../upstream/mistralvibe/testdata/stub.mjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stub); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "calls")
	t.Setenv("LOCALAPPDATA", dir)
	t.Setenv("XDG_DATA_HOME", dir)
	t.Setenv("VIBE_ACP_PATH", stub)
	t.Setenv("ACP_TEST_LOG", log)
	defer mistralvibe.Close()
	rec := &accounts.Record{UID: "vibe-test", Realm: realm.MistralVibe, AccessToken: "test", Enabled: true, Weight: 1}
	o := &Operations{Pool: pool.New([]*accounts.Record{rec})}
	request := httptest.NewRequest(http.MethodPost, "/api/v2/accounts/vibe-test/actions/prewarm", nil)
	request.SetPathValue("uid", rec.UID)
	request.SetPathValue("name", "prewarm")
	w := httptest.NewRecorder()
	o.action(w, request)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatal(w.Body.String())
	}
	var reply struct {
		StopReason string `json:"stop_reason"`
	}
	if err := mistralvibe.JSON(t.Context(), "messages", rec.AccessToken, map[string]any{"messages": []map[string]string{{"role": "user", "content": "hello"}}}, &reply); err != nil || reply.StopReason != "end_turn" {
		t.Fatalf("reply: %+v, %v", reply, err)
	}
	if calls, err := os.ReadFile(log); err != nil || string(calls) != "initialize\nsession/new\nsession/prompt\n" {
		t.Fatalf("calls: %q, %v", calls, err)
	}
}

func TestVibeBillingRefreshAndDisplay(t *testing.T) {
	requireVibeNode(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch r.URL.Path {
		case "/vibe/whoami":
			io.WriteString(w, `{"plan_type":"`+kind+`"}`)
		case "/billing/budget":
			io.WriteString(w, `{"vibe_budget":{"initial_budget":300,"usage_percentage":25,"currency":"usd","reset_at":"2027-01-01T00:00:00Z"},"api_budget":{"initial_budget":30,"usage_percentage":110,"currency":"eur"}}`)
		case "/billing/subscription":
			io.WriteString(w, `{"plan_name":"INDIVIDUAL","payg_enabled":true,"vibe_payg_enabled":false}`)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	t.Setenv("VIBE_BRIDGE_CONSOLE", server.URL)
	t.Setenv("VIBE_BRIDGE_BILLING", server.URL)
	defer mistralvibe.Close()
	rec := &accounts.Record{UID: "vibe-1", Realm: realm.MistralVibe, AccessToken: "chat", Enabled: true, Weight: 1}
	p := pool.New([]*accounts.Record{rec})
	var saved *accounts.Record
	a := &Accounts{Pool: p, Today: &Today{}, Persist: func(r *accounts.Record) error { saved = r; return nil }}
	acc := p.Get(rec.UID)
	if _, err := refreshVibeCredits(t.Context(), p, acc, a.Persist); err != nil {
		t.Fatal(err)
	}
	if saved == nil || saved.Credits["remain"] != 225.0 {
		t.Fatalf("persisted: %+v", saved)
	}
	now := time.Now()
	for _, detail := range []bool{false, true} {
		c := a.view(acc, now, detail)["credits"].(map[string]any)
		if c["platform"] != "Vibe" || c["unit"] != "USD" || c["plan"] != "Pro" || c["remain"] != 225.0 || c["payg"] != false || c["reset"] != "2027-01-01T00:00:00.000Z" || c["updated_at"] == nil {
			t.Fatalf("credits: %+v", c)
		}
	}
	if row := a.buildRealmRows(now, nil)[0]; !row.BalanceKnown || row.MonthlyLimit != 300 || row.Remain != 225 || row.Available != 225 || row.BudgetCount != 1 {
		t.Fatalf("row: %+v", row)
	}
	p.Add(&accounts.Record{UID: "vibe-2", Realm: realm.MistralVibe, AccessToken: "api", Enabled: true, Weight: 1})
	studio := p.Get("vibe-2")
	c, err := refreshVibeCredits(t.Context(), p, studio, nil)
	if err != nil || c["platform"] != "Studio API" || c["remain"] != 0.0 || c["payg"] != true || !studio.Ready("", now) || studio.State(now) != pool.StatusReady {
		t.Fatalf("Studio: %+v %v", c, err)
	}
	if row := a.buildRealmRows(now, nil)[0]; row.BalanceKnown || row.Remain != 0 || row.Unit != "多币种" {
		t.Fatalf("mixed currencies added: %+v", row)
	}
}

func TestVibeBillingPreservesEditsAndLastGoodBalance(t *testing.T) {
	r := &accounts.Record{UID: "vibe-a", Realm: realm.MistralVibe, AccessToken: "chat", Enabled: true, Weight: 1}
	p := pool.New([]*accounts.Record{r})
	a := p.Get(r.UID)
	p.Update(r.UID, func(next *accounts.Record) { next.Note = "edited" })
	if err := p.SaveVibeCredits(a, r, map[string]any{"remain": 0.0}, nil); err != nil {
		t.Fatal(err)
	}
	if a.Record().Note != "edited" || a.Ready("", time.Now()) || a.State(time.Now()) != pool.StatusNoCredit {
		t.Fatal("expected preserved edit and exhausted account")
	}
	err := p.SaveVibeCredits(a, r, map[string]any{"remain": 1.0}, func(*accounts.Record) error { return io.ErrShortWrite })
	if !errors.Is(err, io.ErrShortWrite) || a.Record().Credits["remain"] != 0.0 {
		t.Fatal("failed save replaced cached balance")
	}
	err = p.SaveVibeCredits(a, r, map[string]any{"remain": 2.0}, func(next *accounts.Record) error {
		reloaded := *next
		reloaded.Note = "merged by store"
		p.ApplyChanges([]*accounts.Record{&reloaded}, nil)
		return nil
	})
	if err != nil || a.Record().Note != "merged by store" || !a.Ready("", time.Now()) {
		t.Fatal("save lost shared-store reconciliation")
	}
	p.Update(r.UID, func(next *accounts.Record) { next.AccessToken = "new" })
	if err := p.SaveVibeCredits(a, r, nil, nil); !errors.Is(err, accounts.ErrConflict) {
		t.Fatal("accepted stale billing response")
	}
}

func TestVibeInflightRespectsProcessLimit(t *testing.T) {
	t.Setenv("VIBE_BRIDGE_MAX_PROCS", "3")
	st := settings.Open(t.TempDir())
	rec := &accounts.Record{Realm: realm.MistralVibe}
	for _, n := range []int{0, 10, 2} {
		if _, err := st.SetChannelInflight(map[string]*int{rec.Realm: &n}); err != nil {
			t.Fatal(err)
		}
		want := 3
		if n == 2 {
			want = 2
		}
		if st.EffectiveChannelInflight(rec.Realm, 8) != want || st.EffectiveAccountInflight(rec, 8) != want {
			t.Fatalf("wrong cap with channel override %d", n)
		}
	}
	rec.MaxInflight = 9
	if st.EffectiveAccountInflight(rec, 8) != 3 {
		t.Fatal("override escaped process cap")
	}
	rec.MaxInflight = 1
	if st.EffectiveAccountInflight(rec, 8) != 1 {
		t.Fatal("smaller account override ignored")
	}
}
