package relay_util

import (
	"encoding/json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"math"
	"one-api/common/config"
	"one-api/model"
	"one-api/types"
	"testing"
	"time"
)

func TestEqualCacheWritePricesRoundOnce(t *testing.T) {
	for _, tc := range []struct {
		writeRatio, inputMultiplier float64
		want                        int64
	}{{1.1, 1, 1103}, {0, 0.8, 3}} {
		ratios := datatypes.NewJSONType(map[string]float64{"cache_write_tokens": tc.writeRatio})
		rules := datatypes.NewJSONType(model.PriceRateRules{Version: 2, ServiceTier: []model.PriceRateRule{{ID: "tier", When: model.PriceRuleCondition{ServiceTier: []string{"default"}}, Multipliers: model.PriceRateMultiplier{Input: &tc.inputMultiplier}}}})
		p := model.Price{Type: model.TokensPriceType, Input: 1, Output: 1, ExtraRatios: &ratios, RateRules: &rules}
		for _, extra := range []map[string]int{{"cache_write_tokens": 1000}, {"ttl_30m_tokens": 2, "ttl_12h_tokens": 998}} {
			u := &types.Usage{PromptTokens: 1000, CompletionTokens: 3, ExtraTokens: extra}
			u.MarkProviderReported()
			got, _, err := PreviewTokenPrice(p, model.PriceRuleFacts{}, u, 1)
			require.NoError(t, err)
			require.Equal(t, tc.want, got.FinalQuota)
		}
	}
}

func TestTokenPriceRoundsOnceAcrossPartitions(t *testing.T) {
	q := componentTestQuota(t)
	price := model.PricingInstance.Prices[q.modelName]
	ratios := datatypes.NewJSONType(map[string]float64{
		config.UsageExtraTTL30mTokens: 1.1, config.UsageExtraTTL12hTokens: 1.2, config.UsageExtraCache: 0.5,
	})
	price.ExtraRatios = &ratios
	var response types.ResponsesUsage
	require.NoError(t, json.Unmarshal([]byte(`{"input_tokens":10,"output_tokens":0,"input_tokens_details":{
		"cache_write_tokens":8,"cache_write_tokens_details":{"ttl_30m_tokens":6,"ttl_12h_tokens":2}}}`), &response))
	response.MarkProviderReported()
	for _, tc := range []struct {
		reads int
		want  int64
	}{{0, 11}, {1, 11}, {2, 10}} {
		response.InputTokensDetails.CachedTokens = tc.reads
		for range 32 {
			got := q.EvaluateProviderUsage(response.ToOpenAIUsage())
			preview, _, err := PreviewTokenPrice(*price, model.PriceRuleFacts{}, response.ToOpenAIUsage(), 1)
			require.NoError(t, err)
			require.Equal(t, tc.want, got.FinalQuota)
			require.Equal(t, tc.want, preview.FinalQuota)
			require.Equal(t, 11-0.5*float64(tc.reads), q.settlementTokenBilling.InputUnits)
		}
	}
}

func TestTokenPriceRoundsOnlyAfterApplyingBasePriceAndGroup(t *testing.T) {
	u := &types.Usage{PromptTokens: 100}
	u.MarkProviderReported()
	price := model.Price{Type: model.TokensPriceType, Input: 1.1}
	got, _, err := PreviewTokenPrice(price, model.PriceRuleFacts{}, u, 0.1)
	require.NoError(t, err)
	require.Equal(t, int64(11), got.FinalQuota)
	price.Input = math.Nextafter(1.1, 2)
	got, _, err = PreviewTokenPrice(price, model.PriceRuleFacts{}, u, 0.1)
	require.NoError(t, err)
	require.Equal(t, int64(12), got.FinalQuota)
}

