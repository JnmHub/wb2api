package openai

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestCodeArtsRepairsToolJSONBeforeSigning(t *testing.T) {
	env := newCodeartsEnv(t, codeartsSSE)
	resp := env.post(t, `{"model":"deepseek-v4.1-flash","stream":true,"max_completion_tokens":32000,
		"tools":[{"type":"function","function":{"name":"scene","parameters":"{\"type\":\"object\",\"properties\":{\"asset\":{\"type\":\"integer\"}}}"}}],
		"messages":[{"role":"user","content":"Find the scene"},
			{"role":"assistant","tool_calls":[{"id":"call_scene","type":"function","function":{"name":"scene","arguments":{"asset":9007199254740993}}}]},
			{"role":"tool","tool_call_id":"call_scene","content":"original tool result"},
			{"role":"user","content":"Continue"}]}`)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(data), "[DONE]") {
		t.Fatalf("unexpected response: status=%d, err=%v", resp.StatusCode, err)
	}
	<-env.events
	var wire struct {
		Tools []struct {
			Function struct{ Parameters json.RawMessage }
		}
		Messages []struct {
			Role, Content string
			ToolCallID    string `json:"tool_call_id"`
			ToolCalls     []struct {
				ID       string
				Function struct{ Name, Arguments string }
			} `json:"tool_calls"`
		}
		MaxCompletionTokens int `json:"max_completion_tokens"`
	}
	if err := json.Unmarshal(env.body, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Tools) != 1 || string(wire.Tools[0].Function.Parameters) != `{"type":"object","properties":{"asset":{"type":"integer"}}}` {
		t.Fatalf("unexpected tool declaration: %+v", wire.Tools)
	}
	if len(wire.Messages) != 4 || len(wire.Messages[1].ToolCalls) != 1 {
		t.Fatal("tool history was not preserved")
	}
	call := wire.Messages[1].ToolCalls[0]
	result := wire.Messages[2]
	if call.ID != "call_scene" || call.Function.Name != "scene" || call.Function.Arguments != `{"asset":9007199254740993}` ||
		result.Role != "tool" || result.ToolCallID != call.ID || result.Content != "original tool result" {
		t.Fatalf("unexpected tool call or result: %+v, %+v", call, result)
	}
	digest := sha256.Sum256(env.body)
	if env.header.Get("X-Sdk-Content-Sha256") != hex.EncodeToString(digest[:]) || wire.MaxCompletionTokens != 32000 || env.hits.Load() != 1 {
		t.Fatal("expected a single attempt signing the corrected request with the original budget")
	}
}
