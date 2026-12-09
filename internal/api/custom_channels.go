package api

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/realmswitch"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream"
	"wb2api/internal/upstream/custom"
)

// CustomChannels manages user-defined OpenAI-compatible channels, their model
// discovery (using a random healthy key) and quick single-account creation.
type CustomChannels struct {
	Store   *settings.Store
	Pool    *pool.Pool
	Realm   *realmswitch.Switch
	Up      *upstream.Manager
	Persist func(*accounts.Record) error
	Delete  func(*accounts.Record) error
	OnSync  func()
}

// Register adds custom-channel management routes behind panel auth.
func (c *CustomChannels) Register(mux *http.ServeMux, wrap func(http.Handler) http.Handler) {
	h := func(f http.HandlerFunc) http.Handler { return wrap(f) }
	mux.Handle("GET /api/v2/custom-channels", h(c.list))
	mux.Handle("POST /api/v2/custom-channels", h(c.create))
	mux.Handle("PUT /api/v2/custom-channels/{id}", h(c.update))
	mux.Handle("DELETE /api/v2/custom-channels/{id}", h(c.remove))
	mux.Handle("POST /api/v2/custom-channels/{id}/models/refresh", h(c.refreshModels))
	mux.Handle("PATCH /api/v2/custom-channels/{id}/models/image-limit", h(c.setModelImageLimit))
	mux.Handle("POST /api/v2/custom-channels/{id}/accounts/add", h(c.addAccount))
}

func (c *CustomChannels) accountCount(id string) (total, ready int) {
	if c.Pool == nil {
		return 0, 0
	}
	now := time.Now()
	for _, a := range c.Pool.All() {
		if a == nil || a.Realm != id {
			continue
		}
		total++
		if a.State(now) == pool.StatusReady {
			ready++
		}
	}
	return total, ready
}

func (c *CustomChannels) view(ch settings.CustomChannel) map[string]any {
	total, ready := c.accountCount(ch.ID)
	models := ch.Models
	if models == nil {
		models = []settings.CustomChannelModel{}
	}
	headers := ch.Headers
	if headers == nil {
		headers = map[string]string{}
	}
	modelMaxImages := ch.ModelMaxImages
	if modelMaxImages == nil {
		modelMaxImages = map[string]int{}
	}
	return map[string]any{
		"id":                 ch.ID,
		"name":               ch.Name,
		"enabled":            ch.Enabled,
		"platform_type":      ch.PlatformType,
		"default_base_url":   ch.DefaultBaseURL,
		"default_inflight":   ch.DefaultInflight,
		"max_request_images": ch.MaxRequestImages,
		"model_max_images":   modelMaxImages,
		"headers":            headers,
		"models":             models,
		"models_fetched_at":  ch.ModelsFetchedAt,
		"note":               ch.Note,
		"accounts_total":     total,
		"accounts_ready":     ready,
	}
}

func (c *CustomChannels) list(w http.ResponseWriter, r *http.Request) {
	chs := c.Store.CustomChannels()
	out := make([]map[string]any, 0, len(chs))
	for _, ch := range chs {
		out = append(out, c.view(ch))
	}
	writeJSON(w, http.StatusOK, map[string]any{"channels": out})
}

type customChannelInput struct {
	ID               string                        `json:"id"`
	Name             string                        `json:"name"`
	Enabled          *bool                         `json:"enabled"`
	PlatformType     string                        `json:"platform_type"`
	DefaultBaseURL   string                        `json:"default_base_url"`
	DefaultInflight  int                           `json:"default_inflight"`
	MaxRequestImages int                           `json:"max_request_images"`
	ModelMaxImages   map[string]int                `json:"model_max_images"`
	Headers          map[string]string             `json:"headers"`
	Models           []settings.CustomChannelModel `json:"models"`
	Note             string                        `json:"note"`
}

