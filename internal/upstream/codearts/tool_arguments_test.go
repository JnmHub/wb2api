package codearts

import (
	"bytes"
	"testing"

	"wb2api/internal/jsonx"
)

func TestNormalizeToolArgumentsChangesOnlyObjectValuedCalls(t *testing.T) {
	original := newObj(t, `{
		"messages":[
			{"role":"assistant","content":"接下来\n检查","reasoning_content":"keep","tool_calls":[
				{"id":"one","type":"function","function":{"name":"mesh","arguments":{"z":9007199254740993,"note":"引号\"\\\n","values":[1e-60,null,{"enabled":true}]}}},
				{"id":"two","function":{"name":"mesh","arguments":" { \"n\": 5 } "}},
				{"id":"three","function":{"name":"mesh","arguments":null}},
				{"id":"four","function":{"name":"mesh","arguments":[1,2]}},
				{"id":"five","function":{"name":"mesh"}},
				{"id":"six","function":{"name":"mesh","arguments":{}}}
			]},
			{"role":"tool","tool_call_id":"one","content":{"data":[10]}},
			{"role":"user","content":"continue","tool_calls":[{"function":{"arguments":{"keep":true}}}]}
		]}`)
	before, err := jsonx.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	out := original.Clone()
	if err := normalizeToolArguments(out); err != nil {
		t.Fatal(err)
	}
	msgs, _ := out.Arr("messages")
	raw, _ := objGet(msgs[0], "tool_calls")
	calls := raw.([]any)
	for i, want := range map[int]string{
		0: `{"z":9007199254740993,"note":"引号\"\\\n","values":[1e-60,null,{"enabled":true}]}`,
		1: ` { "n": 5 } `,
		5: "{}",
	} {
		fn, _ := objGet(calls[i], "function")
		if got, _ := objStr(fn, "arguments"); got != want {
			t.Fatalf("call %d arguments: %q, want %q", i, got, want)
		}
	}
	wire, err := jsonx.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	// Recover just the two rewritten fields and compare the entire request.
	// This also checks all other messages, unset/null/array arguments and IDs.
	restored := newObj(t, string(wire))
	rm, _ := restored.Arr("messages")
	rc, _ := objGet(rm[0], "tool_calls")
	for _, i := range []int{0, 5} {
		fn, _ := objGet(rc.([]any)[i], "function")
		s, _ := objStr(fn, "arguments")
		objSet(fn, "arguments", newObj(t, s))
	}
	got, _ := jsonx.Marshal(restored)
	if !bytes.Equal(got, before) {
		t.Fatal("other fields changed")
	}
	got, _ = jsonx.Marshal(original)
	if !bytes.Equal(got, before) {
		t.Fatal("original request changed")
	}
	if err := normalizeToolArguments(out); err != nil {
		t.Fatal(err)
	}
	got, _ = jsonx.Marshal(out)
	if !bytes.Equal(got, wire) {
		t.Fatal("normalization double-encoded a call")
	}
}
