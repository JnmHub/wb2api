package openai

import (
	"bytes"
	"io"
	"net/http"
	"sync"
	"time"

	"wb2api/internal/debuglog"
	"wb2api/internal/pool"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream/identity"
)

type debugCapture struct {
	mu    sync.Mutex
	start time.Time
	entry debuglog.Entry
}

func newDebugCapture(r *http.Request, key *settings.APIKey, rawBody []byte, start time.Time, filter *debuglog.KeywordFilter) *debugCapture {
	if key == nil || !key.Debug {
		return nil
	}
	path := ""
	var keywords, passages []string
	if filter != nil {
		passages = filter.Match(rawBody)
		if len(passages) == 0 {
			return nil
		}
		keywords = filter.Keywords
	}
	method := http.MethodPost
	var hdrs map[string]string
	if r != nil {
		method = r.Method
		if r.URL != nil {
			path = r.URL.Path
		}
		hdrs = debuglog.RedactHTTPHeaders(r.Header)
	}
	bodyStr, truncated := debuglog.TruncateBytes(rawBody, debuglog.DefaultMaxBodyBytes)
	return &debugCapture{
		start: start,
		entry: debuglog.Entry{
			CaptureKeywords: keywords, MatchedPassages: passages,
			At:                  start.UnixMilli(),
			Time:                start.Format("15:04:05.000"),
			KeyID:               key.ID,
			KeyName:             key.Name,
			Endpoint:            path,
			Method:              method,
			Path:                path,
			ClientHeaders:       hdrs,
			ClientBody:          bodyStr,
			ClientBytes:         len(rawBody),
			ClientBodyTruncated: truncated,
		},
	}
}

func (c *debugCapture) setPromptTrace(res settings.PromptResolution, sanitize string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entry.Prompt = &debuglog.PromptTrace{
		Mode:       res.Mode,
		FromRule:   res.FromRule,
		Replaced:   res.Replaced,
		Sanitize:   sanitize,
		TextLength: len(res.Text),
	}
	c.mu.Unlock()
}

func (c *debugCapture) setFinalError(status int, msg string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entry.Status = status
	c.entry.Error = msg
	c.mu.Unlock()
}

type debugAttemptCapture struct {
	parent *debugCapture
	idx    int
	start  time.Time
}

func (c *debugCapture) beginAttempt(acc *pool.Account, rec *accounts.Record, product, target string, hdrs identity.Headers, out outbound) *debugAttemptCapture {
	if c == nil {
		return nil
	}
	rawReq := out.plain
	if len(rawReq) == 0 {
		rawReq = out.body
	}
	reqStr, reqTrunc := debuglog.TruncateBytes(rawReq, debuglog.DefaultMaxBodyBytes)
	hdrMap := make(map[string]string, len(hdrs))
	for _, p := range hdrs {
		hdrMap[p.Name] = p.Value
	}
	uid, nick, rl := "", "", ""
	if acc != nil {
		uid = acc.UID
		rl = acc.Realm
	}
	if rec != nil {
		if uid == "" {
			uid = rec.UID
		}
		if rl == "" {
			rl = rec.Realm
		}
		nick = rec.Nickname
	}
	c.mu.Lock()
	idx := len(c.entry.Attempts)
	c.entry.Attempts = append(c.entry.Attempts, debuglog.Attempt{
		Index:            idx + 1,
		AccountUID:       uid,
		AccountNick:      nick,
		Realm:            rl,
		Product:          product,
		URL:              target,
		RequestHeaders:   debuglog.RedactHeaderMap(hdrMap),
		RequestBody:      reqStr,
		RequestBytes:     len(rawReq),
		RequestTruncated: reqTrunc,
	})
	c.mu.Unlock()
	return &debugAttemptCapture{parent: c, idx: idx, start: time.Now()}
}

func (a *debugAttemptCapture) setTransportError(err error) {
	if a == nil || err == nil {
		return
	}
	a.parent.mu.Lock()
	att := &a.parent.entry.Attempts[a.idx]
	att.TransportError = err.Error()
	att.DurationMs = time.Since(a.start).Milliseconds()
	a.parent.mu.Unlock()
}

func (a *debugAttemptCapture) setErrorResponse(status int, hdrs http.Header, body []byte) {
	if a == nil {
		return
	}
	bodyStr, truncated := debuglog.TruncateBytes(body, debuglog.DefaultMaxBodyBytes)
	a.parent.mu.Lock()
	att := &a.parent.entry.Attempts[a.idx]
	att.Status = status
	att.ResponseHeaders = debuglog.RedactHTTPHeaders(hdrs)
	att.ResponseBody = bodyStr
	att.ResponseBytes = len(body)
	att.ResponseTruncated = truncated
	att.DurationMs = time.Since(a.start).Milliseconds()
	a.parent.mu.Unlock()
}

type debugResponseTap struct {
	att   *debugAttemptCapture
	src   io.Reader
	mu    sync.Mutex
	buf   bytes.Buffer
	total int
	trunc bool
	done  bool
}

func (a *debugAttemptCapture) tapResponse(status int, hdrs http.Header, src io.Reader) (*debugResponseTap, io.Reader) {
	if a == nil {
		return nil, src
	}
	a.parent.mu.Lock()
	att := &a.parent.entry.Attempts[a.idx]
	att.Status = status
	att.ResponseHeaders = debuglog.RedactHTTPHeaders(hdrs)
	a.parent.mu.Unlock()
	t := &debugResponseTap{att: a, src: src}
	return t, t
}

func (t *debugResponseTap) Read(p []byte) (int, error) {
	n, err := t.src.Read(p)
	if n > 0 {
		t.mu.Lock()
		t.total += n
		if remain := debuglog.DefaultMaxBodyBytes - t.buf.Len(); remain > 0 {
			take := n
			if take > remain {
				take = remain
				t.trunc = true
			}
			_, _ = t.buf.Write(p[:take])
		} else {
			t.trunc = true
		}
		t.mu.Unlock()
	}
	return n, err
}

func (t *debugResponseTap) finish() {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.done {
		t.mu.Unlock()
		return
	}
	t.done = true
	raw := t.buf.Bytes()
	total := t.total
	trunc := t.trunc
	t.mu.Unlock()

	bodyStr, cutTrunc := debuglog.TruncateBytes(raw, debuglog.DefaultMaxBodyBytes)
	t.att.parent.mu.Lock()
	att := &t.att.parent.entry.Attempts[t.att.idx]
	att.ResponseBody = bodyStr
	att.ResponseBytes = total
	att.ResponseTruncated = trunc || cutTrunc
	att.DurationMs = time.Since(t.att.start).Milliseconds()
	t.att.parent.mu.Unlock()
}

func (q *request) finishDebug(store *debuglog.Store) {
	if q == nil || q.debug == nil || store == nil {
		return
	}
	c := q.debug
	c.mu.Lock()
	e := c.entry
	e.RequestID = q.requestID
	e.Realm = q.realm
	e.ClientModel = q.clientModel
	e.Model = q.model
	e.Stream = q.stream
	e.ElapsedMs = time.Since(c.start).Milliseconds()
	if e.Status == 0 && len(e.Attempts) > 0 {
		e.Status = e.Attempts[len(e.Attempts)-1].Status
	}
	// Copy attempts slice so concurrent readers see an immutable snapshot.
	if len(e.Attempts) > 0 {
		cp := make([]debuglog.Attempt, len(e.Attempts))
		copy(cp, e.Attempts)
		e.Attempts = cp
	}
	c.mu.Unlock()
	store.Record(e)
}