func TestTokenPriceCombinesRulesBeforeRounding(t *testing.T) {
	q := componentTestQuota(t)
	price := model.PricingInstance.Prices[q.modelName]
	var rules model.PriceRateRules
	require.NoError(t, json.Unmarshal([]byte(`{"version":2,
		"service_tier":[{"id":"tier","when":{"service_tier":["default"]},"multipliers":{"input":1.1}}],
		"schedule":{"rules":[{"id":"discount","when":{},"multipliers":{"input":0.1}}]}}`), &rules))
	encoded := datatypes.NewJSONType(rules)
	price.RateRules = &encoded
	usage := &types.Usage{PromptTokens: 100}
	usage.MarkProviderReported()
	require.Equal(t, int64(11), q.EvaluateProviderUsage(usage).FinalQuota)
	meta := q.GetLogMeta(usage)
	require.Equal(t, 0.11, meta["billing_input_multiplier"])
	require.Equal(t, 1.0, meta["billing_output_multiplier"])
	details := loggedTokenBilling(t, meta)
	require.Equal(t, 0.11, details.ExtraMultipliers[config.UsageExtraTTL30mTokens])
	require.Equal(t, 1.0, details.ExtraMultipliers[config.UsageExtraOutputAudio])
	require.NotContains(t, details.ExtraMultipliers, config.UsageExtraInputAudioTranscription)
	_, preview, err := PreviewTokenPrice(*price, model.PriceRuleFacts{}, usage, 1)
	require.NoError(t, err)
	require.Equal(t, details, loggedTokenBilling(t, preview))

	*rules.ServiceTier[0].Multipliers.Input = math.MaxFloat64
	*rules.Schedule.Rules[0].Multipliers.Input = 2
	require.True(t, rules.Evaluate(model.PriceRuleFacts{}).Missing)
}

func TestTokenPriceUsesExactProductsForMissingCacheAndRounding(t *testing.T) {
	q := componentTestQuota(t)
	price := model.PricingInstance.Prices[q.modelName]
	var rules model.PriceRateRules
	require.NoError(t, json.Unmarshal([]byte(`{"version":2,
		"service_tier":[{"id":"tier","when":{"service_tier":["default"]},"multipliers":{"input":1.33333333,"extra_multipliers":{"cached_tokens":1}}}],
		"schedule":{"rules":[{"id":"schedule","when":{},"multipliers":{"input":1.33333333}}]}}`), &rules))
	encoded := datatypes.NewJSONType(rules)
	price.RateRules = &encoded
	ratios := datatypes.NewJSONType(map[string]float64{config.UsageExtraCache: 1.33333333})
	price.ExtraRatios = &ratios
	for _, count := range []int{-1, 0, 100} {
		u := &types.Usage{PromptTokens: 100}
		if count >= 0 {
			u.SetExtraTokens(config.UsageExtraCache, count)
		}
		u.MarkProviderReported()
		u.RequireTokenExtraEvidence(config.UsageExtraCache)
		got := q.EvaluateProviderUsage(u)
		require.True(t, got.Confirm)
		require.Equal(t, int64(178), got.FinalQuota)
		meta := q.GetLogMeta(u)
		require.Equal(t, meta["input_ratio"], meta["effective_extra_ratios"].(map[string]float64)[config.UsageExtraCache])
	}

	// 两个倍率投影成浮点数后相等，但 1.00000001² 比 1.00000002 多 1e-16。
	*rules.ServiceTier[0].Multipliers.Input = 1.00000001
	*rules.Schedule.Rules[0].Multipliers.Input = 1.00000001
	rules.Schedule.Rules[0].Multipliers.Extra = map[string]float64{config.UsageExtraCache: 1}
	ratios.Data()[config.UsageExtraCache] = 1.00000002
	u := &types.Usage{PromptTokens: 100_000_000}
	u.MarkProviderReported()
	require.Equal(t, int64(100_000_003), q.EvaluateProviderUsage(u).FinalQuota)
	u.RequireTokenExtraEvidence(config.UsageExtraCache)
	require.Equal(t, PriceComponentMissingEvidence, q.EvaluateProviderUsage(u).Components[0].Status)
	u.SetExtraTokens(config.UsageExtraCache, u.PromptTokens)
	u.MarkProviderReported()
	require.Equal(t, int64(100_000_002), q.EvaluateProviderUsage(u).FinalQuota)
}

