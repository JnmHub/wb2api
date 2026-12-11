// Package debuglog holds an in-memory bounded ring buffer of full structured
// request/upstream-response captures for API keys with debug mode enabled.
// Non-debug keys never allocate or write into this store.
package debuglog

import (
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"wb2api/internal/upstream/chathistory"
)

const (
	// DefaultCapacity is the number of full request captures retained in memory.
	DefaultCapacity = 100
	// DefaultMaxBodyBytes bounds each captured body (client request, upstream
	// request, upstream response) so huge multimodal payloads cannot exhaust RAM.
	DefaultMaxBodyBytes = 512 << 10 // 512 KiB
)

// PromptTrace records how the gateway resolved system-prompt rules and
// sanitization for this request.
type PromptTrace struct {
	Mode       string `json:"mode,omitempty"`
	FromRule   bool   `json:"from_rule,omitempty"`
	Replaced   bool   `json:"replaced,omitempty"`
	Sanitize   string `json:"sanitize,omitempty"`
	TextLength int    `json:"text_length,omitempty"`
}

// Attempt records one upstream HTTP call made on behalf of a client request.
type Attempt struct {
	Index             int               `json:"index"`
	AccountUID        string            `json:"account_uid,omitempty"`
	AccountNick       string            `json:"account_nick,omitempty"`
	Realm             string            `json:"realm,omitempty"`
	Product           string            `json:"product,omitempty"`
	URL               string            `json:"url,omitempty"`
	RequestHeaders    map[string]string `json:"request_headers,omitempty"`
	RequestBody       string            `json:"request_body,omitempty"`
	RequestBytes      int               `json:"request_bytes,omitempty"`
	RequestTruncated  bool              `json:"request_truncated,omitempty"`
	Status            int               `json:"status,omitempty"`
	ResponseHeaders   map[string]string `json:"response_headers,omitempty"`
	ResponseBody      string            `json:"response_body,omitempty"`
	ResponseBytes     int               `json:"response_bytes,omitempty"`
	ResponseTruncated bool              `json:"response_truncated,omitempty"`
	TransportError    string            `json:"transport_error,omitempty"`
	DurationMs        int64             `json:"duration_ms"`
}

// FailureTrace is shared by the debug capture and durable usage diagnostics.
type FailureTrace struct {
	ErrorOrigin string                   `json:"error_origin"`
	Stage       string                   `json:"stage"`
	LocalCode   string                   `json:"local_error_code,omitempty"`
	Budget      *chathistory.BudgetError `json:"budget,omitempty"`
}

// Entry is the complete debug record of one client request.
type Entry struct {
	*FailureTrace
	RemovedEmptyUserCount   int   `json:"removed_empty_user_count,omitempty"`
	RemovedEmptyUserIndices []int `json:"removed_empty_user_indices,omitempty"`

	CaptureKeywords     []string          `json:"capture_keywords,omitempty"`
	MatchedPassages     []string          `json:"matched_passages,omitempty"`
	ID                  int64             `json:"id"`
	RequestID           string            `json:"request_id,omitempty"`
	At                  int64             `json:"at"`   // unix ms
	Time                string            `json:"time"` // HH:MM:SS.mmm
	KeyID               string            `json:"key_id"`
	KeyName             string            `json:"key_name"`
	Endpoint            string            `json:"endpoint"`
	Method              string            `json:"method"`
	Path                string            `json:"path"`
	Realm               string            `json:"realm,omitempty"`
	ClientModel         string            `json:"client_model,omitempty"`
	Model               string            `json:"model,omitempty"`
	Stream              bool              `json:"stream"`
	Status              int               `json:"status,omitempty"`
	ElapsedMs           int64             `json:"elapsed_ms"`
	Error               string            `json:"error,omitempty"`
	Prompt              *PromptTrace      `json:"prompt,omitempty"`
	ClientHeaders       map[string]string `json:"client_headers,omitempty"`
	ClientBody          string            `json:"client_body,omitempty"`
	ClientBytes         int               `json:"client_bytes,omitempty"`
	ClientBodyTruncated bool              `json:"client_body_truncated,omitempty"`
	Attempts            []Attempt         `json:"attempts,omitempty"`
}

