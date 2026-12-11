package custom

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"strings"
	"testing"

	"wb2api/internal/jsonx"
	"wb2api/internal/upstream/chathistory"
)

func TestOpenDesignEcoLongInputRetainsEveryMessage(t *testing.T) {
	left := "START " + strings.Repeat("apple ", 30000)
	right := "MID " + strings.Repeat("apple ", 30000) + "END"
	const model = "deepseek-v4.1-flash-eco"
	for _, texts := range [][]string{{left + right}, {left, right}} {
		var messages []any
		for _, text := range texts {
			messages = append(messages, map[string]any{"role": "user", "content": text})
		}
		p := jsonx.NewObj()
		p.Set("messages", messages)
		p.Set("max_tokens", 512)
		wire, removed, err := PrepareOpenDesign(p, model, 0, chathistory.Limits{}, Model{ContextWindow: 1048000, InputBudget: 328000, MaxOutput: 128000})
		if err != nil || removed.RemovedTokens != 0 {
			t.Fatalf("admission=%+v error=%v", removed, err)
		}
		var got struct{ Messages []struct{ Content string } }
		if err := json.Unmarshal(wire, &got); err != nil || len(got.Messages) != len(texts) {
			t.Fatalf("messages=%d error=%v", len(got.Messages), err)
		}
		for i, text := range texts {
			if sha256.Sum256([]byte(text)) != sha256.Sum256([]byte(got.Messages[i].Content)) {
				t.Fatalf("message %d changed", i)
			}
		}
	}
}

