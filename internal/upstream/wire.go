package upstream

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"wb2api/internal/upstream/identity"
	"wb2api/internal/upstream/tlsfp"
)

// Request is one outbound call with an explicit, ordered header list. Names are
// written exactly as given.
type Request struct {
	Method  string
	URL     string
	Headers identity.Headers
	Body    []byte
	// FreshConnection gives a generation its own socket for the entire exchange.
	FreshConnection bool
	// StandardHTTP routes the call through a dedicated per-(account, proxy)
	// net/http.Transport connection pool with transparent gzip decompression
	// instead of the custom uTLS Wire framing. By default it uses 4 sharded
	// HTTP/2 transports per account (configurable live via UI settings or
	// WB_MISTRAL_H2_CONNS / WB_UPSTREAM_H2_CONNS; 0 switches to a parallel
	// HTTP/1.1 Keep-Alive pool).
	StandardHTTP bool
	// HeaderTimeout overrides the wire's response-header timeout (0 = default).
	HeaderTimeout time.Duration
	// OnPhase observes the duration of an outbound phase, including failed I/O.
	OnPhase func(phase string, elapsed time.Duration)
}

type stdShard struct {
	client    *http.Client
	transport *http.Transport
	inflight  atomic.Int32
}

type stdPool struct {
	h2Shards int
	shards   []*stdShard
}

// DefaultStandardH2Shards is the default per-account HTTP/2 shard count for
// StandardHTTP when neither UI settings nor WB_MISTRAL_H2_CONNS overrides it.
const DefaultStandardH2Shards = 4

func clampStandardH2Shards(n int) int {
	if n <= 0 {
		return 0
	}
	if n > 64 {
		return 64
	}
	return n
}

// Wire is a minimal HTTP/1.1 client that owns the exact bytes put on the
// socket (header order and spelling) and keeps its own idle-connection pool.
// One Wire serves exactly one (account, proxy) pair, so connections are never
// shared between accounts. net/http cannot be used for this: it sorts headers
// alphabetically, canonicalises their names and adds its own.
type Wire struct {
	T     Timeouts
	Proxy *url.URL
	// Roots overrides the trust store (tests); nil uses the system pool.
	Roots *x509.CertPool
	// StandardH2Shards optionally overrides the initial HTTP/2 shard count for
	// StandardHTTP (0 = pure HTTP/1.1 parallel Keep-Alive pool; >0 = N sharded
	// HTTP/2 transports). Negative means read WB_MISTRAL_H2_CONNS /
	// WB_UPSTREAM_H2_CONNS (default 4). Use SetStandardH2Shards to hot-swap at
	// runtime without interrupting in-flight streams.
	StandardH2Shards int

	mu             sync.Mutex
	idle           map[string][]*wireConn
	leaseHTTPOnce  sync.Once
	leaseHTTP      *http.Client
	leaseHTTP1Once sync.Once
	leaseHTTP1     *http.Client
	stdMu          sync.Mutex
	stdTarget      atomic.Int32 // <0 = use StandardH2Shards/env; >=0 = live override
	stdPool        atomic.Pointer[stdPool]
	stdRR          atomic.Uint64
}

type wireConn struct {
	net.Conn
	br        *bufio.Reader
	key       string
	idleSince time.Time
}

// NewWire creates a Wire; proxy may be nil (direct).
func NewWire(t Timeouts, proxy *url.URL) *Wire {
	w := &Wire{T: t, Proxy: proxy, StandardH2Shards: -1, idle: map[string][]*wireConn{}}
	w.stdTarget.Store(-1)
	return w
}

// maxIdlePerHost matches high per-account concurrency ceilings (e.g. Mistral
// DefaultInflight=100) so bursts do not thrash TLS handshakes on return.
const maxIdlePerHost = 128
const idleTTL = 90 * time.Second

var (
	tlsOnce sync.Once
	tlsRoot *x509.CertPool
)

// rootPool returns the system roots plus the optional WB_CA_BUNDLE /
// SSL_CERT_FILE PEM (for TLS-decrypting proxies). Verification stays on.
func rootPool() *x509.CertPool {
	tlsOnce.Do(func() {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		for _, env := range []string{"WB_CA_BUNDLE", "SSL_CERT_FILE"} {
			if p := strings.TrimSpace(os.Getenv(env)); p != "" {
				if pem, err := os.ReadFile(p); err == nil {
					pool.AppendCertsFromPEM(pem)
					break
				}
			}
		}
		tlsRoot = pool
	})
	return tlsRoot
}

