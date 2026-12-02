package debuglog

import (
	"net/http"
	"strings"
	"testing"
)

func TestStoreRingFilterAndClear(t *testing.T) {
	st := New(3)
	st.Record(Entry{KeyID: "k1", KeyName: "alpha", Realm: "mistral", Model: "mistral-large-2512", Status: 200, ClientBody: `{"messages":[{"role":"user","content":"hello world"}]}`})
	st.Record(Entry{KeyID: "k2", KeyName: "beta", Realm: "intl", Model: "glm-5", Status: 502, Error: "upstream failed"})
	st.Record(Entry{KeyID: "k1", KeyName: "alpha", Realm: "mistral", Model: "devstral", Status: 200})
	id4 := st.Record(Entry{KeyID: "k1", KeyName: "alpha", Realm: "codearts", Model: "deepseek", Status: 200})

	// Ring capacity 3 should have evicted entry #1.
	if _, ok := st.Get(1); ok {
		t.Fatalf("expected entry 1 to be evicted from ring of size 3")
	}
	got, ok := st.Get(id4)
	if !ok || got.Model != "deepseek" {
		t.Fatalf("Get(%d) = (%+v, %v), want deepseek", id4, got, ok)
	}

	// List returns newest first.
	list, total := st.List(Query{})
	if total != 3 || len(list) != 3 || list[0].ID != id4 {
		t.Fatalf("List() = len=%d total=%d first=%+v", len(list), total, list[0])
	}

	// Filter by key & realm.
	filtered, fTotal := st.List(Query{KeyID: "k1", Realm: "mistral"})
	if fTotal != 1 || len(filtered) != 1 || filtered[0].Model != "devstral" {
		t.Fatalf("filtered list = %+v (total=%d)", filtered, fTotal)
	}

	st.Clear()
	empty, eTotal := st.List(Query{})
	if eTotal != 0 || len(empty) != 0 {
		t.Fatalf("expected empty after Clear, got %d", eTotal)
	}
}

func TestRedactHeadersAndTruncate(t *testing.T) {
	h := http.Header{}
	h.Set("Authorization", "Bearer sk-secret-1234567890abcdef")
	h.Set("X-Api-Key", "wb-my-secret-key-9999")
	h.Set("Content-Type", "application/json")

	red := RedactHTTPHeaders(h)
	if strings.Contains(red["Authorization"], "secret-123456") {
		t.Fatalf("Authorization was not masked: %q", red["Authorization"])
	}
	if !strings.HasPrefix(red["Authorization"], "Bearer sk-s") {
		t.Fatalf("unexpected Authorization mask format: %q", red["Authorization"])
	}
	if strings.Contains(red["X-Api-Key"], "my-secret") {
		t.Fatalf("X-Api-Key was not masked: %q", red["X-Api-Key"])
	}
	if red["Content-Type"] != "application/json" {
		t.Fatalf("non-sensitive header altered: %q", red["Content-Type"])
	}

	// UTF-8 safe truncation on multi-byte Chinese text.
	raw := []byte("你好世界测试截断")
	s, trunc := TruncateBytes(raw, 7) // cuts mid-rune
	if !trunc {
		t.Fatalf("expected truncated=true")
	}
	if s != "你好" {
		t.Fatalf("expected clean UTF-8 boundary %q, got %q", "你好", s)
	}
}
