package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

// Tool argument deltas may split anywhere, including inside a quoted string.
// Keep wrapped arguments until the complete value arrives; names, IDs, other
// tools and ordinary content continue streaming. Never execute the tool here.
type ecoArrayStream struct {
	names    map[string]bool
	calls    map[[2]int]*ecoArrayCall
	buffered int
}

type ecoArrayCall struct {
	name            string
	args            bytes.Buffer
	depth           int
	quoted, escaped bool
}

var errEcoArrayArguments = errors.New("upstream returned invalid arguments for an array tool")

func (s *ecoArrayStream) rewrite(choice int, delta rawObj) (bool, error) {
	if len(s.names) == 0 || delta["tool_calls"] == nil {
		return false, nil
	}
	var calls []rawObj
	if err := json.Unmarshal(delta["tool_calls"], &calls); err != nil {
		return false, errEcoArrayArguments
	}
	changed := false
	for pos, call := range calls {
		var fn rawObj
		if len(call["function"]) == 0 {
			continue
		}
		if json.Unmarshal(call["function"], &fn) != nil {
			return false, errEcoArrayArguments
		}
		idx := pos
		if raw := call["index"]; raw != nil {
			if err := json.Unmarshal(raw, &idx); err != nil {
				return false, errEcoArrayArguments
			}
		}
		key := [2]int{choice, idx}
		if s.calls == nil {
			s.calls = make(map[[2]int]*ecoArrayCall)
		}
		state := s.calls[key]
		if state == nil {
			state = &ecoArrayCall{}
			s.calls[key] = state
		}
		state.name += rawString(fn["name"])
		if !s.names[state.name] {
			continue
		}
		piece := rawString(fn["arguments"])
		if strings.TrimSpace(piece) == "" && state.args.Len() == 0 {
			continue
		}
		s.buffered += len(piece)
		if s.buffered > 8<<20 {
			return false, errors.New("upstream array tool arguments exceed relay buffer")
		}
		state.args.WriteString(piece)
		for i := 0; i < len(piece); i++ {
			c := piece[i]
			switch {
			case state.escaped:
				state.escaped = false
			case state.quoted && c == '\\':
				state.escaped = true
			case c == '"':
				state.quoted = !state.quoted
			case !state.quoted && (c == '{' || c == '['):
				state.depth++
			case !state.quoted && (c == '}' || c == ']'):
				state.depth--
			}
		}
		args := ""
		if state.depth <= 0 && !state.quoted {
			b := bytes.TrimSpace(state.args.Bytes())
			if len(b) == 0 || !json.Valid(b) {
				return false, errEcoArrayArguments
			}
			if b[0] == '{' {
				var wrapper rawObj
				if json.Unmarshal(b, &wrapper) != nil || len(wrapper) != 1 {
					return false, errEcoArrayArguments
				}
				b = wrapper["items"]
			}
			if len(b) == 0 || b[0] != '[' {
				return false, errEcoArrayArguments
			}
			args = string(b)
			s.buffered -= state.args.Len()
			state.args = bytes.Buffer{}
		}
		fn["arguments"], _ = json.Marshal(args)
		call["function"], _ = json.Marshal(fn)
		changed = true
	}
	if changed {
		delta["tool_calls"], _ = json.Marshal(calls)
	}
	return changed, nil
}