func TestOpenDesignNormalizeAndBoundImages(t *testing.T) {
	models, err := ParseModelsBody([]byte(`{"data":[{"id":"vision","architecture":{"input_modalities":["text","image"]},"metadata":{"context_limit":1048000,"context_budget":232000,"output_budget":32000}}]}`))
	if err != nil || len(models) != 1 || models[0].InputBudget != 232000 || models[0].MaxOutput != 32000 || models[0].ContextWindow != 1048000 || !models[0].Vision {
		t.Fatalf("model limits: %+v, %v", models, err)
	}
	var pngBytes bytes.Buffer
	if err := png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	inline := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(pngBytes.Bytes())
	p, err := jsonx.UnmarshalObj([]byte(`{"temperature":"3.5","top_p":0,"max_output_tokens":900000,"stream":false,"stream_options":{"include_usage":true},"stop":[1,"a","b","c","d","e"],"tool_choice":"required","private_extra":12}`))
	if err != nil {
		t.Fatal(err)
	}
	parts := []any{}
	for i := 0; i < 9; i++ {
		parts = append(parts, map[string]any{"type": "image_url", "image_url": inline})
	}
	parts = append(parts, map[string]any{"type": "image_url", "image_url": "data:image/png;base64,bm90LWEtcG5n"})
	p.Set("messages", []any{map[string]any{"role": "user", "content": parts}})
	before, _ := jsonx.Marshal(p)
	wire, _, err := PrepareOpenDesign(p, "vision", 0, chathistory.Limits{}, models[0])
	if err != nil {
		t.Fatal(err)
	}
	after, _ := jsonx.Marshal(p)
	if !bytes.Equal(before, after) {
		t.Fatal("caller payload mutated")
	}
	var doc map[string]any
	if err := json.Unmarshal(wire, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["temperature"] != 2.0 || doc["top_p"] != 0.01 || doc["max_tokens"] != 32000.0 || len(doc["stop"].([]any)) != 4 {
		t.Fatalf("incorrect wire options %v", doc)
	}
	for _, k := range []string{"max_output_tokens", "stream_options", "private_extra", "tool_choice"} {
		if _, ok := doc[k]; ok {
			t.Fatal(k)
		}
	}
	if bytes.Count(wire, []byte("data:image/png;base64,")) != 8 || bytes.Count(wire, []byte("[image omitted:")) != 2 {
		t.Fatal("unexpected media sent")
	}
}

func TestOpenDesignContextProtectsCurrentToolRound(t *testing.T) {
	p, err := jsonx.UnmarshalObj([]byte(`{"max_tokens":128,"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"tool_choice":{"type":"function","function":{"name":"f"}},"messages":[{"role":"system","content":"policy"},{"role":"user","content":"OLD"},{"role":"assistant","content":"old answer"},{"role":"user","content":"current question"},{"role":"assistant","tool_calls":[{"id":"call1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call1","content":"result"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	msgs, _ := p.Arr("messages")
	msgs[1].(*jsonx.Obj).Set("content", strings.Repeat("OLD", 2000))
	info := Model{ContextWindow: 2048, InputBudget: 1800, MaxOutput: 512}
	wire, removed, err := PrepareOpenDesign(p, "m", 8, chathistory.Limits{Bytes: 1500, Tokens: 1500}, info)
	if err != nil || removed.RemovedTokens == 0 || len(wire) > 1500 {
		t.Fatalf("wire=%d admission=%+v err=%v", len(wire), removed, err)
	}
	for _, s := range []string{"policy", "current question", "tool_call_id", "tool_calls", "call1", "tool_choice", `"content":"result"`} {
		if !bytes.Contains(wire, []byte(s)) {
			t.Fatalf("lost %s", s)
		}
	}
	if bytes.Contains(wire, []byte("OLD")) {
		t.Fatal("old turn survived")
	}
	msgs[5].(*jsonx.Obj).Set("content", strings.Repeat("工具結果", 3000))
	wire, _, err = PrepareOpenDesign(p, "m", 8, chathistory.Limits{Bytes: 1500}, info)
	var exceeded *chathistory.BudgetError
	if !errors.As(err, &exceeded) || wire != nil || exceeded.RemovedTurns != 1 || exceeded.ProtectedCost <= int(info.InputBudget) {
		t.Fatalf("oversize current tool result: %v", err)
	}
}

func TestOpenDesignLargeToolsAndExactByteLimit(t *testing.T) {
	const model = "deepseek-v4.1-flash-eco"
	p, err := jsonx.UnmarshalObj([]byte(`{"max_tokens":128,"messages":[{"role":"system","content":"policy"},{"role":"user","content":"question"}],"tools":[{"type":"function","function":{"name":"example","parameters":{"type":"object"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	tools, _ := p.Arr("tools")
	fn, _ := tools[0].(*jsonx.Obj).Obj("function")
	desc := strings.Repeat("Inspect configuration. ", 17000)
	fn.Set("description", desc)
	info := Model{ContextWindow: 1048000, InputBudget: 328000, MaxOutput: 128000}
	wire, removed, err := PrepareOpenDesign(p, model, 8, chathistory.Limits{}, info)
	if err != nil || removed.RemovedTokens != 0 || removed.SingleAttempt || len(wire) <= 328000 || !bytes.Contains(wire, []byte(desc)) {
		t.Fatalf("large tools: bytes=%d admission=%+v err=%v", len(wire), removed, err)
	}
	if _, _, err = PrepareOpenDesign(p, model, 8, chathistory.Limits{Bytes: len(wire)}, info); err != nil {
		t.Fatalf("exact byte ceiling: %v", err)
	}
	limit := len(wire) - 1
	_, _, err = PrepareOpenDesign(p, model, 8, chathistory.Limits{Bytes: limit}, info)
	var exceeded *chathistory.BudgetError
	if !errors.As(err, &exceeded) || exceeded.BudgetType != "request_bytes" || exceeded.Budget != limit || exceeded.ToolCost == 0 || exceeded.ProtectedCost == 0 || exceeded.FixedCost+exceeded.ProtectedCost != len(wire) {
		t.Fatalf("wrong byte rejection: %+v", exceeded)
	}
}

func TestOpenDesignEcoRecountsBeforeTrimming(t *testing.T) {
	const model = "deepseek-v4.1-flash-eco"
	const budget = 328000
	info := Model{ContextWindow: 1048000, InputBudget: budget, MaxOutput: 128000}
	for _, shape := range []string{"old_margin_plus_650", "budget_plus_650", "protected_messages", "tools_alone"} {
		t.Run(shape, func(t *testing.T) {
			p, err := jsonx.UnmarshalObj([]byte(`{"max_tokens":128,"messages":[{"role":"system","content":"Follow the project policy."},{"role":"user","content":"Read the log."},{"role":"assistant","content":"Ready."},{"role":"user","content":"Find the final timestamp."}],"tools":[{"type":"function","function":{"name":"lookup","description":"Find matching timestamps.","parameters":{"type":"object","properties":{"timestamp":{"type":"integer"}}}}}]}`))
			if err != nil {
				t.Fatal(err)
			}
			msgs, _ := p.Arr("messages")
			question := msgs[3].(*jsonx.Obj)
			tools, _ := p.Arr("tools")
			fn, _ := tools[0].(*jsonx.Obj).Obj("function")
			switch shape {
			case "old_margin_plus_650", "budget_plus_650":
				wire, _, err := PrepareOpenDesign(p, model, 0, chathistory.Limits{}, info)
				if err != nil {
					t.Fatal(err)
				}
				base, err := jsonx.UnmarshalObj(wire)
				if err != nil {
					t.Fatal(err)
				}
				envelope := base.Clone()
				envelope.Set("messages", []any{})
				fixed, err := jsonx.Marshal(envelope)
				if err != nil {
					t.Fatal(err)
				}
				n, err := odEstimatedTokens(fixed, base)
				if err != nil {
					t.Fatal(err)
				}
				target := budget + 650
				if shape == "old_margin_plus_650" {
					target -= 6560
				}
				log := strings.Repeat("1700000000,", (target-n)/11) + strings.Repeat("0", (target-n)%11)
				question.Set("content", "Find the final timestamp."+log)
			case "protected_messages":
				question.Set("content", strings.Repeat("Review log entry 1700000000; ", 20000)+"Which entry was last?")
			case "tools_alone":
				fn.Set("description", strings.Repeat("Timestamp format: 1700000000; ", 20000))
			}
			wire, admission, err := PrepareOpenDesign(p, model, 0, chathistory.Limits{Bytes: 2 << 20}, info)
			if err != nil || admission.SingleAttempt || admission.RemovedTokens != 0 {
				t.Fatalf("admission=%+v err=%v", admission, err)
			}
			got, err := jsonx.UnmarshalObj(wire)
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"messages", "tools"} {
				want, _ := jsonx.Marshal(p.Get(key))
				sent, _ := jsonx.Marshal(got.Get(key))
				if !bytes.Equal(want, sent) {
					t.Fatalf("%s changed", key)
				}
			}
			if want := map[string]int{"protected_messages": 180301, "tools_alone": 200296}[shape]; want != 0 {
				n, ok := odEcoPromptTokens(got, len(wire))
				if !ok || n != want {
					t.Fatalf("provider=%d reference=%d", want, n)
				}
			}
		})
	}
}

func TestOpenDesignEcoTokenizerAgainstProviderUsage(t *testing.T) {
	p := jsonx.NewObj()
	p.Set("messages", []any{map[string]any{"role": "user", "content": "Do not use tools. Reply OK."}})
	if n, ok := odEcoPromptTokens(p, 200); !ok || n != 38 {
		t.Fatalf("plain prompt tokens=%d supported=%t", n, ok)
	}
	p.Set("tools", []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup_config", "description": strings.Repeat("Find the matching configuration and return its normalized path. ", 80), "parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}}}})
	if n, ok := odEcoPromptTokens(p, 6000); !ok || n != 1085 {
		t.Fatalf("tool prompt tokens=%d supported=%t", n, ok)
	}
	const model = "deepseek-v4.1-flash-eco"
	if _, a, err := PrepareOpenDesign(p, model, 0, chathistory.Limits{Tokens: 1085}, Model{}); err != nil || a.SingleAttempt || a.RemovedTokens != 0 {
		t.Fatalf("exact limit: admission=%+v err=%v", a, err)
	}
	wire, _, err := PrepareOpenDesign(p, model, 0, chathistory.Limits{Tokens: 1084}, Model{})
	var budget *chathistory.BudgetError
	if wire != nil || !errors.As(err, &budget) || budget.BudgetType != "history_tokens" || budget.FixedCost+budget.ProtectedCost != 1085 || budget.ToolCost == 0 || budget.ProtectedCost <= 0 {
		t.Fatalf("confirmed tool overage: %+v", budget)
	}
	current, _ := p.Arr("messages")
	p.Set("messages", append([]any{map[string]any{"role": "user", "content": strings.Repeat("old data ", 500)}, map[string]any{"role": "assistant", "content": "finished"}}, current...))
	wire, a, err := PrepareOpenDesign(p, model, 0, chathistory.Limits{Tokens: 1085}, Model{})
	if err != nil || a.RemovedTokens == 0 || a.SingleAttempt || bytes.Contains(wire, []byte("old data")) {
		t.Fatalf("confirmed history cut: admission=%+v err=%v", a, err)
	}
	got, err := jsonx.UnmarshalObj(wire)
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := odEcoPromptTokens(got, len(wire)); !ok || n != 1085 {
		t.Fatalf("retained prompt tokens=%d", n)
	}
}

func TestOpenDesignFlatToolsSchemaAndReplay(t *testing.T) {
	p, err := jsonx.UnmarshalObj([]byte(`{"tools":[{"type":"function","name":"ping","strict":true,"parameters":{"type":"object","properties":{"count":{"type":"integer"}}}}],"tool_choice":{"type":"function","name":"ping"},"response_format":{"type":"json_schema","name":"reply","schema":{"type":"object"},"strict":true},"messages":[{"role":"user","content":{"request":"ping"}},{"role":"assistant","content":null,"tool_calls":[{"id":"call1","type":"function","function":{"name":"ping","arguments":{"count":3}}}]},{"role":"tool","tool_call_id":"call1","content":{"result":"pong"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	before, _ := jsonx.Marshal(p)
	wire, _, err := PrepareOpenDesign(p, "m", 8, chathistory.Limits{}, Model{})
	if err != nil {
		t.Fatal(err)
	}
	after, _ := jsonx.Marshal(p)
	if !bytes.Equal(before, after) {
		t.Fatal("replay modified caller payload")
	}
	for _, s := range []string{`"function":{"name":"ping","parameters":`, `"strict":true`, `"tool_choice":{"function":{"name":"ping"}`, `"json_schema":{"name":"reply","schema":{"type":"object"}`, `"content":"{\"request\":\"ping\"}"`, `"arguments":"{\"count\":3}"`, `"tool_call_id":"call1","content":"{\"result\":\"pong\"}"`} {
		if !bytes.Contains(wire, []byte(s)) {
			t.Fatalf("missing %s in %s", s, wire)
		}
	}
}

func TestOpenDesignEcoCompatibilityDoesNotMutateReplay(t *testing.T) {
	p, err := jsonx.UnmarshalObj([]byte(`{"tools":[{"type":"function","name":"read","parameters":{"type":"array","minItems":2,"items":{"$ref":"#/$defs/path"},"$defs":{"path":{"type":"string"}}}}],"messages":[{"role":"user","content":[{"type":"file","file":{"filename":"x.txt","file_data":"aGk="}}]},{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"read","arguments":[1,9007199254740993]}}]},{"role":"tool","tool_call_id":"c","content":"ok"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	before, _ := jsonx.Marshal(p)
	wire, a, err := PrepareOpenDesign(p, "deepseek-v4.1-flash-eco", 8, chathistory.Limits{}, Model{})
	if err != nil || !a.ArrayTools["read"] {
		t.Fatalf("admission=%+v err=%v", a, err)
	}
	for _, s := range []string{`"text":"hi"`, `"minItems":2`, `"$ref":"#/$defs/path"`, `"$defs":{"path":{"type":"string"}}`, `"arguments":"{\"items\":[1,9007199254740993]}"`} {
		if !bytes.Contains(wire, []byte(s)) {
			t.Fatalf("not retained: %s", s)
		}
	}
	after, _ := jsonx.Marshal(p)
	if !bytes.Equal(before, after) {
		t.Fatal("compatibility mutated input")
	}
	wire, a, err = PrepareOpenDesign(p, "another-model", 8, chathistory.Limits{}, Model{})
	if err != nil || len(a.ArrayTools) != 0 || !bytes.Contains(wire, []byte(`"type":"file"`)) || !bytes.Contains(wire, []byte(`"parameters":{"type":"array"`)) {
		t.Fatalf("unexpected conversion for other model: %v", err)
	}
}