// Summary is a lightweight projection returned by the list endpoint so polling
// never transfers megabytes of request/response JSON.
type Summary struct {
	ID             int64  `json:"id"`
	RequestID      string `json:"request_id,omitempty"`
	At             int64  `json:"at"`
	Time           string `json:"time"`
	KeyID          string `json:"key_id"`
	KeyName        string `json:"key_name"`
	Endpoint       string `json:"endpoint"`
	Realm          string `json:"realm,omitempty"`
	ClientModel    string `json:"client_model,omitempty"`
	Model          string `json:"model,omitempty"`
	Stream         bool   `json:"stream"`
	Status         int    `json:"status,omitempty"`
	ElapsedMs      int64  `json:"elapsed_ms"`
	Error          string `json:"error,omitempty"`
	AccountNick    string `json:"account_nick,omitempty"`
	AttemptsCount  int    `json:"attempts_count"`
	PromptMode     string `json:"prompt_mode,omitempty"`
	PromptFromRule bool   `json:"prompt_from_rule,omitempty"`
	PromptSanitize string `json:"prompt_sanitize,omitempty"`
	ClientBytes    int    `json:"client_bytes,omitempty"`
	ResponseBytes  int    `json:"response_bytes,omitempty"`
}

// Query filters listed debug entries.
type Query struct {
	KeyID string
	Realm string
	Text  string
	Limit int
}

// Store is a thread-safe ring buffer of Entry records.
type Store struct {
	mu   sync.RWMutex
	cap  int
	next int64
	ring []Entry
	head int
	size int
}

// New creates a Store retaining at most capacity entries.
func New(capacity int) *Store {
	if capacity <= 0 {
		capacity = DefaultCapacity
	}
	return &Store{cap: capacity, ring: make([]Entry, capacity)}
}

// Capacity returns the maximum number of retained entries.
func (s *Store) Capacity() int {
	if s == nil {
		return 0
	}
	return s.cap
}

// Record stores an Entry and returns its assigned monotonic ID.
func (s *Store) Record(e Entry) int64 {
	if s == nil {
		return 0
	}
	now := time.Now()
	if e.At == 0 {
		e.At = now.UnixMilli()
	}
	if e.Time == "" {
		e.Time = time.UnixMilli(e.At).Format("15:04:05.000")
	}
	s.mu.Lock()
	s.next++
	e.ID = s.next
	s.ring[s.head] = e
	s.head = (s.head + 1) % s.cap
	if s.size < s.cap {
		s.size++
	}
	s.mu.Unlock()
	return e.ID
}

// Clear removes all stored entries.
func (s *Store) Clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	clear(s.ring)
	s.head = 0
	s.size = 0
	s.mu.Unlock()
}

// Get returns a copy of one Entry by ID.
func (s *Store) Get(id int64) (Entry, bool) {
	if s == nil || id <= 0 {
		return Entry{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := 0; i < s.size; i++ {
		idx := (s.head - 1 - i + s.cap) % s.cap
		if s.ring[idx].ID == id {
			return s.ring[idx], true
		}
	}
	return Entry{}, false
}

// List returns matching summaries in reverse chronological order (newest first).
func (s *Store) List(q Query) ([]Summary, int) {
	if s == nil {
		return []Summary{}, 0
	}
	limit := q.Limit
	if limit <= 0 || limit > s.cap {
		limit = s.cap
	}
	wantKey := strings.TrimSpace(q.KeyID)
	wantRealm := strings.ToLower(strings.TrimSpace(q.Realm))
	needle := strings.ToLower(strings.TrimSpace(q.Text))

	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]Summary, 0, min(limit, s.size))
	total := 0
	for i := 0; i < s.size; i++ {
		idx := (s.head - 1 - i + s.cap) % s.cap
		e := &s.ring[idx]
		if wantKey != "" && e.KeyID != wantKey {
			continue
		}
		if wantRealm != "" && strings.ToLower(e.Realm) != wantRealm {
			continue
		}
		if needle != "" && !matchesNeedle(e, needle) {
			continue
		}
		total++
		if len(out) < limit {
			out = append(out, summarize(e))
		}
	}
	return out, total
}

