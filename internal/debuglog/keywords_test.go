package debuglog

import (
	"strings"
	"testing"
)

func TestKeywordFilterOriginalBodyAndBoundedExcerpts(t *testing.T) {
	f, err := NewKeywordFilter("  阅卷  \n a+b \n A+B")
	if err != nil || len(f.Keywords) != 2 {
		t.Fatal(f, err)
	}
	for _, body := range []string{`{"instructions":"other","input":"prefix\n\u9605\u5377老师\nsuffix"}`, `{"system":[{"type":"text","text":"\u9605\u5377老师"}]}`, `{"messages":[{"content":"` + strings.Repeat("x", DefaultMaxBodyBytes) + `\n阅卷老师"}]}`} {
		hits := f.Match([]byte(body))
		if len(hits) != 1 || hits[0] != "阅卷老师" {
			t.Fatalf("unexpected excerpts: %v", hits)
		}
	}
	if hits := f.Match([]byte(`{"model":"A+B","image_url":"data:image/png;base64,A+B"}`)); len(hits) != 1 || hits[0] != "A+B" {
		t.Fatal(hits)
	}
	if f, _ := NewKeywordFilter(" \n"); f != nil {
		t.Fatal("empty filter should be off")
	}
}
