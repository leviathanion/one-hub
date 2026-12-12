package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"one-api/common/config"
	"one-api/common/requester"
	"one-api/model"
	"one-api/types"
)

func TestResponsesSearchSummaryWithoutTokensOrOutputPreservesWire(t *testing.T) {
	const body = `{"id":"resp_search","object":"response","tool_usage":{"web_search":{"num_requests":3,"future":12345678901234567890},"other":true}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	old := requester.HTTPClient
	requester.HTTPClient = server.Client()
	t.Cleanup(func() { requester.HTTPClient = old })
	proxy := ""
	provider := CreateOpenAIProvider(&model.Channel{Plugin: model.NewCustomEndpointPlugin(), Type: config.ChannelTypeCustom, Key: "sk-test", Proxy: &proxy}, server.URL)
	provider.Usage = &types.Usage{}
	response, apiErr := provider.CreateResponses(context.Background(), openAIResponsesRawRequestForTest(t, `{"model":"gpt-5","input":"hello","tool_usage":{"web_search":{"num_requests":20}}}`, "gpt-5", false, ""))
	if apiErr != nil {
		t.Fatal(apiErr)
	}
	encoded, err := json.Marshal(response)
	if err != nil || !bytes.Contains(encoded, []byte(`"future":12345678901234567890`)) {
		t.Fatalf("raw extension lost: %s %v", encoded, err)
	}
	if n := provider.Usage.ResponsesSearch.NumRequests; n == nil || *n != 3 || provider.Usage.ProviderReported {
		t.Fatalf("unexpected provider evidence: %+v", provider.Usage)
	}
}