func (c *CustomChannels) create(w http.ResponseWriter, r *http.Request) {
	var in customChannelInput
	if !decode(w, r, &in) {
		return
	}
	id := strings.ToLower(strings.TrimSpace(in.ID))
	if _, exists := c.Store.CustomChannel(id); exists {
		writeErr(w, http.StatusConflict, "自定义渠道 ID 已存在")
		return
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	saved, err := c.Store.SaveCustomChannel(settings.CustomChannel{
		ID:               id,
		Name:             in.Name,
		Enabled:          enabled,
		PlatformType:     in.PlatformType,
		DefaultBaseURL:   in.DefaultBaseURL,
		DefaultInflight:  in.DefaultInflight,
		MaxRequestImages: in.MaxRequestImages,
		ModelMaxImages:   in.ModelMaxImages,
		Headers:          in.Headers,
		Models:           in.Models,
		Note:             in.Note,
	}, false)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if c.Pool != nil {
		c.Pool.RefreshInflight()
	}
	if c.OnSync != nil {
		c.OnSync()
	}
	writeJSON(w, http.StatusCreated, c.view(saved))
}

func (c *CustomChannels) update(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	cur, ok := c.Store.CustomChannel(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "未找到自定义渠道")
		return
	}
	var in customChannelInput
	if !decode(w, r, &in) {
		return
	}
	enabled := cur.Enabled
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	platformType := in.PlatformType
	if strings.TrimSpace(platformType) == "" {
		platformType = cur.PlatformType
	}
	next := settings.CustomChannel{
		ID:               id,
		Name:             in.Name,
		Enabled:          enabled,
		PlatformType:     platformType,
		DefaultBaseURL:   in.DefaultBaseURL,
		DefaultInflight:  in.DefaultInflight,
		MaxRequestImages: in.MaxRequestImages,
		ModelMaxImages:   in.ModelMaxImages,
		Headers:          in.Headers,
		Models:           in.Models,
		ModelsFetchedAt:  cur.ModelsFetchedAt,
		Note:             in.Note,
	}
	preserveModels := in.Models == nil
	saved, err := c.Store.SaveCustomChannel(next, preserveModels)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if c.Pool != nil {
		c.Pool.RefreshInflight()
	}
	if c.OnSync != nil {
		c.OnSync()
	}
	writeJSON(w, http.StatusOK, c.view(saved))
}