func matchesNeedle(e *Entry, needle string) bool {
	for _, text := range e.MatchedPassages {
		if strings.Contains(strings.ToLower(text), needle) {
			return true
		}
	}
	if strings.Contains(strings.ToLower(e.Model), needle) ||
		strings.Contains(strings.ToLower(e.ClientModel), needle) ||
		strings.Contains(strings.ToLower(e.KeyName), needle) ||
		strings.Contains(strings.ToLower(e.RequestID), needle) ||
		strings.Contains(strings.ToLower(e.Realm), needle) ||
		strings.Contains(strings.ToLower(e.Error), needle) ||
		strings.Contains(strings.ToLower(e.ClientBody), needle) {
		return true
	}
	for i := range e.Attempts {
		a := &e.Attempts[i]
		if strings.Contains(strings.ToLower(a.AccountNick), needle) ||
			strings.Contains(strings.ToLower(a.RequestBody), needle) ||
			strings.Contains(strings.ToLower(a.ResponseBody), needle) ||
			strings.Contains(strings.ToLower(a.TransportError), needle) {
			return true
		}
	}
	return false
}

func summarize(e *Entry) Summary {
	s := Summary{
		ID:            e.ID,
		RequestID:     e.RequestID,
		At:            e.At,
		Time:          e.Time,
		KeyID:         e.KeyID,
		KeyName:       e.KeyName,
		Endpoint:      e.Endpoint,
		Realm:         e.Realm,
		ClientModel:   e.ClientModel,
		Model:         e.Model,
		Stream:        e.Stream,
		Status:        e.Status,
		ElapsedMs:     e.ElapsedMs,
		Error:         e.Error,
		AttemptsCount: len(e.Attempts),
		ClientBytes:   e.ClientBytes,
	}
	if e.Prompt != nil {
		s.PromptMode = e.Prompt.Mode
		s.PromptFromRule = e.Prompt.FromRule
		s.PromptSanitize = e.Prompt.Sanitize
	}
	if n := len(e.Attempts); n > 0 {
		last := e.Attempts[n-1]
		s.AccountNick = last.AccountNick
		if s.AccountNick == "" {
			s.AccountNick = last.AccountUID
		}
		s.ResponseBytes = last.ResponseBytes
		if s.Status == 0 {
			s.Status = last.Status
		}
	}
	return s
}

// TruncateBytes returns a UTF-8 safe string capped at maxBytes along with a
// truncation flag.
func TruncateBytes(b []byte, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBodyBytes
	}
	if len(b) <= maxBytes {
		return string(b), false
	}
	cut := b[:maxBytes]
	for len(cut) > 0 && !utf8.Valid(cut) {
		cut = cut[:len(cut)-1]
	}
	return string(cut), true
}

func isSensitiveHeader(name string) bool {
	k := strings.ToLower(strings.TrimSpace(name))
	switch k {
	case "authorization", "proxy-authorization", "x-api-key", "api-key",
		"cookie", "set-cookie", "x-device-token", "x-access-token", "x-auth-token":
		return true
	}
	return strings.Contains(k, "token") || strings.Contains(k, "secret") || strings.Contains(k, "key")
}

func maskValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	prefix := ""
	if strings.HasPrefix(strings.ToLower(v), "bearer ") {
		prefix = v[:7]
		v = strings.TrimSpace(v[7:])
	}
	if len(v) <= 10 {
		return prefix + "••••••••"
	}
	return prefix + v[:4] + "…" + v[len(v)-4:]
}

// RedactHTTPHeaders copies http.Header into a flat map while masking secrets.
func RedactHTTPHeaders(h http.Header) map[string]string {
	if len(h) == 0 {
		return nil
	}
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		val := strings.Join(h.Values(k), ", ")
		if isSensitiveHeader(k) {
			val = maskValue(val)
		}
		out[k] = val
	}
	return out
}

// RedactHeaderMap copies a string header map while masking secrets.
func RedactHeaderMap(h map[string]string) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string]string, len(h))
	for k, v := range h {
		if isSensitiveHeader(k) {
			v = maskValue(v)
		}
		out[k] = v
	}
	return out
}