func splitTarget(raw string) (scheme, host, port, hostHeader, selector string, err error) {
	u, err := url.Parse(raw)
	if err != nil {
		return
	}
	scheme = strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" || u.Hostname() == "" {
		err = fmt.Errorf("unsupported upstream URL %q", raw)
		return
	}
	host = u.Hostname()
	port = u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[scheme]
	}
	hostHeader = u.Host // netloc with an explicit port when the URL had one
	selector = u.EscapedPath()
	if selector == "" {
		selector = "/"
	}
	if u.RawQuery != "" {
		selector += "?" + u.RawQuery
	}
	return
}

func (w *Wire) takeIdle(key string) *wireConn {
	w.mu.Lock()
	defer w.mu.Unlock()
	list := w.idle[key]
	for len(list) > 0 {
		c := list[len(list)-1]
		list = list[:len(list)-1]
		if time.Since(c.idleSince) > idleTTL {
			c.Close()
			continue
		}
		w.idle[key] = list
		return c
	}
	w.idle[key] = list
	return nil
}

func (w *Wire) putIdle(c *wireConn) {
	c.idleSince = time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.idle[c.key]) >= maxIdlePerHost {
		c.Close()
		return
	}
	w.idle[c.key] = append(w.idle[c.key], c)
}

// CloseIdle closes every pooled connection.
func (w *Wire) CloseIdle() {
	w.mu.Lock()
	for k, list := range w.idle {
		for _, c := range list {
			c.Close()
		}
		delete(w.idle, k)
	}
	w.mu.Unlock()
	if p := w.stdPool.Load(); p != nil {
		for _, sh := range p.shards {
			if sh != nil && sh.transport != nil {
				sh.transport.CloseIdleConnections()
			}
		}
	}
}

// SetStandardH2Shards hot-swaps the StandardHTTP pool mode at runtime without
// restarting or interrupting in-flight streams (0 = parallel HTTP/1.1
// Keep-Alive pool, 1..64 = N sharded HTTP/2 transports).
func (w *Wire) SetStandardH2Shards(n int) {
	if w == nil {
		return
	}
	n = clampStandardH2Shards(n)
	w.stdTarget.Store(int32(n))
	cur := w.stdPool.Load()
	if cur == nil || cur.h2Shards == n {
		return
	}
	w.ensureStandardPool(n)
}

func standardH2ShardsFromEnv() int {
	for _, key := range []string{"WB_MISTRAL_H2_CONNS", "WB_UPSTREAM_H2_CONNS"} {
		if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				return clampStandardH2Shards(n)
			}
		}
	}
	return DefaultStandardH2Shards
}

func (w *Wire) desiredStandardH2Shards() int {
	if n := int(w.stdTarget.Load()); n >= 0 {
		return n
	}
	if w.StandardH2Shards >= 0 {
		return clampStandardH2Shards(w.StandardH2Shards)
	}
	return standardH2ShardsFromEnv()
}

func (w *Wire) ensureStandardPool(target int) *stdPool {
	w.stdMu.Lock()
	cur := w.stdPool.Load()
	if cur != nil && cur.h2Shards == target {
		w.stdMu.Unlock()
		return cur
	}
	var list []*stdShard
	if target > 0 {
		list = make([]*stdShard, target)
		for i := range list {
			list[i] = w.newStandardShard(true)
		}
	} else {
		list = []*stdShard{w.newStandardShard(false)}
	}
	next := &stdPool{h2Shards: target, shards: list}
	w.stdPool.Store(next)
	w.stdMu.Unlock()
	// Close only idle sockets on the retired pool so active streams finish cleanly.
	if cur != nil {
		for _, sh := range cur.shards {
			if sh != nil && sh.transport != nil {
				sh.transport.CloseIdleConnections()
			}
		}
	}
	return next
}

