package codearts

import (
	"encoding/json"
	"encoding/json/jsontext"
	"strings"
)

// Some clients encode a function's parameter schema twice. Only unwrap an
// unambiguous object: guessing a schema would change the tool contract.
func stringToolSchema(tool any) json.RawMessage {
	kind, _ := objStr(tool, "type")
	if kind != "function" {
		return nil
	}
	fn, _ := objGet(tool, "function")
	s, ok := objStr(fn, "parameters")
	if !ok {
		return nil
	}
	s = strings.Trim(s, " \t\r\n")
	if len(s) == 0 || s[0] != '{' {
		return nil
	}
	raw := jsontext.Value(s)
	// Preserve raw numbers, key order and escaped strings, while rejecting
	// duplicate names, invalid Unicode, multiple roots and excessive nesting.
	if err := raw.Compact(jsontext.AllowDuplicateNames(false), jsontext.AllowInvalidUTF8(false)); err != nil {
		return nil
	}
	return json.RawMessage(raw)
}
