package relay

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"one-api/common/responsesws"
	"one-api/types"
)

func TestResponsesWSIntermediateCacheDetailsDoNotOverrideTerminal(t *testing.T) {
	actor, _, _ := newSteeringTestActor(t, 1000)
	parent := observedParentForTest(t, actor)
	steeringProviderFrame(actor, `{"type":"response.created","response":{"id":"resp_parent","service_tier":"ultrafast","usage":{"input_tokens":0,"output_tokens":0,"input_tokens_details":{"cache_write_tokens_details":{}}}}}`)
	require.False(t, parent.Usage.ProviderTokenConflict)
	steeringProviderFrame(actor, `{"type":"response.completed","response":{"id":"resp_parent","status":"completed","usage":{"input_tokens":20,"output_tokens":4,"input_tokens_details":{"cache_write_tokens":10,"cache_write_tokens_details":{"ttl_30m_tokens":3,"ttl_12h_tokens":7}}}}}`)
	require.NotNil(t, parent.TerminalUsage)
	require.True(t, parent.TerminalUsage.HasProviderBaseUsage())
	require.Equal(t, "ultrafast", parent.TerminalUsage.ServiceTier)
	require.Equal(t, 7, parent.TerminalUsage.GetExtraTokens()["ttl_12h_tokens"])
}

func TestResponsesWSTerminalCacheWriteIgnoresEarlierBuckets(t *testing.T) {
	for _, tc := range []struct {
		name, detail string
		wantExtra    map[string]int
		wantQuota    int64
	}{
		{"omitted", `{}`, map[string]int{}, 10},
		{"zero", `{"cache_write_tokens":0}`, map[string]int{}, 10},
		{"total", `{"cache_write_tokens":4}`, map[string]int{"cache_write_tokens": 4}, 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, attempt := setupPreconsumedResponsesWSActorAttempt(t, 1000, "attempt-cache-write")
			mergeResponsesWSUsageEvent(attempt.Usage, &types.UsageEvent{
				InputTokens: 10, ProviderTokenEvidence: true,
				InputTokenDetails: types.PromptTokensDetails{CacheWriteTokens: 6},
				ExtraTokens:       map[string]int{"ttl_30m_tokens": 2, "ttl_12h_tokens": 4, "input_audio_tokens": 1},
			})
			payload := []byte(`{"type":"response.completed","response":{"id":"resp_cache","status":"completed","usage":{"input_tokens":10,"output_tokens":0,"input_tokens_details":` + tc.detail + `}}}`)
			attempt.MarkProviderTerminalEvidence(responsesws.ClassifyResponsesWSEvent(payload))
			require.NotNil(t, attempt.TerminalUsage)
			require.Equal(t, tc.wantExtra, attempt.Usage.GetExtraTokens())
			attempt.Usage.SetExtraTokens("ttl_12h_tokens", 9)
			require.Equal(t, tc.wantExtra, attempt.TerminalUsage.GetExtraTokens())

			_, applied, err := applyResponsesWSTestSettlement(ctx, attempt)
			require.NoError(t, err)
			require.Equal(t, tc.wantQuota, applied.AppliedFinalQuota)
		})
	}
}

func TestPricePreviewZeroTTLDoesNotHideWriteTotal(t *testing.T) {
	r := gin.New()
	r.POST("/preview", PreviewPriceRules)
	w := httptest.NewRecorder()
	body := `{"price":{"model":"sample","type":"tokens","input":1,"output":1},"usage":{"prompt_tokens":100,"completion_tokens":0,"prompt_tokens_details":{"cache_write_tokens":60}},"extra_tokens":{"ttl_30m_tokens":0}}`
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/preview", strings.NewReader(body)))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"FinalQuota":115`)
}

func TestPricePreviewSeparatesCacheWriteTotalFromBuckets(t *testing.T) {
	r := gin.New()
	r.POST("/preview", PreviewPriceRules)
	for _, tc := range []struct {
		extra  string
		status int
	}{
		{`{"ttl_30m_tokens":40,"ttl_12h_tokens":60}`, 200},
		{`{"cache_write_tokens":60,"ttl_12h_tokens":60}`, 400},
		{`{"cached_tokens":80,"cache_write_tokens":60}`, 400},
		{`{"cached_tokens":20,"ttl_30m_tokens":40,"ttl_12h_tokens":50}`, 400},
	} {
		w := httptest.NewRecorder()
		body := `{"price":{"model":"sample","type":"tokens","input":1,"output":1},"usage":{"prompt_tokens":100,"completion_tokens":0},"extra_tokens":` + tc.extra + `}`
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/preview", strings.NewReader(body)))
		require.Equal(t, tc.status, w.Code, w.Body.String())
		if tc.status == 200 {
			require.Contains(t, w.Body.String(), `"FinalQuota":200`)
		}
	}
}
