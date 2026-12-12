package relay_util

import (
	"math"
	"strings"

	"one-api/model"
	"one-api/types"

	"github.com/shopspring/decimal"
)

// tokenPartitionAdjustment contains only derived billing units.  It is never
// copied into provider evidence fields or ProviderTokenFields.
type tokenPartitionAdjustment struct {
	prompt     decimal.Decimal
	completion decimal.Decimal
}

// 未知分区与普通 Token 同价时可直接用总量。已声明穷尽的分区还可在
// 未知项彼此同价时按余量计费。两种判断均使用完整倍率乘积。
// 按次价跳过分区倍率计算，仍检查已声明分区与计费证据的一致性。
func assessTokenEvidenceForPrice(usage *types.Usage, policy *quotaPricePolicy) (PriceComponentStatus, tokenPartitionAdjustment) {
	if usage == nil || !usage.HasProviderBaseUsage() {
		return PriceComponentMissingEvidence, tokenPartitionAdjustment{}
	}

	timesPrice := policy.price.Type == model.TimesPriceType
	required := normalizedTokenEvidenceKeys(usage.RequiredTokenExtraKeys)
	requiredSet := make(map[string]bool, len(required))
	for _, key := range required {
		requiredSet[key] = true
	}
	groups := usableTokenEvidenceGroups(usage.TokenExtraEvidenceGroups)
	grouped := make(map[string]bool)
	extraTokens := usage.GetExtraTokens()
	adjustment := tokenPartitionAdjustment{}

	for _, group := range groups {
		// A one-bucket declaration does not establish a useful remainder
		// equation; handle it using the ordinary missing-key rule below.
		if len(group) < 2 {
			continue
		}
		prompt, knownDimension := model.ExtraKeyIsPrompt[group[0]]
		if !knownDimension || !requiredSet[group[0]] {
			continue
		}
		validGroup := true
		for _, key := range group[1:] {
			keyPrompt, ok := model.ExtraKeyIsPrompt[key]
			if !ok || keyPrompt != prompt || grouped[key] || !requiredSet[key] {
				validGroup = false
				break
			}
		}
		if !validGroup || grouped[group[0]] {
			continue
		}

		baseTokens := usage.PromptTokens
		if !prompt {
			baseTokens = usage.CompletionTokens
		}
		knownSum, missing := tokenPartitionFacts(usage, group, extraTokens)
		if knownSum > int64(baseTokens) {
			return PriceComponentConflictingEvidence, tokenPartitionAdjustment{}
		}
		for _, key := range group {
			grouped[key] = true
		}

		if len(missing) == 0 {
			if knownSum != int64(baseTokens) {
				return PriceComponentConflictingEvidence, tokenPartitionAdjustment{}
			}
			continue
		}
		if timesPrice {
			continue
		}

		remaining := int64(baseTokens) - knownSum
		ratio, sameRatio, ratioValid := missingTokenPartitionRatio(policy, missing, prompt)
		if !ratioValid || remaining != 0 && policy.hasTokenBasePrice(prompt) && !sameRatio {
			return PriceComponentMissingEvidence, tokenPartitionAdjustment{}
		}
		if remaining != 0 {
			delta := decimal.NewFromInt(remaining).Mul(ratio.Sub(policy.rates.For("", prompt)))
			if prompt {
				adjustment.prompt = adjustment.prompt.Add(delta)
			} else {
				adjustment.completion = adjustment.completion.Add(delta)
			}
		}
	}

	for _, key := range required {
		if usage.ProviderTokenFields[key] || grouped[key] {
			continue
		}
		// Required keys outside the shared price dimension registry are
		// provider evidence sentinels.  They cannot be made harmless by the
		// default ratio of one: a producer uses such a key to say that a
		// separate, non-priceable fact (for example a cache partition
		// consistency check) failed.
		prompt, knownDimension := model.ExtraKeyIsPrompt[key]
		if !knownDimension {
			return PriceComponentMissingEvidence, tokenPartitionAdjustment{}
		}
		if timesPrice {
			continue
		}
		ratio, ok := policy.extraTokenRatio(key, prompt)
		if !ok || policy.hasTokenBasePrice(prompt) && !ratio.Equal(policy.rates.For("", prompt)) {
			return PriceComponentMissingEvidence, tokenPartitionAdjustment{}
		}
	}

	return PriceComponentPriceable, adjustment
}

func (policy *quotaPricePolicy) hasTokenBasePrice(prompt bool) bool {
	base := policy.price.GetOutput()
	if prompt {
		base = policy.price.GetInput()
	}
	return base != 0 && policy.groupRatio != 0
}

func normalizedTokenEvidenceKeys(keys []string) []string {
	seen := make(map[string]bool, len(keys))
	result := make([]string, 0, len(keys))
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, key)
	}
	return result
}

func usableTokenEvidenceGroups(groups [][]string) [][]string {
	if len(groups) == 0 {
		return nil
	}
	result := make([][]string, 0, len(groups))
	for _, group := range groups {
		keys := normalizedTokenEvidenceKeys(group)
		if len(keys) > 0 {
			result = append(result, keys)
		}
	}
	return result
}

func tokenPartitionFacts(usage *types.Usage, group []string, extraTokens map[string]int) (knownSum int64, missing []string) {
	for _, key := range group {
		if !usage.ProviderTokenFields[key] {
			missing = append(missing, key)
			continue
		}
		value := extraTokens[key]
		if value < 0 {
			return math.MaxInt64, nil
		}
		if int64(value) > math.MaxInt64-knownSum {
			return math.MaxInt64, nil
		}
		knownSum += int64(value)
	}
	return knownSum, missing
}

func missingTokenPartitionRatio(policy *quotaPricePolicy, missing []string, prompt bool) (ratio decimal.Decimal, same bool, valid bool) {
	same = true
	for i, key := range missing {
		candidate, ok := policy.extraTokenRatio(key, prompt)
		if !ok {
			return decimal.Zero, false, false
		}
		if i == 0 {
			ratio = candidate
		} else if !candidate.Equal(ratio) {
			same = false
		}
	}
	return ratio, same, true
}