func (c *CustomChannels) remove(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	if _, ok := c.Store.CustomChannel(id); !ok {
		writeErr(w, http.StatusNotFound, "未找到自定义渠道")
		return
	}
	delAccounts := r.URL.Query().Get("delete_accounts") == "1" || r.URL.Query().Get("delete_accounts") == "true"
	var accs []*pool.Account
	if c.Pool != nil {
		for _, a := range c.Pool.All() {
			if a != nil && a.Realm == id {
				accs = append(accs, a)
			}
		}
	}
	if len(accs) > 0 && !delAccounts {
		writeErr(w, http.StatusConflict, "该自定义渠道下仍有账号，请先删除账号或勾选同时删除账号")
		return
	}
	if len(accs) > 0 {
		uids := make([]string, 0, len(accs))
		for _, a := range accs {
			uids = append(uids, a.UID)
		}
		c.Pool.RemoveBatch(uids)
		for _, a := range accs {
			rec := a.Record()
			if c.Delete != nil && rec != nil {
				_ = c.Delete(rec)
			}
		}
	}
	if c.Realm != nil && c.Realm.Get() == id {
		c.Realm.Set(realm.Intl)
	}
	if err := c.Store.DeleteCustomChannel(id); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if c.OnSync != nil {
		c.OnSync()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted_accounts": len(accs)})
}

// refreshModels randomly selects an available (enabled & healthy) key from the
// custom channel and queries GET <base_url>/v1/models to populate the channel's
// single shared model list. If the randomly chosen key fails, it falls back to
// additional random keys (up to 5 attempts).
func (c *CustomChannels) refreshModels(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	ch, ok := c.Store.CustomChannel(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "未找到自定义渠道")
		return
	}
	now := time.Now()
	var readyList, enabledList []*pool.Account
	if c.Pool != nil {
		for _, a := range c.Pool.All() {
			if a == nil || a.Realm != id {
				continue
			}
			rec := a.Record()
			if rec == nil || !rec.IsEnabled() || custom.KeyOf(rec) == "" {
				continue
			}
			if custom.BaseURLOf(rec, ch.DefaultBaseURL) == "" {
				continue
			}
			enabledList = append(enabledList, a)
			if a.State(now) == pool.StatusReady {
				readyList = append(readyList, a)
			}
		}
	}
	candidates := readyList
	if len(candidates) == 0 {
		candidates = enabledList
	}
	if len(candidates) == 0 {
		writeErr(w, http.StatusBadRequest, "该自定义渠道下没有可用的账号 Key，请先导入账号")
		return
	}
	rand.Shuffle(len(candidates), func(i, j int) {
		candidates[i], candidates[j] = candidates[j], candidates[i]
	})
	maxTry := 5
	if len(candidates) < maxTry {
		maxTry = len(candidates)
	}
	var lastErr error
	var used *pool.Account
	var fetched []custom.Model
	for i := 0; i < maxTry; i++ {
		acc := candidates[i]
		rec := acc.Record()
		baseURL := custom.BaseURLOf(rec, ch.DefaultBaseURL)
		key := custom.KeyOf(rec)
		var httpCli *http.Client
		if c.Up != nil {
			httpCli = c.Up.LeaseHTTPClient(acc.UID, acc.Proxy())
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 25*time.Second)
		models, err := custom.FetchModels(ctx, httpCli, baseURL, key, ch.Headers)
		cancel()
		if err == nil {
			fetched = models
			used = acc
			break
		}
		lastErr = err
	}
	if used == nil {
		msg := "获取模型失败"
		if lastErr != nil {
			msg = "获取模型失败: " + lastErr.Error()
		}
		writeErr(w, http.StatusBadGateway, msg)
		return
	}
	stored := make([]settings.CustomChannelModel, 0, len(fetched))
	for _, m := range fetched {
		stored = append(stored, settings.CustomChannelModel{
			ID:            m.ID,
			Name:          m.Name,
			OwnedBy:       m.OwnedBy,
			ContextWindow: m.ContextWindow,
			InputBudget: m.InputBudget,
			MaxOutput:     m.MaxOutput,
			Vision:        m.Vision,
		})
	}
	saved, err := c.Store.UpdateCustomChannelModels(id, stored, time.Now().Unix())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"channel":       c.view(saved),
		"used_uid":      used.UID,
		"used_nickname": used.Record().Nickname,
		"count":         len(saved.Models),
		"models":        saved.Models,
	})
}

// setModelImageLimit updates or clears the per-model max request image cap on
// one custom channel (0 = inherit channel default, -1 = explicitly unlimited,
// 1..1000 = cap to N images).
func (c *CustomChannels) setModelImageLimit(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	var in struct {
		Model            string `json:"model"`
		MaxRequestImages int    `json:"max_request_images"`
	}
	if !decode(w, r, &in) {
		return
	}
	saved, err := c.Store.SetCustomChannelModelMaxImages(id, in.Model, in.MaxRequestImages)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if c.OnSync != nil {
		c.OnSync()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"channel":            c.view(saved),
		"model":              strings.TrimSpace(in.Model),
		"max_request_images": saved.MaxImagesFor(in.Model),
	})
}

