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
