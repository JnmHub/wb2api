package mistral

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"wb2api/internal/upstream/identity"
)

// DefaultTimeout bounds the control-plane calls (catalogue, billing). A chat
// turn is bounded by the gateway, not here.
const DefaultTimeout = 30 * time.Second

// Client speaks the Mistral API: a plain OpenAI chat endpoint plus the billing
// reads. One client serves every key; the key travels in the header, so there
// is no per-account state on the client.
type Client struct {
	// HTTP is the transport; nil means a client with DefaultTimeout.
	HTTP *http.Client
	// Base overrides LlmBase() (tests, proxies).
	Base string
}

// New builds a client with the configured base.
func New(httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: DefaultTimeout}
	}
	return &Client{HTTP: httpClient, Base: LlmBase()}
}

func (c *Client) base() string {
	if c != nil && c.Base != "" {
		return strings.TrimRight(c.Base, "/")
	}
	return LlmBase()
}

func (c *Client) http() *http.Client {
	if c != nil && c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: DefaultTimeout}
}

// Model is one catalogue entry from GET /v1/models.
type Model struct {
	ID            string
	Name          string
	OwnedBy       string
	ContextWindow int64
	// Vision is true when the upstream advertises the capability; when it
	// says nothing the preset decides.
	Vision bool
	// CompletionChat reports explicit chat support when selecting a verification model.
	CompletionChat bool
	// MaxOutput is the preset's ceiling (the catalogue does not publish it).
	MaxOutput int64
}

// Models lists what this key may call.
func (c *Client) Models(ctx context.Context, key string) ([]Model, error) {
	resp, err := c.Do(ctx, http.MethodGet, c.base()+ModelsPath, authHeaders(key), nil)
	if err != nil {
		return nil, fmt.Errorf("mistral 模型目录请求失败: %w", err)
	}
	if resp.Unauthorized() {
		return nil, ErrKeyRejected
	}
	if !resp.OK() {
		return nil, fmt.Errorf("mistral 模型目录请求失败（HTTP %d）: %s", resp.Status, resp.Message)
	}
	rows, _ := resp.Data["data"].([]any)
	if rows == nil {
		if list, ok := resp.Raw["data"].([]any); ok {
			rows = list
		}
	}
	out := make([]Model, 0, len(rows))
	for _, row := range rows {
		m, ok := row.(map[string]any)
		if !ok {
			continue
		}
		id := strings.TrimSpace(asString(m["id"]))
		if id == "" {
			continue
		}
		entry := Model{
			ID:      id,
			Name:    firstNonEmpty(asString(m["name"]), id),
			OwnedBy: asString(m["owned_by"]),
		}
		if n, ok := intValue(m["max_context_length"]); ok {
			entry.ContextWindow = n
		}
		if caps, ok := m["capabilities"].(map[string]any); ok {
			entry.CompletionChat, _ = caps["completion_chat"].(bool)
			if v, ok := caps["vision"].(bool); ok {
				entry.Vision = v
			}
		}
		if p := Preset(id); p != nil {
			if entry.ContextWindow <= 0 {
				entry.ContextWindow = p.ContextWindow
			}
			entry.MaxOutput = p.MaxTokens
		}
		out = append(out, entry)
	}
	return out, nil
}

// Plan is the subscription and budget state a Mistral key reports.
type Plan struct {
	Name   string
	Status string
	// CreditUSD is the remaining official budget (from /v1/billing/budget or /subscription).
	CreditUSD   float64
	HasCredit   bool
	PaygEnabled bool
	Budget      *BudgetSnapshot
}

// Subscription reads GET /v1/billing/subscription.
func (c *Client) Subscription(ctx context.Context, key string) (*Plan, error) {
	resp, err := c.Do(ctx, http.MethodGet, c.base()+SubscriptionPath, authHeaders(key), nil)
	if err != nil {
		return nil, fmt.Errorf("mistral 订阅查询失败: %w", err)
	}
	if resp.Unauthorized() {
		return nil, ErrKeyRejected
	}
	if !resp.OK() {
		return nil, fmt.Errorf("mistral 订阅查询失败（HTTP %d）: %s", resp.Status, resp.Message)
	}
	data := resp.Data
	plan := &Plan{
		Name:   firstNonEmpty(asString(data["plan_name"]), asString(data["plan"]), asString(data["name"])),
		Status: firstNonEmpty(asString(data["status"]), asString(data["state"])),
	}
	for _, field := range []string{"credit_balance", "balance", "credits", "remaining_credit"} {
		if f, ok := floatValue(data[field]); ok {
			plan.CreditUSD, plan.HasCredit = f, true
			break
		}
	}
	return plan, nil
}

// UsageDay is one day of month-to-date spend.
type UsageDay struct {
	Date string
	USD  float64
}

