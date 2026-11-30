package codearts

import (
	"encoding/json"
	"testing"
)

func TestModelArtsErrorDiagnostic(t *testing.T) {
	const code = ModelArtsInvalidRequestCode
	const limit = code + ": input token limit is 1048576"
	const pair = code + ": tool_use must be followed immediately by matching tool_result blocks"
	for _, tc := range []struct {
		name, vendor, msg, nested, param, want string
	}{
		{"limit", code, "Input token limit is 1048576.", "", "", limit},
		{"wrapped limit", code, "上游报告 " + code + "：input token limit is 1048576", "", "", limit},
		{"nested", code, "invalid parameters", "input token limit is 1048576", "", limit},
		{"nested code only", "", "", "input token limit is 1048576", "", limit},
		{"known image field", code, "the content of image_url.url field is unsafe", "", "", code + ": the content of image_url.url field is unsafe"},
		{"paired field", code, "messages.51.2: `tool_use` ids were found without `tool_result` blocks immediately after: call_private", "", "", pair},
		{"safe param", code, "", "error for secret body", "tools[15].function.parameters", code + ": invalid parameter tools[15].function.parameters"},
		{"unsafe param", code, "", "invalid request parameters", "tools[15].function.parameters.secret", ""},
		{"private suffix", code, "input token limit is 1048576. Here is the user's prompt", "", "", ""},
		{"private image", code, "the content of image_url.url field is unsafe: https://private.example", "", "", ""},
		{"unbounded number", code, "input token limit is 12345678901", "", "", ""},
		{"unexpected zero", code, "input token limit is 0", "", "", ""},
		{"other code", "InferHub.001001005.400", "input token limit is 1048576", "", "", ""},
		{"unexplained", code, "invalid request parameters", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"details": map[string]any{"error_msg": "input token limit is 12", "prompt": "private"}}
			if tc.vendor != "" {
				body["error_code"] = tc.vendor
				body["error_msg"] = tc.msg
			}
			if tc.nested != "" {
				body["error"] = map[string]any{"code": code, "message": tc.nested, "param": tc.param}
			}
			data, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			got := ParseChatError(data)
			if got == nil || got.Diagnostic != tc.want {
				t.Fatalf("diagnostic = %+v; want %q", got, tc.want)
			}
		})
	}
}
