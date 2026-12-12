package relay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"

	commonresponses "one-api/common/responses"
	"one-api/common/responsesws"
	"one-api/internal/billing"
	"one-api/model"
	"one-api/providers/openai"
	"one-api/relay/relay_util"
	"one-api/types"
)

func TestResponsesCacheWriteSettlementAcrossSnapshots(t *testing.T) {
	raw := []byte(`{"id":"resp_ttl","status":"completed","service_tier":"ultrafast","usage":{"input_tokens":12000,"output_tokens":0,"total_tokens":12000,"input_tokens_details":{"cached_tokens":4000,"cache_write_tokens":7000,"cache_write_tokens_details":{"ttl_30m_tokens":3000,"ttl_12h_tokens":4000}}}}`)
	var response types.OpenAIResponsesResponses
	require.NoError(t, response.DecodeCapturedProviderJSON(raw))
	response.Usage.MarkProviderReported()
	unary := response.Usage.ToOpenAIUsage()
	stream := &types.Usage{}
	commonresponses.ApplyResponsesUsage(stream, &response)
	batch := (&openai.OpenAIProvider{}).ExtractBatchUsage("/v1/responses", raw)
	accumulated := &types.Usage{ExtraTokens: map[string]int{"cache_write_tokens": 100}}
	ws := mergeResponsesWSTerminalResponse(accumulated, &response, nil)

	wire, err := json.Marshal(captureUsageEvidence(response.ID, unary))
	require.NoError(t, err)
	var restored backgroundUsageEvidence
	require.NoError(t, json.Unmarshal(wire, &restored))
	price := model.Price{Type: model.TokensPriceType, Input: 1, Output: 1}
	ratios := datatypes.NewJSONType(map[string]float64{"cached_tokens": 0.1})
	price.ExtraRatios = &ratios
	for name, u := range map[string]*types.Usage{"unary": unary, "stream": stream, "batch": batch, "ws": ws, "ws accumulated": accumulated, "background": restored.restore()} {
		t.Run(name, func(t *testing.T) {
			require.NotNil(t, u)
			require.True(t, u.HasProviderBaseUsage())
			require.Equal(t, map[string]int{"cached_tokens": 4000, "ttl_30m_tokens": 3000, "ttl_12h_tokens": 4000}, u.GetExtraTokens())
			decision, meta, err := relay_util.PreviewTokenPrice(price, model.PriceRuleFacts{ServiceTier: "ultrafast"}, u, 1)
			require.NoError(t, err)
			// 1000 普通输入 + 4000 × 0.1 + 3000 × 1.25 + 4000 × 2.5
			require.Equal(t, int64(15150), decision.FinalQuota)
			require.NotContains(t, meta, "cache_write_tokens")
			require.Equal(t, 4000, meta["ttl_12h_tokens"])
			require.Equal(t, 2.5, meta["ttl_12h_tokens_ratio"])
		})
	}

	var log billing.UsageSummary
	log.AddTaskUsage(batch)
	log.AddTaskUsage(&types.Usage{PromptTokens: 10, PromptTokensDetails: types.PromptTokensDetails{CacheWriteTokens: 5}})
	parts := log.ToUsage().GetExtraTokens()
	require.Equal(t, 3000, parts["ttl_30m_tokens"])
	require.Equal(t, 4000, parts["ttl_12h_tokens"])
	require.Equal(t, 5, parts["cache_write_tokens"])
}

func TestBackgroundCacheConflictIsScopedToSnapshot(t *testing.T) {
	var partial, final types.OpenAIResponsesResponses
	require.NoError(t, partial.DecodeCapturedProviderJSON([]byte(`{"status":"in_progress","usage":{"input_tokens":0,"output_tokens":0,"input_tokens_details":{"cache_write_tokens_details":{}}}}`)))
	require.NoError(t, final.DecodeCapturedProviderJSON([]byte(`{"status":"completed","usage":{"input_tokens":20,"output_tokens":5,"input_tokens_details":{"cache_write_tokens":10,"cache_write_tokens_details":{"ttl_30m_tokens":3,"ttl_12h_tokens":7}}}}`)))
	a, b := &types.Usage{}, &types.Usage{}
	commonresponses.ObserveStoredResponsesUsage(&partial, a)
	commonresponses.ObserveStoredResponsesUsage(&final, b)
	require.True(t, a.ProviderTokenConflict)
	merged := mergeBackgroundUsage(a, b)
	require.True(t, merged.HasProviderBaseUsage())
	require.Equal(t, 7, merged.GetExtraTokens()["ttl_12h_tokens"])
}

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
