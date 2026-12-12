package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
)

// Only the serial maintenance worker creates links. A billing permission or a
// readable catalogue alone is not evidence of Studio inference permission.
func linkVibeStudio(ctx context.Context, p *pool.Pool, acc *pool.Account, observed *accounts.Record, usage vibeUsage, credits map[string]any, direct *mistral.Client, persist func(*accounts.Record) error) {
	key := observed.AccessToken
	uid := mistralUID(key)
	now := time.Now()
	api := usage.API.detail()
	snap := &mistral.BudgetSnapshot{API: api, Vibe: usage.Vibe.detail(), PlanName: usage.Plan}
	if existing := p.Get(uid); existing != nil {
		rec := existing.Record()
		if existing.Realm != realm.Mistral || rec.AccessToken != key || pool.MistralScope(rec) != mistral.ScopeStudio {
			delete(credits, "studio_uid")
			credits["studio_status"] = "已有同名账号或其他额度绑定"
			return
		}
		credits["studio_uid"], credits["studio_status"] = uid, "已关联"
		if !existing.Enabled() {
			credits["studio_status"] = "已停用"
		} else if mistral.RejectedReason(rec) != "" {
			credits["studio_status"] = "直连受限"
		} else if rec.Source == mistral.VibeLinkSource && api != nil {
			// The same billing response feeds both cards and the direct picker.
			err := pool.SaveMistralUpdate(p, existing, rec, persist, func(cur *accounts.Record) *accounts.Record {
				return mistral.ApplyBudgetSnapshot(cur, snap, now)
			})
			if err != nil {
				credits["studio_status"] = "直连额度同步失败"
			} else if pool.MistralKeyUsable(existing.Record()) {
				existing.ReviveBalanceCooldown()
			}
		}
		return
	}
	if direct == nil {
		return
	}
	if credits["studio_uid"] == uid {
		// Respect an explicit deletion rather than recreating a paid route.
		credits["studio_status"] = "已移除"
		return
	}
	if api == nil || api.RemainingUSD <= 0 {
		credits["studio_status"] = "等待 Studio 套餐可用"
		return
	}
	if retry, ok := numberOf(credits["studio_retry_at"]); ok && int64(retry) > now.Unix() {
		return
	}
	credits["studio_status"] = "直连未验证，稍后重试"
	credits["studio_retry_at"] = float64(now.Add(time.Hour).Unix())
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	models, err := direct.Models(ctx, key)
	if err != nil {
		return
	}
	ids := make([]string, 0, len(models))
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	model := ""
	for _, id := range []string{mistral.ProbeModel, "devstral-latest", "mistral-medium-latest", "mistral-medium-3.5", "mistral-large-4", "mistral-large-4-0"} {
		if slices.Contains(ids, id) {
			model = id
			break
		}
	}
	if model == "" {
		for _, entry := range models {
			if entry.CompletionChat {
				model = entry.ID
				break
			}
		}
	}
	if model == "" {
		credits["studio_status"] = "未找到可验证的对话模型"
		return
	}
	valid := func() bool {
		return ctx.Err() == nil && p.Get(acc.UID) == acc && vibeCandidate(acc) && acc.Record().AccessToken == key && p.Get(uid) == nil
	}
	if !valid() {
		return
	}
	body, _ := json.Marshal(map[string]any{"model": model, "max_tokens": 1, "stream": false, "messages": []map[string]string{{"role": "user", "content": "Hi"}}})
	resp, err := direct.Do(ctx, http.MethodPost, direct.Base+mistral.ChatPath, mistral.ChatHeaders(key, ""), body)
	if err != nil {
		return
	}
	choices, _ := resp.Raw["choices"].([]any)
	if resp.Status != http.StatusOK || len(choices) == 0 {
		if resp.Unauthorized() {
			credits["studio_status"] = "Studio 拒绝直连"
			credits["studio_retry_at"] = float64(now.Add(24 * time.Hour).Unix())
		}
		return
	}
	if !valid() {
		return
	}
	rec := &accounts.Record{UID: uid, Realm: realm.Mistral, Platform: realm.Mistral, Source: mistral.VibeLinkSource,
		Nickname: observed.Nickname + " · Studio", Enabled: true, TasksEnabled: true, Weight: 1, AddedAt: float64(now.Unix())}
	rec = mistral.AdoptKey(rec, key, mistral.ScopeStudio, api.InitialBudget)
	rec = mistral.WithMistralFields(rec, func(f map[string]any) { f["vibeUID"] = acc.UID })
	rec = mistral.WithModels(rec, ids, now)
	rec = mistral.ApplyBudgetSnapshot(rec, snap, now)
	if persist != nil && persist(rec) != nil {
		credits["studio_status"] = "关联账号保存失败"
		return
	}
	p.Add(rec)
	delete(credits, "studio_retry_at")
	credits["studio_uid"], credits["studio_status"] = uid, "已关联"
}