// Usage reads GET /v1/billing/usage for a month-to-date window. The endpoint is
// only routed on some deployments; an unrouted path answers 404 and the caller
// falls back to the local estimate.
func (c *Client) Usage(ctx context.Context, key string, from, to time.Time) ([]UsageDay, error) {
	url := fmt.Sprintf("%s%s?start_date=%s&end_date=%s", c.base(), UsagePath,
		from.UTC().Format("2006-01-02"), to.UTC().Format("2006-01-02"))
	resp, err := c.Do(ctx, http.MethodGet, url, authHeaders(key), nil)
	if err != nil {
		return nil, fmt.Errorf("mistral 用量查询失败: %w", err)
	}
	if resp.Unauthorized() {
		return nil, ErrKeyRejected
	}
	if !resp.OK() {
		return nil, fmt.Errorf("mistral 用量查询失败（HTTP %d）: %s", resp.Status, resp.Message)
	}
	rows, _ := resp.Data["data"].([]any)
	out := make([]UsageDay, 0, len(rows))
	for _, row := range rows {
		m, ok := row.(map[string]any)
		if !ok {
			continue
		}
		day := UsageDay{Date: firstNonEmpty(asString(m["date"]), asString(m["day"]))}
		for _, field := range []string{"cost", "amount", "total"} {
			if f, ok := floatValue(m[field]); ok {
				day.USD = f
				break
			}
		}
		out = append(out, day)
	}
	return out, nil
}

// Usage is one normalised token record from a chat response.
type Usage struct {
	Input  int64
	Output int64
	Cached int64
}

// NormalizeUsage folds the several usage shapes Mistral returns into one
// record. A body without token figures yields nil (nothing to bill).
func NormalizeUsage(raw map[string]any) *Usage {
	if raw == nil {
		return nil
	}
	in, hasIn := intValue(raw["prompt_tokens"])
	if !hasIn {
		in, hasIn = intValue(raw["input_tokens"])
	}
	out, hasOut := intValue(raw["completion_tokens"])
	if !hasOut {
		out, hasOut = intValue(raw["output_tokens"])
	}
	if !hasIn && !hasOut {
		return nil
	}
	cached := int64(0)
	if d, ok := raw["prompt_tokens_details"].(map[string]any); ok {
		if n, ok := intValue(d["cached_tokens"]); ok {
			cached = n
		}
	}
	if d, ok := raw["input_tokens_details"].(map[string]any); ok && cached == 0 {
		if n, ok := intValue(d["cached_tokens"]); ok {
			cached = n
		}
	}
	if n, ok := intValue(raw["cache_read_input_tokens"]); ok && cached == 0 {
		cached = n
	}
	return &Usage{Input: in, Output: out, Cached: cached}
}

// ExtractUsage pulls {model, usage} out of one JSON document: a whole
// non-streamed body, or one SSE event. Both the chat and the responses shapes
// nest usage under the response object.
func ExtractUsage(doc map[string]any) (string, *Usage) {
	if doc == nil {
		return "", nil
	}
	for _, cand := range []map[string]any{doc, asMap(doc["response"]), asMap(doc["data"])} {
		if cand == nil {
			continue
		}
		if u, ok := cand["usage"].(map[string]any); ok {
			if parsed := NormalizeUsage(u); parsed != nil {
				return firstNonEmpty(asString(cand["model"]), asString(doc["model"])), parsed
			}
		}
	}
	return "", nil
}

func readAllLimited(r io.Reader, limit int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, limit))
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	case json.Number:
		return t.String()
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func intValue(v any) (int64, bool) {
	switch t := v.(type) {
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i, true
		}
		if f, err := t.Float64(); err == nil {
			return int64(f), true
		}
	case float64:
		return int64(t), true
	case int64:
		return t, true
	case int:
		return int64(t), true
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return 0, false
		}
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return int64(f), true
		}
	}
	return 0, false
}

func floatValue(v any) (float64, bool) {
	switch t := v.(type) {
	case json.Number:
		if f, err := t.Float64(); err == nil {
			return f, true
		}
	case float64:
		return t, true
	case int64:
		return float64(t), true
	case int:
		return float64(t), true
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return 0, false
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// businessCode reads error.code as a number, for diagnostics only.
func businessCode(body map[string]any) (int, bool) {
	if e, ok := body["error"].(map[string]any); ok {
		if n, ok := intValue(e["code"]); ok {
			return int(n), true
		}
	}
	if n, ok := intValue(body["code"]); ok {
		return int(n), true
	}
	return 0, false
}

// codeTextOf reads error.code as text (some deployments answer \"invalid_api_key\").
func codeTextOf(body map[string]any) string {
	for _, v := range []any{body["code"], pathOf(body, "error", "code"), pathOf(body, "error", "type")} {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func pathOf(body map[string]any, keys ...string) any {
	var cur any = body
	for _, k := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[k]
	}
	return cur
}

// MarshalBody is a helper for callers that hold a raw map.
func MarshalBody(v any) ([]byte, error) { return json.Marshal(v) }

// ProbeKey validates a key without spending tokens: a catalogue read is free on
// every deployment and answers 401 for a dead key.
func ProbeKey(ctx context.Context, key string) error {
	_, err := New(nil).Models(ctx, key)
	return err
}

// Header name the gateway forwards so prompt caching stays per conversation.
const SessionHeader = "X-Session-Id"

var _ = identity.Headers{}