func TestTokenEvidenceDistinguishesTinyPricesFromZero(t *testing.T) {
	ratios := datatypes.NewJSONType(map[string]float64{config.UsageExtraInputAudio: 2})
	price := model.Price{Type: model.TokensPriceType, Input: 1e-200, ExtraRatios: &ratios}
	u := &types.Usage{PromptTokens: 1}
	u.MarkProviderReported()
	u.RequireTokenExtraEvidence(config.UsageExtraInputAudio)
	for _, grouped := range []bool{false, true} {
		if grouped {
			u.RequireTokenExtraEvidence(config.UsageExtraInputTextTokens)
			u.SetTokenExtraEvidenceGroups([]string{config.UsageExtraInputAudio, config.UsageExtraInputTextTokens})
		}
		got, _, err := PreviewTokenPrice(price, model.PriceRuleFacts{}, u, 1e-200)
		require.NoError(t, err)
		require.Equal(t, PriceComponentMissingEvidence, got.Components[0].Status)
		got, _, err = PreviewTokenPrice(price, model.PriceRuleFacts{}, u, 0)
		require.NoError(t, err)
		require.True(t, got.Confirm)
		require.Zero(t, got.FinalQuota)
	}
	u.SetExtraTokens(config.UsageExtraInputAudio, 1)
	u.MarkProviderReported()
	got, _, err := PreviewTokenPrice(price, model.PriceRuleFacts{}, u, 1e-200)
	require.NoError(t, err)
	require.Equal(t, int64(1), got.FinalQuota)
}

func TestRateRuleOverflowDoesNotDropCachePriceOrCreditBalance(t *testing.T) {
	q := newTieredQuotaForTest(t)
	price := model.PricingInstance.Prices[q.modelName]
	extra := datatypes.NewJSONType(map[string]float64{config.UsageExtraCache: 1e308})
	price.ExtraRatios = &extra
	usage := &types.Usage{PromptTokens: 100, CompletionTokens: 10, ServiceTier: "fast", PromptTokensDetails: types.PromptTokensDetails{CachedTokens: 80}}
	usage.MarkProviderReported()
	got := q.EvaluateProviderUsage(usage)
	assert.True(t, got.Confirm)
	assert.Equal(t, int64(math.MaxInt), got.FinalQuota)
	_, err := json.Marshal(q.GetLogMeta(usage))
	require.NoError(t, err)
	// 由穷尽分区推导出的缓存余量与显式上报的缓存数量遵守同一饱和规则。
	usage = &types.Usage{PromptTokens: 100, CompletionTokens: 10, ServiceTier: "fast"}
	usage.SetExtraTokens(config.UsageExtraInputTextTokens, 20)
	usage.MarkProviderReported()
	usage.RequireTokenExtraEvidence(config.UsageExtraCache, config.UsageExtraInputTextTokens)
	usage.SetTokenExtraEvidenceGroups([]string{config.UsageExtraCache, config.UsageExtraInputTextTokens})
	got = q.EvaluateProviderUsage(usage)
	require.True(t, got.Confirm)
	require.Equal(t, int64(math.MaxInt), got.FinalQuota)

	// 无法成立的输入分区不能产生负费用，再抵扣输出费用。
	extra = datatypes.NewJSONType(map[string]float64{config.UsageExtraCache: 0})
	price.ExtraRatios = &extra
	usage = &types.Usage{PromptTokens: 100, CompletionTokens: 10, ServiceTier: "fast", PromptTokensDetails: types.PromptTokensDetails{CachedTokens: 200}}
	usage.MarkProviderReported()
	got = q.EvaluateProviderUsage(usage)
	assert.False(t, got.Confirm)
	assert.Zero(t, got.FinalQuota)
	assert.Equal(t, PriceComponentConflictingEvidence, got.Components[0].Status)
}

func TestRateRuleCacheOverrideCanChargeWhenInputIsFree(t *testing.T) {
	for _, tc := range []struct {
		rules string
		want  int64
	}{
		{`{"version":2,"schedule":{"rules":[{"id":"free","when":{},"multipliers":{"all":0,"extra_multipliers":{"cached_tokens":1}}}]}}`, 20},
		{`{"version":2,"schedule":{"rules":[{"id":"half","when":{},"multipliers":{"all":0.5}}]}}`, 110},
	} {
		t.Run(tc.rules, func(t *testing.T) {
			q := newTieredQuotaForTest(t)
			var rules model.PriceRateRules
			require.NoError(t, json.Unmarshal([]byte(tc.rules), &rules))
			encoded := datatypes.NewJSONType(rules)
			model.PricingInstance.Prices[q.modelName].RateRules = &encoded
			usage := &types.Usage{PromptTokens: 100, CompletionTokens: 10, PromptTokensDetails: types.PromptTokensDetails{CachedTokens: 80}}
			usage.MarkProviderReported()
			decision := q.EvaluateProviderUsage(usage)
			assert.True(t, decision.Confirm)
			assert.Equal(t, tc.want, decision.FinalQuota)
			meta := q.GetLogMeta(usage)
			extras := meta["effective_extra_ratios"].(map[string]float64)
			details := loggedTokenBilling(t, meta)
			require.Contains(t, details.ExtraMultipliers, config.UsageExtraCache)
			assert.Equal(t, 0.25*details.ExtraMultipliers[config.UsageExtraCache], extras[config.UsageExtraCache])
			preview, _, err := PreviewTokenPrice(*model.PricingInstance.Prices[q.modelName], model.PriceRuleFacts{}, usage, 1)
			require.NoError(t, err)
			assert.Equal(t, decision.FinalQuota, preview.FinalQuota)
		})
	}
}

