package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"wb2api/internal/debuglog"
	"wb2api/internal/gateway/openai"
	"wb2api/internal/upstream/chathistory"
)

func TestLocalPrepareFailureUsageDetail(t *testing.T) {
	b := &chathistory.BudgetError{BudgetType: "request_bytes", Budget: 1234, FixedCost: 1120, ToolCost: 1020, ProtectedCost: 200, Images: 1, RemovedTurns: 2}
	row := EventFromGateway(openai.UsageEvent{RequestID: "req-1", Status: 400, Outcome: "failed", LocalDiagnostic: b.Error(), Failure: &debuglog.FailureTrace{ErrorOrigin: "local", Stage: "prepare_opendesign", LocalCode: "context_length_exceeded", Budget: b}}, nil)
	fields := map[string]any{}
	addLatencyExtra(fields, row.Extra)
	budget, ok := fields["budget"].(*chathistory.BudgetError)
	if row.Error != b.Error() || fields["request_id"] != "req-1" || fields["error_origin"] != "local" || fields["stage"] != "prepare_opendesign" || fields["local_error_code"] != "context_length_exceeded" || fields["upstream_code"] != nil || !ok || *budget != *b {
		t.Fatalf("usage detail=%v", fields)
	}
}

// A failed row must keep the vendor code, not just "Bad Request": two 400s with
// different causes were indistinguishable before.
func TestEventFromGatewayKeepsUpstreamCode(t *testing.T) {
	ev := openai.UsageEvent{
		Model: "deepseek-v4.1-flash", Account: "a", Outcome: "failed", Status: http.StatusBadRequest,
		UpstreamCode: "InferHub.001001005.400", RequestID: "req-1",
		Shape: &openai.RequestShape{Bytes: 812, Messages: 3, Tools: 1, HasToolChoice: true, LongToolNames: 1},
	}
	row := EventFromGateway(ev, func(string) string { return "codearts" })
	if row.Error != "upstream InferHub.001001005.400" {
		t.Fatalf("error = %q", row.Error)
	}
	var extra struct {
		RequestID    string               `json:"request_id"`
		UpstreamCode string               `json:"upstream_code"`
		Shape        *openai.RequestShape `json:"request_shape"`
	}
	if err := json.Unmarshal(row.Extra, &extra); err != nil {
		t.Fatalf("extra: %v", err)
	}
	if extra.RequestID != "req-1" || extra.UpstreamCode != "InferHub.001001005.400" {
		t.Fatalf("extra = %+v", extra)
	}
	if extra.Shape == nil || extra.Shape.Bytes != 812 || extra.Shape.Tools != 1 {
		t.Fatalf("shape = %+v", extra.Shape)
	}

	// Without a code the old behaviour stands.
	plain := EventFromGateway(openai.UsageEvent{Outcome: "failed", Status: http.StatusBadRequest}, nil)
	if plain.Error != "Bad Request" {
		t.Fatalf("plain error = %q", plain.Error)
	}
}

func TestEventFromGatewayStoresRecognizedModelArtsDiagnostic(t *testing.T) {
	const msg = "InferHub.ModelArts.81001.400: input token limit is 1048576"
	for _, outcome := range []string{"failed", "upstream_aborted"} {
		ev := openai.UsageEvent{Outcome: outcome, Status: 400, UpstreamCode: "InferHub.ModelArts.81001.400", UpstreamDiagnostic: msg}
		if got := EventFromGateway(ev, nil).Error; got != msg {
			t.Fatalf("%s error = %q; want %q", outcome, got, msg)
		}
	}
}
