package relay

import (
	"strings"
	"testing"
)

func TestResponsesSearchHTTPZeroOverridesDone(t *testing.T) {
	toolUsageEvidenceRunHTTPSettlement(t, toolUsageEvidenceHTTPCase{body: strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_search","tools":[{"type":"web_search_preview"}]}}`,
		`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"item","type":"web_search_call","status":"completed","action":{"type":"search"}}}`,
		`data: {"type":"response.completed","response":{"id":"resp_search","status":"completed","tool_usage":{"web_search":{"num_requests":0}}}}`,
		`data: [DONE]`, "",
	}, "\n\n")})
}

func TestResponsesWSSearchTerminalReplacesInferredUsage(t *testing.T) {
	for _, test := range []struct {
		name, summary string
		quota         int64
	}{
		{"tool only", `"tool_usage":{"web_search":{"num_requests":2}}`, 10000},
		{"zero", `"tool_usage":{"web_search":{"num_requests":0}}`, 0},
		{"invalid", `"tool_usage":{"web_search":{"num_requests":"1"}}`, 0},
		{"终态改为 preview 并重述同项", `"tools":[{"type":"web_search_preview"}],"output":[{"id":"item","type":"web_search_call","status":"completed","action":{"type":"search"}}]`, 5000},
		{"终态只补充不同位置的新项", `"output":[{"type":"message"},{"id":"other","type":"web_search_call","status":"completed","action":{"type":"search"}}]`, 10000},
		{"exact tokens", `"tool_usage":{"web_search":{"num_requests":0}},"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}`, 5},
	} {
		t.Run(test.name, func(t *testing.T) {
			payloads := [][]byte{
				[]byte(`{"type":"response.created","response":{"id":"resp_search","tools":[{"type":"web_search"}],"tool_usage":{"web_search":{"num_requests":9}}}}`),
				[]byte(`{"type":"response.output_item.done","response_id":"resp_search","output_index":0,"item":{"id":"item","type":"web_search_call","status":"completed","action":{"type":"search"}}}`),
				[]byte(`{"type":"response.completed","response":{"id":"resp_search","status":"completed",` + test.summary + `}}`),
			}
			h := newToolUsageEvidenceNativeRelayHarness(t, toolUsageEvidenceNativeProviderFactories()[0].factory, payloads, true)
			toolUsageEvidenceWaitNativeRelayDone(t, h)
			if result := h.attempt.AppliedSettlement; result == nil || result.AppliedFinalQuota != test.quota || h.attempt.RolledBack != (test.quota == 0) {
				t.Fatalf("settlement=%+v rolledBack=%t want=%d", result, h.attempt.RolledBack, test.quota)
			}
			if !h.attempt.Usage.ResponsesSearch.GA {
				t.Fatal("created search declaration lost")
			}
		})
	}
}