func (w *Wire) newStandardShard(useHTTP2 bool) *stdShard {
	dialer := &net.Dialer{Timeout: w.T.Dial, KeepAlive: 30 * time.Second}
	var proxyFn func(*http.Request) (*url.URL, error)
	if w.Proxy != nil {
		proxyFn = http.ProxyURL(w.Proxy)
	}
	tlsCfg := &tls.Config{
		RootCAs:    w.roots(),
		MinVersion: tls.VersionTLS12,
	}
	tr := &http.Transport{
		Proxy:                 proxyFn,
		DialContext:           dialer.DialContext,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   maxIdlePerHost,
		IdleConnTimeout:       idleTTL,
		TLSHandshakeTimeout:   w.T.TLS,
		ExpectContinueTimeout: 1 * time.Second,
		ReadBufferSize:        32 << 10,
		WriteBufferSize:       32 << 10,
		TLSClientConfig:       tlsCfg,
	}
	if useHTTP2 {
		tr.ForceAttemptHTTP2 = true
		tr.HTTP2 = &http.HTTP2Config{
			SendPingTimeout: 30 * time.Second,
			PingTimeout:     10 * time.Second,
		}
	} else {
		// Explicitly pin to HTTP/1.1 Keep-Alive so high-concurrency LLM streams
		// fan out across parallel reused TCP connections without HTTP/2
		// single-connection head-of-line blocking, upload congestion, or
		// PROTOCOL_ERROR / GOAWAY cascades.
		tr.ForceAttemptHTTP2 = false
		tlsCfg.NextProtos = []string{"http/1.1"}
		tr.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	}
	return &stdShard{
		transport: tr,
		client: &http.Client{
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (w *Wire) pickStandardShard() *stdShard {
	target := w.desiredStandardH2Shards()
	p := w.stdPool.Load()
	if p == nil || p.h2Shards != target {
		p = w.ensureStandardPool(target)
	}
	shards := p.shards
	if len(shards) == 1 {
		return shards[0]
	}
	start := int(w.stdRR.Add(1) % uint64(len(shards)))
	best := shards[start]
	bestLoad := best.inflight.Load()
	for i := 1; i < len(shards); i++ {
		cand := shards[(start+i)%len(shards)]
		if load := cand.inflight.Load(); load < bestLoad {
			best = cand
			bestLoad = load
		}
	}
	return best
}

type stdBody struct {
	io.ReadCloser
	cancel  context.CancelFunc
	onClose func()
	once    sync.Once
}

func (b *stdBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		err = &AmbiguousRequestError{Err: err}
	}
	return n, err
}

func (b *stdBody) Close() error {
	var err error
	b.once.Do(func() {
		// Close body BEFORE cancelling reqCtx so connections return cleanly to
		// the Keep-Alive / HTTP/2 pool.
		err = b.ReadCloser.Close()
		b.cancel()
		if b.onClose != nil {
			b.onClose()
		}
	})
	return err
}

func (w *Wire) doStandard(ctx context.Context, r Request) (*http.Response, error) {
	if _, _, _, _, _, err := splitTarget(r.URL); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	method := r.Method
	if method == "" {
		method = http.MethodPost
	}
	reqCtx, cancelReq := context.WithCancel(ctx)
	hdrTimeout := w.T.ResponseHeader
	if r.HeaderTimeout > 0 {
		hdrTimeout = r.HeaderTimeout
	}
	var (
		wrote       atomic.Bool
		hdrTimedOut atomic.Bool
		hdrMu       sync.Mutex
		hdrTimer    *time.Timer
		hdrDone     bool
	)
	armHeaderTimer := func() {
		if hdrTimeout <= 0 {
			return
		}
		hdrMu.Lock()
		if !hdrDone && hdrTimer == nil {
			hdrTimer = time.AfterFunc(hdrTimeout, func() {
				hdrTimedOut.Store(true)
				cancelReq()
			})
		}
		hdrMu.Unlock()
	}
	stopHeaderTimer := func() {
		hdrMu.Lock()
		hdrDone = true
		t := hdrTimer
		hdrTimer = nil
		hdrMu.Unlock()
		if t != nil {
			t.Stop()
		}
	}

	var tlsStart, wroteAt time.Time
	trace := &httptrace.ClientTrace{
		WroteHeaders: func() {
			wrote.Store(true)
			armHeaderTimer()
		},
		WroteRequest: func(_ httptrace.WroteRequestInfo) {
			wrote.Store(true)
			armHeaderTimer()
			if r.OnPhase != nil {
				wroteAt = time.Now()
			}
		},
	}
	if r.OnPhase != nil {
		trace.ConnectStart = func(_, _ string) { tlsStart = time.Now() }
		trace.TLSHandshakeDone = func(_ tls.ConnectionState, _ error) {
			if !tlsStart.IsZero() {
				r.OnPhase("connect_tls", time.Since(tlsStart))
			}
		}
		trace.GotFirstResponseByte = func() {
			if !wroteAt.IsZero() {
				r.OnPhase("headers", time.Since(wroteAt))
			}
		}
	}
	traceCtx := httptrace.WithClientTrace(reqCtx, trace)

	var bodyReader io.Reader
	if len(r.Body) > 0 {
		bodyReader = bytes.NewReader(r.Body)
	}
	httpReq, err := http.NewRequestWithContext(traceCtx, method, r.URL, bodyReader)
	if err != nil {
		cancelReq()
		return nil, err
	}
	httpReq.ContentLength = int64(len(r.Body))
	if r.FreshConnection {
		httpReq.Close = true
	}
	for _, p := range r.Headers {
		if strings.ContainsAny(p.Name, "\r\n:") || strings.ContainsAny(p.Value, "\r\n") {
			continue
		}
		if strings.EqualFold(p.Name, "Host") {
			httpReq.Host = p.Value
			continue
		}
		httpReq.Header.Set(p.Name, p.Value)
	}

	shard := w.pickStandardShard()
	shard.inflight.Add(1)
	resp, err := shard.client.Do(httpReq)
	stopHeaderTimer()
	if err != nil {
		shard.inflight.Add(-1)
		cancelReq()
		if hdrTimedOut.Load() && ctx.Err() == nil {
			err = context.DeadlineExceeded
		} else if ctx.Err() != nil {
			err = ctx.Err()
		}
		if wrote.Load() {
			err = &AmbiguousRequestError{Err: err}
		}
		return nil, err
	}
	resp.Body = &stdBody{
		ReadCloser: resp.Body,
		cancel:     cancelReq,
		onClose:    func() { shard.inflight.Add(-1) },
	}
	return resp, nil
}

func (w *Wire) leaseHTTPClient() *http.Client {
	w.leaseHTTPOnce.Do(func() {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = http.ProxyURL(w.Proxy)
		transport.MaxIdleConnsPerHost = 4
		w.leaseHTTP = &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
	})
	return w.leaseHTTP
}

func (w *Wire) leaseHTTP1Client() *http.Client {
	w.leaseHTTP1Once.Do(func() {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = http.ProxyURL(w.Proxy)
		transport.MaxIdleConnsPerHost = 4
		transport.ForceAttemptHTTP2 = false
		transport.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
		w.leaseHTTP1 = &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
	})
	return w.leaseHTTP1
}

func (w *Wire) dial(ctx context.Context, scheme, host, port string) (net.Conn, error) {
	d := net.Dialer{Timeout: w.T.Dial, KeepAlive: 30 * time.Second}
	target := net.JoinHostPort(host, port)
	if w.Proxy == nil {
		raw, err := d.DialContext(ctx, "tcp", target)
		if err != nil {
			return nil, err
		}
		return w.maybeTLS(ctx, raw, scheme, host)
	}
	pport := w.Proxy.Port()
	if pport == "" {
		pport = map[string]string{"http": "80", "https": "443"}[w.Proxy.Scheme]
	}
	raw, err := d.DialContext(ctx, "tcp", net.JoinHostPort(w.Proxy.Hostname(), pport))
	if err != nil {
		return nil, err
	}
	if w.Proxy.Scheme == "https" {
		if raw, err = w.maybeTLS(ctx, raw, "https", w.Proxy.Hostname()); err != nil {
			return nil, err
		}
	}
	if scheme == "http" {
		return raw, nil // plain HTTP through a proxy uses absolute-form requests
	}
	// CONNECT tunnel for https targets.
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	_ = raw.SetDeadline(time.Now().Add(w.T.Dial + w.T.TLS))
	var req strings.Builder
	fmt.Fprintf(&req, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target)
	if u := w.Proxy.User; u != nil {
		pw, _ := u.Password()
		req.WriteString("Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(u.Username()+":"+pw)) + "\r\n")
	}
	req.WriteString("\r\n")
	if _, err := io.WriteString(raw, req.String()); err != nil {
		raw.Close()
		return nil, err
	}
	br := bufio.NewReader(raw)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		raw.Close()
		return nil, fmt.Errorf("proxy CONNECT: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		raw.Close()
		return nil, fmt.Errorf("proxy CONNECT refused: %s", resp.Status)
	}
	_ = raw.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		raw.Close()
		return nil, errors.New("proxy sent unexpected data after CONNECT")
	}
	return w.maybeTLS(ctx, raw, scheme, host)
}

func (w *Wire) maybeTLS(ctx context.Context, raw net.Conn, scheme, host string) (net.Conn, error) {
	if scheme != "https" {
		return raw, nil
	}
	hctx, cancel := context.WithTimeout(ctx, w.T.TLS)
	defer cancel()
	if tlsfp.Enabled() {
		// Match the Python/OpenSSL ClientHello the legacy gateway sent; see
		// package tlsfp. WB_TLS_PROFILE=go restores crypto/tls.
		conn, err := tlsfp.Handshake(hctx, raw, host, w.roots())
		if err != nil {
			raw.Close()
			return nil, err
		}
		return conn, nil
	}
	cfg := &tls.Config{ServerName: host, NextProtos: []string{"http/1.1"}, RootCAs: w.roots(), MinVersion: tls.VersionTLS12}
	tc := tls.Client(raw, cfg)
	if err := tc.HandshakeContext(hctx); err != nil {
		raw.Close()
		return nil, err
	}
	return tc, nil
}

func (w *Wire) roots() *x509.CertPool {
	if w.Roots != nil {
		return w.Roots
	}
	return rootPool()
}

// AmbiguousRequestError means request bytes may have reached the upstream, but
// the response failed. Retrying a non-idempotent request can
// duplicate work. Unwrap preserves cancellation and underlying transport errors.
// This does not assert that the server accepted or executed the request.
type AmbiguousRequestError struct {
	Err error
}

func (e *AmbiguousRequestError) Error() string {
	return "upstream request may have been accepted: " + e.Err.Error()
}

func (e *AmbiguousRequestError) Unwrap() error { return e.Err }

// IsAmbiguousRequest reports whether err carries a possibly-sent request. Higher
// layers must not blindly retry/rotate non-idempotent calls on these failures.
func IsAmbiguousRequest(err error) bool {
	var ambiguous *AmbiguousRequestError
	return errors.As(err, &ambiguous)
}

// staleErr classifies a possibly dead pooled connection. The error alone says
// nothing about replay safety: retry also requires proof no request bytes left.
func staleErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "connection reset") || strings.Contains(s, "broken pipe") ||
		strings.Contains(s, "forcibly closed") || strings.Contains(s, "connection aborted") ||
		strings.Contains(s, "was aborted") // Windows wsarecv after the peer closed a keep-alive connection
}

