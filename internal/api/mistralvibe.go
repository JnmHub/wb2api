package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
	"wb2api/internal/upstream/mistralvibe"
)

type vibeWindow struct {
	Name, Unit, ResetsAt string
	Limit, Amount        float64
	Aside                bool
}

type vibeUsage struct {
	Plan, Error string
	Windows     []vibeWindow
	API, Vibe   *vibeWindow
}

func (w *vibeWindow) detail() *mistral.BudgetDetail {
	if w == nil || w.Limit <= 0 {
		return nil
	}
	d := &mistral.BudgetDetail{InitialBudget: w.Limit, UsagePercentage: 100 * w.Amount / w.Limit, UsedUSD: w.Amount,
		RemainingUSD: max(0.0, w.Limit-w.Amount), Currency: w.Unit, ResetAt: w.ResetsAt, PaygEnabled: &w.Aside}
	if t, err := time.Parse(time.RFC3339, w.ResetsAt); err == nil {
		d.ResetUnix = t.Unix()
	}
	return d
}

func (u vibeUsage) credits(now time.Time) (map[string]any, error) {
	if u.Error != "" {
		return nil, errors.New(u.Error)
	}
	if len(u.Windows) == 0 || u.Windows[0].Limit <= 0 {
		return nil, errors.New("Mistral 未返回当前账号的月额度")
	}
	w := u.Windows[0]
	platform := "Vibe"
	if strings.HasPrefix(w.Name, "API") {
		platform = "Studio API"
	}
	c := map[string]any{
		"source": realm.MistralVibe, "platform": platform, "plan": u.Plan, "unit": w.Unit,
		"total": w.Limit, "used": w.Amount, "remain": max(0.0, w.Limit-w.Amount),
		"reset": w.ResetsAt, "payg": w.Aside, "updated_at": now.Unix(),
	}
	other, name := u.API, "Studio API"
	if platform == "Studio API" {
		other, name = u.Vibe, "Vibe"
	}
	if other != nil && other.Limit > 0 {
		c["other_budget"] = map[string]any{"platform": name, "unit": other.Unit, "total": other.Limit, "remain": max(0.0, other.Limit-other.Amount), "reset": other.ResetsAt, "payg": other.Aside}
	}
	return c, nil
}

func refreshVibeCredits(ctx context.Context, p *pool.Pool, acc *pool.Account, persist func(*accounts.Record) error) (map[string]any, error) {
	return refreshVibeAccount(ctx, p, acc, persist, nil)
}

