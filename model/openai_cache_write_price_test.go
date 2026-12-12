package model

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

func TestOpenAICacheWriteRatioAndRuleFallback(t *testing.T) {
	price := &Price{Type: TokensPriceType}
	require.Equal(t, 1.25, price.GetExtraRatio("ttl_30m_tokens"))
	require.Equal(t, 2.5, price.GetExtraRatio("ttl_12h_tokens"))
	ratios := datatypes.NewJSONType(map[string]float64{"cache_write_tokens": 0, "ttl_12h_tokens": 3})
	price.ExtraRatios = &ratios
	require.Zero(t, price.GetExtraRatio("ttl_30m_tokens"))
	require.Equal(t, 3.0, price.GetExtraRatio("ttl_12h_tokens"))
	require.Equal(t, 2.0, price.GetExtraRatio("ephemeral_1h_input_tokens"))

	input := 2.0
	rules := PriceRateRules{Version: 2, ServiceTier: []PriceRateRule{{
		ID: "ultra", When: PriceRuleCondition{ServiceTier: []string{"ultrafast"}},
		Multipliers: PriceRateMultiplier{Input: &input, Extra: map[string]float64{"cache_write_tokens": 1.5, "ttl_12h_tokens": 0}},
	}}}
	got := rules.Evaluate(PriceRuleFacts{ServiceTier: "ultrafast"})
	require.Empty(t, got.Diagnostics)
	require.Equal(t, 1.5, got.For("ttl_30m_tokens", true).InexactFloat64())
	require.Zero(t, got.For("ttl_12h_tokens", true).InexactFloat64())
	require.Equal(t, input, got.For("ephemeral_1h_input_tokens", true).InexactFloat64())
}
