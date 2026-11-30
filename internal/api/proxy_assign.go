package api

import (
	"math/rand/v2"
	"net/http"
	"strings"

	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
)

// assignProxies randomly shuffles all accounts of a target channel and
// distributes the selected proxy slots evenly across them.
func (a *Accounts) assignProxies(w http.ResponseWriter, r *http.Request) {
	var in struct {
		SlotIDs []string `json:"slot_ids"`
		Realm   string   `json:"realm"`
	}
	if !readBody(w, r, &in) {
		return
	}
	rl := strings.ToLower(strings.TrimSpace(in.Realm))
	if !realm.Valid(rl) {
		writeErr(w, http.StatusBadRequest, "请选择有效的目标渠道")
		return
	}
	if a.Store == nil {
		writeErr(w, http.StatusServiceUnavailable, "设置存储不可用")
		return
	}
	known := map[string]bool{}
	enabled := map[string]bool{}
	for _, sl := range a.Store.ProxySlots() {
		known[sl.ID] = true
		enabled[sl.ID] = sl.Enabled
	}
	seen := map[string]bool{}
	slotIDs := make([]string, 0, len(in.SlotIDs))
	for _, raw := range in.SlotIDs {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		if !known[id] {
			writeErr(w, http.StatusBadRequest, "未知的代理槽: "+id)
			return
		}
		if !enabled[id] {
			writeErr(w, http.StatusBadRequest, "代理槽 "+id+" 已停用，请先启用或取消勾选")
			return
		}
		seen[id] = true
		slotIDs = append(slotIDs, id)
	}
	if len(slotIDs) == 0 {
		writeErr(w, http.StatusBadRequest, "请至少选择一个代理槽")
		return
	}
	var uids []string
	for _, acc := range a.Pool.All() {
		if acc != nil && acc.Realm == rl {
			uids = append(uids, acc.UID)
		}
	}
	if len(uids) == 0 {
		writeErr(w, http.StatusBadRequest, "该渠道下没有可分配的账号")
		return
	}
	rand.Shuffle(len(uids), func(i, j int) {
		uids[i], uids[j] = uids[j], uids[i]
	})
	dist := make(map[string]int, len(slotIDs))
	for _, id := range slotIDs {
		dist[id] = 0
	}
	updated, failed := 0, 0
	for i, uid := range uids {
		targetSlot := slotIDs[i%len(slotIDs)]
		rec, ok := a.Pool.Update(uid, func(rec *accounts.Record) {
			rec.ProxySlot = targetSlot
			rec.ProxyLegacy = ""
		})
		if !ok {
			failed++
			continue
		}
		if err := a.save(rec); err != nil {
			failed++
			continue
		}
		dist[targetSlot]++
		updated++
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"realm":        rl,
		"total":        len(uids),
		"updated":      updated,
		"failed":       failed,
		"distribution": dist,
	})
}

// clearChannelProxies clears both proxySlot and legacy proxy URL on every
// account in the target channel so they return to direct connections.
func (a *Accounts) clearChannelProxies(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Realm string `json:"realm"`
	}
	if !readBody(w, r, &in) {
		return
	}
	rl := strings.ToLower(strings.TrimSpace(in.Realm))
	if !realm.Valid(rl) {
		writeErr(w, http.StatusBadRequest, "请选择有效的目标渠道")
		return
	}
	total, cleared, failed := 0, 0, 0
	for _, acc := range a.Pool.All() {
		if acc == nil || acc.Realm != rl {
			continue
		}
		total++
		cur := acc.Record()
		if cur == nil || (cur.ProxySlot == "" && cur.ProxyLegacy == "") {
			continue
		}
		rec, ok := a.Pool.Update(acc.UID, func(rec *accounts.Record) {
			rec.ProxySlot = ""
			rec.ProxyLegacy = ""
		})
		if !ok {
			failed++
			continue
		}
		if err := a.save(rec); err != nil {
			failed++
			continue
		}
		cleared++
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"realm":   rl,
		"total":   total,
		"cleared": cleared,
		"failed":  failed,
	})
}