func (c *CustomChannels) addAccount(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	ch, ok := c.Store.CustomChannel(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "未找到自定义渠道")
		return
	}
	var in struct {
		URL         string `json:"url"`
		Key         string `json:"key"`
		Name        string `json:"name"`
		MaxInflight int    `json:"max_inflight"`
		Note        string `json:"note"`
	}
	if !decode(w, r, &in) {
		return
	}
	key := custom.StripBearer(in.Key)
	if key == "" {
		writeErr(w, http.StatusBadRequest, "缺少 API Key")
		return
	}
	rawURL := strings.TrimSpace(in.URL)
	if rawURL == "" {
		rawURL = ch.DefaultBaseURL
	}
	baseURL, err := custom.NormalizeBaseURL(rawURL)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "Base URL 无效: "+err.Error())
		return
	}
	uid := custom.UID(id, baseURL, key)
	nick := strings.TrimSpace(in.Name)
	if nick == "" {
		nick = custom.KeyLabel(key)
	}
	maxInf := in.MaxInflight
	if maxInf < 0 {
		maxInf = 0
	}
	if maxInf > 10000 {
		maxInf = 10000
	}
	rec := &accounts.Record{
		UID:          uid,
		Realm:        id,
		Platform:     "custom",
		Domain:       baseURL,
		Nickname:     nick,
		AccessToken:  key,
		Source:       "custom-add",
		AddedAt:      float64(time.Now().Unix()),
		Enabled:      true,
		Weight:       1,
		MaxInflight:  maxInf,
		Note:         strings.TrimSpace(in.Note),
		TasksEnabled: false,
	}
	rec = custom.WithBaseURL(rec, baseURL)
	if existing := c.Pool.Get(uid); existing != nil {
		prev := existing.Record()
		if prev != nil && prev.Realm != id {
			writeErr(w, http.StatusConflict, "该账号 ID 与其他渠道冲突")
			return
		}
		if prev != nil {
			cp := *prev
			cp.AccessToken = key
			cp.Domain = baseURL
			if strings.TrimSpace(in.Name) != "" {
				cp.Nickname = nick
			}
			if in.MaxInflight > 0 {
				cp.MaxInflight = maxInf
			}
			if strings.TrimSpace(in.Note) != "" {
				cp.Note = strings.TrimSpace(in.Note)
			}
			rec = custom.WithBaseURL(&cp, baseURL)
		}
	}
	if c.Persist != nil {
		if err := c.Persist(rec); err != nil {
			writeErr(w, http.StatusInternalServerError, "写入账号失败: "+err.Error())
			return
		}
	}
	c.Pool.Add(rec)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"uid":      rec.UID,
		"nickname": rec.Nickname,
		"realm":    rec.Realm,
		"base_url": baseURL,
	})
}

// RefreshCustomAccountBalance queries a custom channel account's USD balance
// using the channel's configured platform_type ("auto", "sub2api", or "newapi"),
// updates the pool record's Credits field, and persists the updated record.
func RefreshCustomAccountBalance(
	ctx context.Context,
	st *settings.Store,
	p *pool.Pool,
	up *upstream.Manager,
	persist func(*accounts.Record) error,
	acc *pool.Account,
) (custom.Balance, error) {
	if acc == nil {
		return custom.Balance{}, errors.New("account no longer exists")
	}
	rec := acc.Record()
	if rec == nil || !realm.IsCustom(rec.Realm) {
		return custom.Balance{}, errors.New("仅自定义渠道账号支持此余额查询")
	}
	var ch settings.CustomChannel
	if st != nil {
		ch, _ = st.CustomChannel(rec.Realm)
	}
	baseURL := custom.BaseURLOf(rec, ch.DefaultBaseURL)
	key := custom.KeyOf(rec)
	if baseURL == "" || key == "" {
		return custom.Balance{}, errors.New("账号缺少 Base URL 或 API Key")
	}
	var httpCli *http.Client
	if up != nil {
		httpCli = up.LeaseHTTPClient(acc.UID, acc.Proxy())
	}
	probeCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	bal, err := custom.FetchBalance(probeCtx, httpCli, baseURL, key, ch.PlatformType, ch.Headers)
	if err != nil {
		return custom.Balance{}, err
	}
	now := time.Now()
	var updated *accounts.Record
	if p != nil {
		updated, _ = p.Update(acc.UID, func(r *accounts.Record) {
			*r = *custom.ApplyBalance(r, bal, now)
		})
		acc.ReviveBalanceCooldown()
	} else {
		updated = custom.ApplyBalance(rec, bal, now)
	}
	if updated != nil && persist != nil {
		if err := persist(updated); err != nil {
			return bal, err
		}
	}
	return bal, nil
}
