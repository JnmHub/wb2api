package api

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/googleai"
)

const googleAILoginTTL = 10 * time.Minute

type googleAILogin struct {
	mu        sync.Mutex
	session   *googleai.Session
	proxySlot string
	proxyURL  string
	record    *accounts.Record
	failure   string
	claimed   bool
	done      bool
	started   time.Time
	srv       *http.Server
}

func (l *googleAILogin) claim() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.claimed || l.done {
		return false
	}
	l.claimed = true
	return true
}

func (l *googleAILogin) finish(rec *accounts.Record, failure string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.record, l.failure, l.done = rec, failure, true
}

func (l *googleAILogin) state() (rec *accounts.Record, failure string, done bool, started time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.record, l.failure, l.done, l.started
}

func (l *googleAILogin) attach(srv *http.Server) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.srv = srv
}

func (l *googleAILogin) shutdown() {
	l.mu.Lock()
	srv := l.srv
	l.srv = nil
	l.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
}

type googleAILogins struct {
	mu        sync.Mutex
	m         map[string]*googleAILogin
	reconsent atomic.Bool
}

func (g *googleAILogins) needsReconsent() bool { return g.reconsent.Load() }

func (g *googleAILogins) setReconsent(v bool) { g.reconsent.Store(v) }

func (g *googleAILogins) add(sess *googleai.Session, proxySlot, proxyURL string) *googleAILogin {
	l := &googleAILogin{
		session:   sess,
		proxySlot: proxySlot,
		proxyURL:  proxyURL,
		started:   time.Now(),
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.m == nil {
		g.m = map[string]*googleAILogin{}
	}
	now := time.Now()
	for k, v := range g.m {
		if _, _, done, started := v.state(); !done && now.Sub(started) > googleAILoginTTL {
			delete(g.m, k)
			go v.shutdown()
		}
	}
	g.m[sess.State] = l
	return l
}

func (g *googleAILogins) get(state string) (*googleAILogin, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	l, ok := g.m[state]
	return l, ok
}

func (g *googleAILogins) drop(state string) {
	g.mu.Lock()
	l := g.m[state]
	delete(g.m, state)
	g.mu.Unlock()
	if l != nil {
		go l.shutdown()
	}
}

func (o *Operations) googleAIHTTPClient(proxyURL string) *http.Client {
	if o.Up != nil {
		return o.Up.LeaseHTTP1Client("google-ai-login", proxyURL)
	}
	if proxyURL != "" {
		if u, err := url.Parse(proxyURL); err == nil {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.Proxy = http.ProxyURL(u)
			tr.ForceAttemptHTTP2 = false
			tr.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
			return &http.Client{Transport: tr, Timeout: 30 * time.Second}
		}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
	return &http.Client{Transport: tr, Timeout: 30 * time.Second}
}

func (o *Operations) startGoogleAILogin(r *http.Request, proxySlot string) (map[string]any, error) {
	proxyURL := ""
	proxySlot = strings.TrimSpace(proxySlot)
	if proxySlot != "" && o.Store != nil {
		for _, sl := range o.Store.ProxySlots() {
			if sl.ID == proxySlot && sl.Enabled && strings.TrimSpace(sl.URL) != "" {
				proxyURL = strings.TrimSpace(sl.URL)
				break
			}
		}
	}
	port := panelPort(r)
	ln, cbPort, err := listenLoopback()
	if err == nil {
		port = cbPort
	}
	sess, err := googleai.NewSession(port, o.googleAILogins.needsReconsent())
	if err != nil {
		if ln != nil {
			_ = ln.Close()
		}
		return nil, err
	}
	login := o.googleAILogins.add(sess, proxySlot, proxyURL)
	if ln != nil {
		mux := http.NewServeMux()
		mux.HandleFunc(googleai.CallbackPath, func(w http.ResponseWriter, req *http.Request) {
			o.googleAICallbackFor(login, w, req)
		})
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		login.attach(srv)
		go func() { _ = srv.Serve(ln) }()
		go func() {
			time.Sleep(googleAILoginTTL)
			login.shutdown()
		}()
	}
	return map[string]any{
		"state":    sess.State,
		"authUrl":  sess.AuthorizeURL(),
		"realm":    realm.GoogleAIPlan,
		"callback": sess.RedirectURI,
		"notice":   "使用 Google AI Ultra 订阅的请求遵循 Google Unpaid Services 条款（Google 可能记录提示词、代码和回复以改进模型）。",
		"message":  "在浏览器中用 Google 账号完成授权；本机部署会自动回调，服务器部署请将跳转后的 127.0.0.1 地址栏链接粘贴到下方完成登录。",
	}, nil
}

func (o *Operations) googleAICallbackFor(login *googleAILogin, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Path != googleai.CallbackPath {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	// Match OpenCode's ignoreStateMismatch: stray requests must not abort the active sign-in.
	if q.Get("state") != login.session.State {
		http.Error(w, "Invalid OAuth state", http.StatusBadRequest)
		return
	}
	if errParam := strings.TrimSpace(q.Get("error")); errParam != "" {
		msg := "Google 登录未完成，请重试。"
		if errParam == "access_denied" {
			msg = "已取消 Google 登录。"
		}
		login.finish(nil, msg)
		go login.shutdown()
		writeGoogleAIPage(w, http.StatusBadRequest, "登录未完成", msg)
		return
	}
	code := strings.TrimSpace(q.Get("code"))
	if code == "" {
		msg := "回调中缺少授权码，请回到面板重新发起登录。"
		login.finish(nil, msg)
		go login.shutdown()
		writeGoogleAIPage(w, http.StatusBadRequest, "登录失败", msg)
		return
	}
	rec, err := o.completeGoogleAILogin(r.Context(), login, code)
	if err != nil {
		if errors.Is(err, errGoogleAILoginUsed) {
			http.Error(w, "OAuth callback already received", http.StatusConflict)
			return
		}
		writeGoogleAIPage(w, http.StatusBadGateway, "登录失败", err.Error())
		return
	}
	writeGoogleAIPage(w, http.StatusOK, "登录成功",
		"Google AI Ultra 账号 "+rec.Nickname+" 已加入账号池，可以关闭此页面回到面板。")
}

var errGoogleAILoginUsed = errors.New("该登录会话已处理，请重新发起登录")

func (o *Operations) completeGoogleAILogin(ctx context.Context, login *googleAILogin, code string) (*accounts.Record, error) {
	if !login.claim() {
		return nil, errGoogleAILoginUsed
	}
	defer func() { go login.shutdown() }()

	exCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	hc := o.googleAIHTTPClient(login.proxyURL)
	cred, err := googleai.ExchangeCode(exCtx, hc, o.GoogleAITokenURL, login.session, code, time.Now())
	if err != nil {
		if errors.Is(err, googleai.ErrMissingRefreshToken) {
			o.googleAILogins.setReconsent(true)
		}
		login.finish(nil, err.Error())
		return nil, err
	}
	o.googleAILogins.setReconsent(false)

	uid := googleai.UIDForSub(cred.Sub)
	var existing *accounts.Record
	if o.Pool != nil {
		if acc := o.Pool.Get(uid); acc != nil {
			existing = acc.Record()
		}
	}
	if existing != nil && existing.Realm != realm.GoogleAIPlan {
		err := fmt.Errorf("UID %s 已属于其他渠道 (%s)", uid, existing.Realm)
		login.finish(nil, err.Error())
		return nil, err
	}

	now := time.Now()
	base := &accounts.Record{
		UID:      uid,
		Nickname: cred.Email,
		Realm:    realm.GoogleAIPlan,
		Platform: realm.GoogleAIPlan,
		Source:   "oauth",
		Enabled:  true,
		Weight:   1,
		AddedAt:  float64(now.UnixNano()) / 1e9,
	}
	if existing != nil {
		*base = *existing
		base.Realm = realm.GoogleAIPlan
		base.Platform = realm.GoogleAIPlan
		if cred.Email != "" {
			base.Nickname = cred.Email
		}
	}
	if login.proxySlot != "" && base.ProxySlot == "" {
		base.ProxySlot = login.proxySlot
	}
	if base.Nickname == "" {
		base.Nickname = uid
	}
	rec := googleai.ApplyCredential(base, cred)

	if o.Persist != nil {
		if err := o.Persist(rec); err != nil {
			login.finish(nil, "保存账号失败: "+err.Error())
			return nil, err
		}
	}
	if o.Pool != nil {
		if acc := o.Pool.Get(rec.UID); acc != nil {
			acc.SetRecord(rec)
			acc.MarkTokenBad(false)
			acc.ClearCooldowns(false)
		} else {
			o.Pool.Add(rec)
		}
	}
	login.finish(rec, "")
	return rec, nil
}

func (o *Operations) pollGoogleAILogin(state string) map[string]any {
	login, ok := o.googleAILogins.get(state)
	if !ok {
		return map[string]any{"status": "expired", "message": "登录窗口已过期，请重新开始"}
	}
	rec, failure, done, started := login.state()
	if !done {
		if time.Since(started) > googleAILoginTTL {
			o.googleAILogins.drop(state)
			return map[string]any{"status": "expired", "message": "登录窗口已过期，请重新开始"}
		}
		return map[string]any{"status": "pending", "message": "等待浏览器完成 Google 授权…"}
	}
	if failure != "" {
		return map[string]any{"status": "error", "message": failure}
	}
	return map[string]any{
		"status":   "ok",
		"uid":      rec.UID,
		"nickname": rec.Nickname,
		"realm":    rec.Realm,
	}
}

func (o *Operations) googleAILoginStart(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ProxySlot string `json:"proxy_slot"`
	}
	if r.ContentLength != 0 && !decode(w, r, &in) {
		return
	}
	res, err := o.startGoogleAILogin(r, in.ProxySlot)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (o *Operations) googleAILoginPoll(w http.ResponseWriter, r *http.Request) {
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	writeJSON(w, http.StatusOK, o.pollGoogleAILogin(state))
}

func (o *Operations) googleAILoginComplete(w http.ResponseWriter, r *http.Request) {
	var in struct {
		State   string `json:"state"`
		Attempt string `json:"attempt"`
		URL     string `json:"url"`
		Code    string `json:"code"`
	}
	if !decode(w, r, &in) {
		return
	}
	state := firstNonEmpty(strings.TrimSpace(in.State), strings.TrimSpace(in.Attempt))
	login, ok := o.googleAILogins.get(state)
	if !ok {
		writeErr(w, http.StatusGone, "登录会话不存在或已过期，请重新发起登录")
		return
	}
	raw := firstNonEmpty(strings.TrimSpace(in.URL), strings.TrimSpace(in.Code))
	code, err := googleai.CodeFromInput(raw, login.session.State)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	rec, err := o.completeGoogleAILogin(r.Context(), login, code)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, errGoogleAILoginUsed) {
			status = http.StatusConflict
		}
		writeErr(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"uid":      rec.UID,
		"nickname": rec.Nickname,
		"realm":    rec.Realm,
	})
}

func (o *Operations) googleAILoginCancel(w http.ResponseWriter, r *http.Request) {
	var in struct {
		State string `json:"state"`
	}
	if !decode(w, r, &in) {
		return
	}
	o.googleAILogins.drop(strings.TrimSpace(in.State))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeGoogleAIPage(w http.ResponseWriter, status int, title, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w,
		"<!doctype html><meta charset=\"utf-8\"><title>%s</title>"+
			"<style>body{font:15px/1.6 system-ui,sans-serif;max-width:460px;margin:12vh auto;padding:0 20px;color:#111}h1{font-size:20px;margin:0 0 8px}</style>"+
			"<h1>%s</h1><p>%s</p>",
		html.EscapeString(title), html.EscapeString(title), html.EscapeString(body))
}
