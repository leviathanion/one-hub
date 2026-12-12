package types

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResponsesCacheWriteDetailsKeepWireFields(t *testing.T) {
	const wire = `{"cache_write_tokens_details":{"ttl_30m_tokens":0,"ttl_12h_tokens":7,"future":9007199254740993},"cached_tokens":0,"cache_write_tokens":7}`
	var details ResponsesUsageInputTokensDetails
	require.NoError(t, json.Unmarshal([]byte(wire), &details))
	got, err := json.Marshal(details)
	require.NoError(t, err)
	require.JSONEq(t, wire, string(got))
	require.Contains(t, string(got), "9007199254740993")
}

func TestResponsesCacheWriteIgnoresUnrelatedDetails(t *testing.T) {
	var usage ResponsesUsage
	require.NoError(t, json.Unmarshal([]byte(`{"input_tokens":10,"input_tokens_details":{"cache_write_tokens":7},"INPUT_TOKENS_DETAILS":{"cache_write_tokens_details":{"ttl_30m_tokens":0,"ttl_12h_tokens":7}}}`), &usage))
	require.Equal(t, map[string]int{"cache_write_tokens": 7}, usage.ToOpenAIUsage().GetExtraTokens())
}

func TestResponsesCacheWriteEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, details string
		want          map[string]int
		diagnostic    string
		conflict      bool
	}{
		{"mixed", `"cache_write_tokens":7,"cache_write_tokens_details":{"ttl_30m_tokens":3,"ttl_12h_tokens":4,"future":true}`, map[string]int{"ttl_30m_tokens": 3, "ttl_12h_tokens": 4}, "", false},
		{"explicit zero", `"cache_write_tokens":7,"cache_write_tokens_details":{"ttl_30m_tokens":0,"ttl_12h_tokens":7}`, map[string]int{"ttl_30m_tokens": 0, "ttl_12h_tokens": 7}, "", false},
		{"case-sensitive details", `"cache_write_tokens":7,"cache_write_tokens_details":{"ttl_30m_tokens":7,"ttl_12h_tokens":0},"CACHE_WRITE_TOKENS_DETAILS":{"ttl_30m_tokens":0,"ttl_12h_tokens":7}`, map[string]int{"ttl_30m_tokens": 7, "ttl_12h_tokens": 0}, "", false},
		{"case-sensitive total", `"CACHE_WRITE_TOKENS":7,"cache_write_tokens_details":{"ttl_30m_tokens":7,"ttl_12h_tokens":0}`, map[string]int{}, "cache_write_tokens_conflict", true},
		{"optional null", `"cache_write_tokens_details":null`, map[string]int{}, "", false},
		{"legacy total", `"cache_write_tokens":7`, map[string]int{"cache_write_tokens": 7}, "", false},
		{"missing bucket", `"cache_write_tokens":7,"cache_write_tokens_details":{"ttl_12h_tokens":7}`, map[string]int{"cache_write_tokens": 7}, "cache_write_details_invalid", false},
		{"bad type", `"cache_write_tokens":7,"cache_write_tokens_details":{"ttl_30m_tokens":2,"ttl_12h_tokens":"5"}`, map[string]int{"cache_write_tokens": 7}, "cache_write_details_invalid", false},
		{"mismatched total", `"cache_write_tokens":7,"cache_write_tokens_details":{"ttl_30m_tokens":3,"ttl_12h_tokens":5}`, map[string]int{"cache_write_tokens": 7}, "cache_write_details_invalid", false},
		{"negative", `"cache_write_tokens":7,"cache_write_tokens_details":{"ttl_30m_tokens":-1,"ttl_12h_tokens":8}`, map[string]int{"cache_write_tokens": 7}, "cache_write_details_invalid", false},
		{"no total", `"cache_write_tokens_details":{"ttl_30m_tokens":3,"ttl_12h_tokens":4}`, map[string]int{}, "cache_write_tokens_conflict", true},
		{"legacy read write overlap", `"cached_tokens":4,"cache_write_tokens":7`, map[string]int{"cached_tokens": 4, "cache_write_tokens": 7}, "cache_write_tokens_conflict", true},
		{"read write overlap", `"cached_tokens":4,"cache_write_tokens":7,"cache_write_tokens_details":{"ttl_30m_tokens":3,"ttl_12h_tokens":4}`, map[string]int{"cached_tokens": 4, "cache_write_tokens": 7}, "cache_write_tokens_conflict", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var usage ResponsesUsage
			require.NoError(t, json.Unmarshal([]byte(`{"input_tokens":10,"output_tokens":0,"input_tokens_details":{`+tc.details+`}}`), &usage))
			usage.MarkProviderReported()
			got := usage.ToOpenAIUsage()
			require.Equal(t, tc.want, got.GetExtraTokens())
			require.Equal(t, !tc.conflict, got.HasProviderBaseUsage())
			if tc.diagnostic != "" {
				require.True(t, got.BillingDiagnostics[tc.diagnostic])
			}
			if _, ok := tc.want["ttl_30m_tokens"]; ok {
				require.Equal(t, 7, got.PromptTokensDetails.CacheWriteTokens)
				require.True(t, got.ProviderTokenFields["ttl_30m_tokens"])
				require.True(t, got.ProviderTokenFields["ttl_12h_tokens"])
			}
		})
	}
}