func refreshVibeAccount(ctx context.Context, p *pool.Pool, acc *pool.Account, persist func(*accounts.Record) error, direct *mistral.Client) (map[string]any, error) {
	if acc.Proxy() != "" {
		return nil, errors.New("Vibe 暂不支持独立代理，无法查询额度")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	observed := acc.Record()
	var usage vibeUsage
	if err := mistralvibe.JSON(ctx, "usage", observed.AccessToken, nil, &usage); err != nil {
		return nil, err
	}
	credits, err := usage.credits(time.Now())
	if err != nil {
		return nil, err
	}
	for _, k := range []string{"studio_uid", "studio_status", "studio_retry_at"} {
		if v, ok := observed.Credits[k]; ok {
			credits[k] = v
		}
	}
	if vibeCandidate(acc) {
		linkVibeStudio(ctx, p, acc, observed, usage, credits, direct, persist)
	}
	if err := p.SaveVibeCredits(acc, observed, credits, persist); err != nil {
		return nil, err
	}
	return credits, nil
}

func warmVibe(ctx context.Context, acc *pool.Account) error {
	if !acc.Enabled() || acc.Proxy() != "" {
		return errors.New("预热需要已启用且未设置独立代理的 Vibe 账号")
	}
	ctx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	var out struct{ Ready bool }
	if err := mistralvibe.JSON(ctx, "prewarm", acc.Record().AccessToken, nil, &out); err != nil {
		return err
	}
	if !out.Ready {
		return errors.New("ACP 进程已满，请稍后再试")
	}
	return nil
}

// Coalesce imports into scans. Each worker processes accounts serially, so a
// slow CLI install never queues billing behind it or starts a burst of CLIs.
type VibeMaintenance struct {
	accounts   *Accounts
	warm, bill chan struct{}
}

func NewVibeMaintenance(a *Accounts) *VibeMaintenance {
	return &VibeMaintenance{accounts: a, warm: make(chan struct{}, 1), bill: make(chan struct{}, 1)}
}

func (m *VibeMaintenance) Notify() {
	for _, ch := range []chan struct{}{m.warm, m.bill} {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func vibeCandidate(acc *pool.Account) bool {
	return acc.Realm == realm.MistralVibe && acc.Enabled() && acc.Record().TasksOn() && acc.Record().AccessToken != "" && acc.Proxy() == ""
}

func (m *VibeMaintenance) RunWarmup(ctx context.Context) {
	limit := 2
	if n, err := strconv.Atoi(os.Getenv("WB_VIBE_PREWARM_ACCOUNTS")); err == nil && n >= 0 {
		limit = n
	}
	if limit == 0 {
		return
	}
	seen := map[string]bool{}
	for {
		remaining := limit
		for _, acc := range m.accounts.Pool.All() {
			if ctx.Err() != nil {
				return
			}
			if !vibeCandidate(acc) || seen[acc.UID] {
				continue
			}
			seen[acc.UID] = true
			if remaining <= 0 {
				continue
			}
			remaining--
			if err := warmVibe(ctx, acc); err != nil && ctx.Err() == nil {
				slog.Warn("Vibe prewarm failed", "account", acc.UID, "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-m.warm:
		}
	}
}

func (m *VibeMaintenance) RunBilling(ctx context.Context) {
	a := m.accounts
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	seen := map[string]bool{}
	for {
		for _, acc := range a.Pool.All() {
			if ctx.Err() != nil {
				return
			}
			if !vibeCandidate(acc) || seen[acc.UID] {
				continue
			}
			seen[acc.UID] = true
			var direct *mistral.Client
			if a.Store == nil || a.Store.VibeStudioFallback() {
				direct = mistral.New(nil)
			}
			if _, err := refreshVibeAccount(ctx, a.Pool, acc, a.Persist, direct); err != nil && ctx.Err() == nil {
				slog.Warn("Vibe billing refresh failed", "account", acc.UID, "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-m.bill:
		case <-ticker.C:
			clear(seen)
		}
	}
}

func vibeCreditAction(ctx context.Context, o *Operations, acc *pool.Account) map[string]any {
	c, err := refreshVibeCredits(ctx, o.Pool, acc, o.Persist)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	return map[string]any{"ok": true, "credits": c, "msg": fmt.Sprintf("%s 月额度剩余 %.2f / %.2f %s", c["platform"], c["remain"], c["total"], c["unit"])}
}

func (o *Operations) vibeLogin(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
	in := struct {
		State string `json:"state"`
		Key   string `json:"key"`
		Name  string `json:"name"`
	}{State: r.URL.Query().Get("state")}
	if r.Method == http.MethodPost && r.ContentLength != 0 && !decode(w, r, &in) {
		return
	}
	ctx := r.Context()
	switch path {
	case "start", "cancel":
		var out map[string]any
		if err := mistralvibe.JSON(ctx, path, "", in, &out); err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		writeJSON(w, 200, out)
		return
	case "poll":
		var poll struct{ Status, Key, Message string }
		if err := mistralvibe.JSON(ctx, "poll", "", in, &poll); err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		if poll.Status != "ok" {
			writeJSON(w, 200, map[string]string{"status": poll.Status, "message": poll.Message})
			return
		}
		in.Key = poll.Key
	case "import":
		if !mistral.LooksLikeKey(in.Key) {
			writeErr(w, 400, "invalid Vibe key")
			return
		}
		var installed any
		if err := mistralvibe.JSON(ctx, "install", "", nil, &installed); err != nil {
			writeErr(w, 502, err.Error())
			return
		}
	default:
		writeErr(w, 404, "unknown Vibe operation")
		return
	}
	key := mistral.StripBearer(in.Key)
	if !mistral.LooksLikeKey(key) {
		writeErr(w, 400, "invalid Vibe key")
		return
	}
	uid := "vibe-" + mistral.Fingerprint(key)
	if o.Pool.Get(uid) == nil {
		rec := &accounts.Record{UID: uid, Realm: realm.MistralVibe, Platform: "ACP", Source: "mistral-vibe", AccessToken: key, Enabled: true, Weight: 1, Nickname: firstNonEmpty(strings.TrimSpace(in.Name), "Mistral Vibe "+uid[5:11]), AddedAt: float64(time.Now().Unix())}
		if o.Persist != nil {
			if err := o.Persist(rec); err != nil {
				writeErr(w, 500, "could not save Vibe account")
				return
			}
		}
		o.Pool.Add(rec)
		if o.Vibe != nil {
			o.Vibe.Notify()
		}
	}
	if path == "poll" {
		// Consume the temporary credential only after the durable write succeeds.
		var discarded any
		_ = mistralvibe.JSON(ctx, "cancel", "", map[string]string{"state": in.State}, &discarded)
	}
	writeJSON(w, 200, map[string]any{"status": "ok", "ok": true, "uid": uid})
}