// Do sends r and returns the response with its headers read. The caller owns
// resp.Body and must Close it; reading it to EOF returns the connection to the
// pool. Cancelling ctx aborts the exchange (closing the connection). A stale
// pooled connection is retried once only if no request bytes could have left;
// otherwise IsAmbiguousRequest lets callers suppress unsafe higher-level replay.
func (w *Wire) Do(ctx context.Context, r Request) (*http.Response, error) {
	if r.StandardHTTP {
		return w.doStandard(ctx, r)
	}
	scheme, host, port, hostHeader, selector, err := splitTarget(r.URL)
	if err != nil {
		return nil, err
	}
	if w.Proxy != nil && scheme == "http" {
		selector = r.URL
	}
	key := scheme + "://" + net.JoinHostPort(host, port)
	retried := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var c *wireConn
		if !retried && !r.FreshConnection {
			c = w.takeIdle(key)
		}
		reused := c != nil
		if c == nil {
			start := time.Now()
			raw, derr := w.dial(ctx, scheme, host, port)
			if r.OnPhase != nil {
				r.OnPhase("connect_tls", time.Since(start))
			}
			if derr != nil {
				return nil, derr
			}
			c = &wireConn{Conn: raw, br: bufio.NewReaderSize(raw, 32<<10), key: key}
		}
		resp, err := w.exchange(ctx, c, r, hostHeader, selector, scheme == "https" || w.Proxy != nil && w.Proxy.Scheme == "https")
		if err != nil {
			c.Close()
			if reused && !retried && staleErr(err) && ctx.Err() == nil {
				retried = true
				continue
			}
			return nil, err
		}
		return resp, nil
	}
}

