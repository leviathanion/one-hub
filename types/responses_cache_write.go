package types

import (
	"bytes"
	"encoding/json"

	"one-api/common/config"
)

// applyCacheWriteEvidence 写入同一响应的绝对快照。公开协议继续报告总量，
// 计价仅在两个 TTL 都已报告且与总量相符时使用分项。
func (u *ResponsesUsage) applyCacheWriteEvidence(usage *Usage) {
	d := u.InputTokensDetails
	raw := d.CacheWriteTokensDetails
	if bytes.Equal(raw, []byte("null")) {
		raw = nil
	}
	total := d.CacheWriteTokens
	hasTotal := u.ProviderTokenFields[config.UsageExtraCacheWrite] || total != 0
	if !hasTotal && len(raw) == 0 {
		return
	}

	usage.PromptTokensDetails.CacheWriteTokens = total
	if !hasTotal || total < 0 || d.CachedTokens < 0 || d.CachedTokens > u.InputTokens || total > u.InputTokens-d.CachedTokens {
		usage.ProviderTokenConflict = true
		usage.AddBillingDiagnostic("cache_write_tokens_conflict")
		return
	}
	if len(raw) == 0 {
		return
	}
	var split struct {
		Short *int `json:"ttl_30m_tokens,case:strict"`
		Long  *int `json:"ttl_12h_tokens,case:strict"`
	}
	if json.Unmarshal(raw, &split) != nil || split.Short == nil || split.Long == nil ||
		*split.Short < 0 || *split.Long < 0 || *split.Short != total-*split.Long {
		usage.AddBillingDiagnostic("cache_write_details_invalid")
		return
	}
	usage.SetExtraTokens(config.UsageExtraTTL30mTokens, *split.Short)
	usage.SetExtraTokens(config.UsageExtraTTL12hTokens, *split.Long)
}
