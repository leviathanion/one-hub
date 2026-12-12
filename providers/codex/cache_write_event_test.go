package codex

import (
	"github.com/stretchr/testify/require"
	"one-api/types"
	"testing"
)

func TestCodexUsageEventPreservesCacheWriteBuckets(t *testing.T) {
	var response types.OpenAIResponsesResponses
	require.NoError(t, response.DecodeCapturedProviderJSON([]byte(`{"id":"resp_ttl","usage":{"input_tokens":20,"output_tokens":1,"input_tokens_details":{"cache_write_tokens":15,"cache_write_tokens_details":{"ttl_30m_tokens":5,"ttl_12h_tokens":10}}}}`)))
	acc := newCodexTurnUsageAccumulator()
	require.NoError(t, acc.ObserveEvent(&types.OpenAIResponsesStreamResponses{
		Type: "response.created", Response: &types.OpenAIResponsesResponses{ID: "resp_ttl", Model: "gpt-6.2-sol", ServiceTier: "ultrafast"},
	}))
	event := acc.ResolveUsageEvent(&response)
	require.Equal(t, "ultrafast", event.ServiceTier)
	require.Equal(t, "gpt-6.2-sol", event.ResponseModel)
	require.True(t, event.ProviderTokenEvidence)
	require.Equal(t, 15, event.InputTokenDetails.CacheWriteTokens)
	require.Equal(t, map[string]int{"ttl_30m_tokens": 5, "ttl_12h_tokens": 10}, event.GetExtraTokens())
}