// inlineBodyThreshold is the maximum body size coalesced into the HTTP/1.1
// header buffer. Larger payloads (e.g. multi-MB multimodal bodies) are written
// directly from r.Body in a second Write to avoid doubling peak memory.
const inlineBodyThreshold = 4096

func (w *Wire) buildRequestHeaders(r Request, hostHeader, selector string, inlineBody bool) []byte {
	var b bytes.Buffer
	capHint := 512
	if inlineBody {
		capHint += len(r.Body)
	}
	b.Grow(capHint)
	method := r.Method
	if method == "" {
		method = http.MethodPost
	}
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\n", method, selector)
	has := func(name string) bool { _, ok := r.Headers.Get(name); return ok }
	// Same wire shape as the legacy gateway (CPython http.client): the client
	// adds Accept-Encoding and Content-Length first, then Host, then the
	// caller's headers in order, then Connection.
	if !has("Accept-Encoding") {
		b.WriteString("Accept-Encoding: identity\r\n")
	}
	if r.Body != nil && !has("Content-Length") {
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(r.Body))
	}
	if !has("Host") {
		fmt.Fprintf(&b, "Host: %s\r\n", hostHeader)
	}
	for _, p := range r.Headers {
		// Header injection guard: values never carry line breaks.
		if strings.ContainsAny(p.Name, "\r\n:") || strings.ContainsAny(p.Value, "\r\n") {
			continue
		}
		b.WriteString(p.Name)
		b.WriteString(": ")
		b.WriteString(p.Value)
		b.WriteString("\r\n")
	}
	if r.FreshConnection {
		b.WriteString("Connection: close\r\n\r\n")
	} else {
		b.WriteString("Connection: keep-alive\r\n\r\n")
	}
	if inlineBody && len(r.Body) > 0 {
		b.Write(r.Body)
	}
	return b.Bytes()
}

