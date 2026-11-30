package codearts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"wb2api/internal/jsonx"
)

func TestCodeArtsStringToolSchema(t *testing.T) {
	const schema = `{ "type":"object", "properties":{"piece":{"type":"integer","maximum":9007199254740993}}, "x-weight":1.2300e+11 }`
	const wantSchema = `{"type":"object","properties":{"piece":{"type":"integer","maximum":9007199254740993}},"x-weight":1.2300e+11}`
	for _, name := range []string{"mesh", strings.Repeat("mesh_", 17)} {
		input := newObj(t, fmt.Sprintf(`{"messages":[{"role":"user","content":"model"}],"tools":[{"type":"function","function":{"name":"other","parameters":{"type":"object"}}},{"type":"function","function":{"name":%q,"strict":true,"description":"geometry","parameters":%q}}],"tool_choice":{"type":"function","function":{"name":%q}}}`, name, schema, name))
		before, _ := jsonx.Marshal(input)
		body, aliases, _, err := PrepareBodyWithBudget(input, "deepseek-v4.1-flash", "")
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Tools []struct {
				Function struct {
					Name, Description string
					Strict            bool
					Parameters        json.RawMessage
				}
			}
			Choice string `json:"tool_choice"`
		}
		if err := json.Unmarshal(body, &wire); err != nil {
			t.Fatal(err)
		}
		if len(wire.Tools) != 1 || wire.Choice != "required" {
			t.Fatalf("named selection changed: %s", body)
		}
		fn := wire.Tools[0].Function
		if string(fn.Parameters) != wantSchema || aliases.RestoreName(fn.Name) != name || !fn.Strict || fn.Description != "geometry" {
			t.Fatalf("unexpected wire function: %s", body)
		}
		if after, _ := jsonx.Marshal(input); !bytes.Equal(before, after) {
			t.Fatal("wire conversion mutated the client request")
		}
	}
}

func TestCodeArtsToolSchemaPreservesOtherValues(t *testing.T) {
	for _, schema := range []any{
		map[string]any{"type": "object"}, []any{}, nil, true,
		"[]", "null", `"{\"type\":\"object\"}"`, `{"type":}`, `{}{}`,
		`{"properties":{"a":{"type":"number","\u0074ype":"string"}}}`,
		`{"type":"object","description":"\ud800"}`,
		`{"items":` + strings.Repeat("[", 10001) + "0" + strings.Repeat("]", 10001) + "}",
	} {
		param, err := json.Marshal(schema)
		if err != nil {
			t.Fatal(err)
		}
		input := newObj(t, `{"messages":[],"tools":[{"type":"function","function":{"name":"mesh","parameters":`+string(param)+`}}]}`)
		body, _, err := PrepareBody(input, "deepseek-v4.1-flash", "")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(body, append([]byte(`"parameters":`), param...)) {
			t.Fatalf("changed schema %q", string(param)[:min(len(param), 80)])
		}
	}
}
