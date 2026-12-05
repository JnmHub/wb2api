package chathistory

import (
	"testing"
	"wb2api/internal/jsonx"
)

func TestTokenPrefix(t *testing.T) {
	for _, tc := range []struct {
		input   string
		limit   int
		want    string
		removed int
	}{
		{`[{"role":"user","content":"甲乙丙丁"},{"role":"assistant","content":"戊"}]`, 5, `[{"role":"user","content":"甲乙"}]`, 6},
		{`[{"role":"user","content":[{"type":"text","text":"甲乙丙丁"}]}]`, 5, `[{"role":"user","content":[{"type":"text","text":"甲乙"}]}]`, 2},
		{`[{"role":"user","content":"甲"},{"role":"assistant","tool_calls":[{"id":"a"}]},{"role":"tool","tool_call_id":"a","content":"乙丙丁"}]`, 10, `[{"role":"user","content":"甲"}]`, 11},
	} {
		o, err := jsonx.UnmarshalObj([]byte(`{"messages":` + tc.input + `}`))
		if err != nil {
			t.Fatal(err)
		}
		wire, delta, err := (Limits{Tokens: tc.limit}).Marshal(o, nil)
		if err != nil || string(wire) != `{"messages":`+tc.want+`}` || delta != tc.removed {
			t.Fatalf("wire=%s delta=%d err=%v", wire, delta, err)
		}
	}
}
