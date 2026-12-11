package custom

import (
	"compress/gzip"
	"embed"
	"io"
	"sync"

	"github.com/dandandujie/dsr-go/core"
	dsjson "github.com/dandandujie/dsr-go/core/jsonx"
	"github.com/dandandujie/dsr-go/encoding/tokenizer"
	"github.com/dandandujie/dsr-go/encoding/v4/dsv41"
	"wb2api/internal/jsonx"
)

// Official DeepSeek-V4.1-Flash tokenizer.json at 314113f8a7dadb388215396ba5fbee2c610a04d6.
//
//go:embed deepseek_v41_tokenizer.json.gz deepseek_v41_tokenizer.LICENSE
var odTokenizerFiles embed.FS

var odLoadTokenizer = sync.OnceValues(func() (*tokenizer.Tokenizer, error) {
	f, err := odTokenizerFiles.Open("deepseek_v41_tokenizer.json.gz")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	return tokenizer.LoadBytes(b)
})

// This limit bounds local verification work, not the size admitted upstream.
var odCountSlot = make(chan struct{}, 1)

func odEcoPromptTokens(out *jsonx.Obj, wireBytes int) (int, bool) {
	if wireBytes > 2<<20 || out.Get("functions") != nil || out.Get("response_format") != nil {
		return 0, false
	}
	if choice := out.Get("tool_choice"); choice != nil && choice != "auto" {
		return 0, false
	}
	select {
	case odCountSlot <- struct{}{}:
		defer func() { <-odCountSlot }()
	default:
		return 0, false
	}
	c := core.NewConversation()
	effort := core.ReasoningEffortHigh
	if s, ok := out.Str("reasoning_effort"); ok {
		var known bool
		effort, known = core.ParseReasoningEffort(s)
		if !known {
			return 0, false
		}
	}
	c.ReasoningEffort = &effort
	messages, _ := out.Arr("messages")
	for _, raw := range messages {
		m := odObject(raw)
		if m == nil || m.Len() != 2 {
			return 0, false
		}
		s, ok := m.Str("content")
		if !ok {
			return 0, false
		}
		switch m.Get("role") {
		case "system":
			c.Messages = append(c.Messages, core.SystemMessage(s))
		case "user":
			c.Messages = append(c.Messages, core.UserMessage(s, nil))
		case "assistant":
			c.Messages = append(c.Messages, core.AssistantMessage(s, "", nil))
		default:
			return 0, false
		}
	}
	tools, validTools := out.Arr("tools")
	if out.Has("tools") && !validTools {
		return 0, false
	}
	for _, raw := range tools {
		t := odObject(raw)
		if t == nil || t.Get("type") != "function" || t.Len() != 2 {
			return 0, false
		}
		fn := odObject(t.Get("function"))
		if fn == nil {
			return 0, false
		}
		name, ok := fn.Str("name")
		desc, hasDesc := fn.Str("description")
		if !ok || !hasDesc || fn.Len() != 3 || fn.Get("parameters") == nil {
			return 0, false
		}
		b, err := jsonx.Marshal(fn.Get("parameters"))
		if err != nil {
			return 0, false
		}
		params, err := dsjson.Parse(b)
		if err != nil {
			return 0, false
		}
		c.Tools = append(c.Tools, core.ToolDefinition{Name: name, Description: &desc, Parameters: params})
	}
	t, err := odLoadTokenizer()
	if err != nil {
		return 0, false
	}
	ids, err := dsv41.New().WithTokenizer(t).Encode(c)
	return len(ids), err == nil
}