func TestRateRuleUnknownSpeedDoesNotEraseIndependentTool(t *testing.T) {
	q := newTieredQuotaForTest(t)
	var rules model.PriceRateRules
	require.NoError(t, json.Unmarshal([]byte(`{"version":2,"speed":[{"id":"fast","when":{"speed":["fast"]},"multipliers":{"all":2}}]}`), &rules))
	encoded := datatypes.NewJSONType(rules)
	model.PricingInstance.Prices[q.modelName].RateRules = &encoded
	usage := &types.Usage{PromptTokens: 100, CompletionTokens: 10}
	usage.MarkProviderReported()
	usage.SetProviderExtraBilling(types.APIToolTypeWebSearch, "", 1)
	got := q.EvaluateProviderUsage(usage)
	require.True(t, got.Confirm)
	assert.Equal(t, PriceComponentMissingEvidence, got.Components[0].Status)
	assert.Greater(t, got.FinalQuota, int64(0))
	assert.Empty(t, q.settlementTokenBilling.Rules)
	usage.Speed = "standard"
	got = q.EvaluateProviderUsage(usage)
	assert.Equal(t, PriceComponentPriceable, got.Components[0].Status)
}

func TestRateRuleCacheEvidenceUsesEffectiveRatherThanBaseRatio(t *testing.T) {
	q := newTieredQuotaForTest(t)
	price := model.PricingInstance.Prices[q.modelName]
	extra := datatypes.NewJSONType(map[string]float64{config.UsageExtraCache: 1})
	price.ExtraRatios = &extra
	var rules model.PriceRateRules
	require.NoError(t, json.Unmarshal([]byte(`{"version":2,"schedule":{"rules":[{"id":"discount","when":{},"multipliers":{"all":0,"extra_multipliers":{"cached_tokens":1}}}]}}`), &rules))
	encoded := datatypes.NewJSONType(rules)
	price.RateRules = &encoded
	usage := &types.Usage{PromptTokens: 100, CompletionTokens: 10}
	usage.MarkProviderReported()
	usage.RequireTokenExtraEvidence(config.UsageExtraCache)
	assert.False(t, q.EvaluateProviderUsage(usage).Confirm)
	usage.PromptTokensDetails.CachedTokens = 80
	usage.ProviderTokenFields[config.UsageExtraCache] = true
	got := q.EvaluateProviderUsage(usage)
	assert.True(t, got.Confirm)
	assert.Equal(t, int64(200), got.FinalQuota)
}

func TestRateRuleScheduleUsesEachAttemptStart(t *testing.T) {
	q := newTieredQuotaForTest(t)
	var rules model.PriceRateRules
	require.NoError(t, json.Unmarshal([]byte(`{"version":2,"schedule":{"rules":[{"id":"night","when":{"time":{"start":"23:00","end":"07:00"}},"multipliers":{"all":0.5}}],"timezone":"Asia/Shanghai"}}`), &rules))
	encoded := datatypes.NewJSONType(rules)
	model.PricingInstance.Prices[q.modelName].RateRules = &encoded
	usage := &types.Usage{PromptTokens: 100, CompletionTokens: 10}
	usage.MarkProviderReported()
	start, err := time.Parse(time.RFC3339, "2026-09-12T06:59:00+08:00")
	require.NoError(t, err)
	q.SeedTiming(start, time.Time{}, start.Add(2*time.Minute))
	assert.Equal(t, int64(200), q.EvaluateProviderUsage(usage).FinalQuota)
	q.SeedTiming(start.Add(time.Minute), time.Time{}, start.Add(3*time.Minute))
	assert.Equal(t, int64(400), q.EvaluateProviderUsage(usage).FinalQuota)
}
