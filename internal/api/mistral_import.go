package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
)

// The mistral channel is one API key per account: there is no OAuth, no device
// grant and no identity upstream, so "add account" is a paste-a-key form. The
// endpoint below is the only way the panel creates one, and it is deliberately
// the same shape as the raccoon paste flow (POST /api/v2/<channel>/accounts/import).

// mistralImportInput is the JSON body of POST /api/v2/mistral/accounts/import.
//
//	{"key":"mstrl_...","scope":"vibe"|"studio"|"", "name":"work", "faceUsd":300}
//
// scope="" leaves the budget unbound (fall through Vibe -> Studio); faceUsd=0
// takes the channel default for the resolved scope.
type mistralImportInput struct {
	Key     string  `json:"key"`
	Scope   string  `json:"scope"`
	Name    string  `json:"name"`
	Account string  `json:"account"`
	FaceUSD float64 `json:"faceUsd"`
}

// mistralImportAccount stores one API key as a mistral account, probes its
// catalogue and plan once, and answers with the record the panel then shows.
func (o *Operations) mistralImportAccount(w http.ResponseWriter, r *http.Request) {
	var in mistralImportInput
	if !decode(w, r, &in) {
		return
	}
	key := mistral.StripBearer(in.Key)
	if key == "" {
		writeErr(w, http.StatusBadRequest, "缺少 mistral API Key")
		return
	}
	if !mistral.LooksLikeKey(key) {
		writeErr(w, http.StatusBadRequest, "mistral API Key 格式无效（不接受 JWT）")
		return
	}
	scope := mistral.ScopeName(in.Scope)
	if strings.TrimSpace(in.Scope) != "" && scope == "" {
		writeErr(w, http.StatusBadRequest, "scope 只能是 vibe、studio 或留空")
		return
	}
	// An unbound key still needs a budget for the panel's bar: the operator's
	// choice is written into the record, so the pool reads the same budget the
	// panel advertised. mistral.AdoptKey fills the scope and the face value in
	// one place.
	face := in.FaceUSD

	sum := sha256.Sum256([]byte(key))
	uid := "ms-" + hex.EncodeToString(sum[:8])
	rec := &accounts.Record{
		UID:          uid,
		Realm:        realm.Mistral,
		Platform:     realm.Mistral,
		Nickname:     firstNonEmpty(strings.TrimSpace(in.Name), mistral.KeyLabel(key)),
		AccessToken:  key,
		ExpiresAt:    0,
		Source:       "mistral-import",
		AddedAt:      float64(time.Now().Unix()),
		Enabled:      true,
		Weight:       1,
		TasksEnabled: true,
	}
	rec = mistral.AdoptKey(rec, key, scope, face)
	if account := strings.TrimSpace(in.Account); account != "" {
		rec = mistral.WithMistralFields(rec, func(fields map[string]any) {
			fields["account"] = account
		})
	}

	// Re-importing the same key must refresh, not duplicate: the uid is derived
	// from the key, so the pool's existing record is reused and only the
	// credential-bearing fields are replaced.
	if acc := o.Pool.Get(uid); acc != nil {
		prev := acc.Record()
		if prev == nil || !realm.IsMistral(prev.Realm) {
			writeErr(w, http.StatusConflict, "该 Key 的账号 ID 与另一个渠道的账号冲突")
			return
		}
		next := mistral.AdoptKey(prev, key, scope, face)
		if strings.TrimSpace(in.Name) != "" || next.Nickname == "" {
			next.Nickname = firstNonEmpty(strings.TrimSpace(in.Name), prev.Nickname)
		}
		next.ExpiresAt, next.Source = 0, "mistral-import"
		// A fresh key on the same record clears the old key's rejection.
		next = mistral.WithRejection(next, "", time.Now())
		rec = next
	}

	if o.Persist != nil {
		if err := o.Persist(rec); err != nil {
			if errors.Is(err, accounts.ErrConflict) {
				writeErr(w, http.StatusConflict, "账号同时被其它操作修改，请重试")
				return
			}
			writeErr(w, http.StatusInternalServerError, "写入账号失败: "+err.Error())
			return
		}
	}
	if stored := o.Pool.Add(rec); stored != nil {
		// The catalogue is best-effort: a key that cannot list models is still a
		// stored account, and the panel shows the failure next to it.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
		_, _ = discoverMistralList(ctx, stored, o.Persist, o.Mistral)
		cancel()
		if latest := o.Pool.Get(uid); latest != nil {
			rec = latest.Record()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "uid": rec.UID, "nickname": rec.Nickname,
		"scope": mistral.ScopeOfRecord(rec), "face_usd": mistral.FaceUSDOf(rec),
	})
}