func (w *Wire) exchange(ctx context.Context, c *wireConn, r Request, hostHeader, selector string, encrypted bool) (*http.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Abort on cancellation by closing the socket; the read below then fails.
	stop := context.AfterFunc(ctx, func() { c.Close() })
	hdrTimeout := w.T.ResponseHeader
	if r.HeaderTimeout > 0 {
		hdrTimeout = r.HeaderTimeout
	}
	if hdrTimeout > 0 {
		_ = c.SetDeadline(time.Now().Add(hdrTimeout))
	}
	inlineBody := len(r.Body) <= inlineBodyThreshold
	head := w.buildRequestHeaders(r, hostHeader, selector, inlineBody)
	start := time.Now()
	n, err := c.Write(head)
	if err == nil && n != len(head) {
		err = io.ErrShortWrite
	}
	if err == nil && !inlineBody && len(r.Body) > 0 {
		bn, berr := c.Write(r.Body)
		n += bn
		if berr == nil && bn != len(r.Body) {
			berr = io.ErrShortWrite
		}
		err = berr
	}
	if r.OnPhase != nil {
		r.OnPhase("upload", time.Since(start))
	}
	if err != nil {
		stop()
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		// TLS can write part of an encrypted record and still report zero
		// plaintext bytes. Without lower-level proof it is not safe to replay.
		if n > 0 || encrypted {
			err = &AmbiguousRequestError{Err: err}
		}
		return nil, err
	}
	method := r.Method
	if method == "" {
		method = http.MethodPost
	}
	start = time.Now()
	resp, err := http.ReadResponse(c.br, &http.Request{Method: method})
	if r.OnPhase != nil {
		r.OnPhase("headers", time.Since(start))
	}
	if err != nil {
		stop()
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, &AmbiguousRequestError{Err: err}
	}
	_ = c.SetDeadline(time.Time{})
	resp.Body = &wireBody{ReadCloser: resp.Body, w: w, c: c, stop: stop, reusable: !r.FreshConnection && !resp.Close}
	return resp, nil
}

// wireBody hands the connection back to the pool once the body was read to its
// end; any other way of finishing discards the connection.
type wireBody struct {
	io.ReadCloser
	w        *Wire
	c        *wireConn
	stop     func() bool
	reusable bool

	mu   sync.Mutex
	eof  bool
	done bool
}

func (b *wireBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.mu.Lock()
		b.eof = true
		b.mu.Unlock()
	} else if err != nil {
		// Receiving headers already proves that replay is not transport-safe.
		// Preserve the underlying read error for errors.Is/errors.As callers.
		err = &AmbiguousRequestError{Err: err}
	}
	return n, err
}

func (b *wireBody) Close() error {
	b.mu.Lock()
	if b.done {
		b.mu.Unlock()
		return nil
	}
	b.done = true
	eof := b.eof
	b.mu.Unlock()
	// stop() reports false when the cancel hook already ran, i.e. the socket
	// was closed under us and must not be pooled. Close the socket before the
	// wrapped response body for an incomplete response: net/http may otherwise
	// try to drain the body and block waiting for the peer.
	alive := b.stop()
	if !eof {
		_ = b.c.Close()
	}
	_ = b.ReadCloser.Close()
	// Only pool when the reader observed EOF before Close: a reader that is
	// still in flight may otherwise have unread bytes in the connection.
	if eof && b.reusable && alive && b.c.br.Buffered() == 0 {
		b.w.putIdle(b.c)
		return nil
	}
	return b.c.Close()
}
