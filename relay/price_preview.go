package relay

import (
	"encoding/json"
	"errors"
	"github.com/gin-gonic/gin"
	"io"
	"math"
	"net/http"
	"one-api/common"
	"one-api/common/config"
	"one-api/model"
	"one-api/relay/relay_util"
	"one-api/types"
)

func PreviewPriceRules(c *gin.Context) {
	var request struct {
		Price       model.Price          `json:"price"`
		Facts       model.PriceRuleFacts `json:"facts"`
		Usage       types.Usage          `json:"usage"`
		ExtraTokens map[string]int       `json:"extra_tokens"`
		GroupRatio  *float64             `json:"group_ratio"`
	}
	if err := decodePricePreview(c, &request); err != nil {
		common.APIRespondWithError(c, http.StatusBadRequest, err)
		return
	}
	price := &request.Price
	err := model.ValidatePrice(price)
	if err != nil {
		common.APIRespondWithError(c, http.StatusBadRequest, err)
		return
	}
	usage := &request.Usage
	if !usageHasPreviewBase(usage) {
		common.APIRespondWithError(c, http.StatusBadRequest, errors.New("preview requires explicit non-negative prompt_tokens and completion_tokens"))
		return
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	for key, value := range request.ExtraTokens {
		prompt, ok := model.ExtraKeyIsPrompt[key]
		limit := usage.CompletionTokens
		if prompt {
			limit = usage.PromptTokens
		}
		if !ok || key == config.UsageExtraInputAudioTranscription || value < 0 || value > limit {
			common.APIRespondWithError(c, http.StatusBadRequest, errors.New("invalid preview extra token quantity"))
			return
		}
		// 未填写的试算分项由表单提交为 0，不能掩盖详情中的总写入。
		if value == 0 && (key == config.UsageExtraTTL30mTokens || key == config.UsageExtraTTL12hTokens) {
			continue
		}
		usage.SetExtraTokens(key, value)
		usage.ProviderTokenFields[key] = true
	}
	// 试算接受总写入或 TTL 数量，不能把同一批输入作为两份用量。
	extra := usage.GetExtraTokens()
	short, long := extra[config.UsageExtraTTL30mTokens], extra[config.UsageExtraTTL12hTokens]
	writes := extra[config.UsageExtraCacheWrite]
	if short > 0 || long > 0 {
		if writes > 0 || usage.PromptTokensDetails.CacheWriteTokens > 0 {
			common.APIRespondWithError(c, http.StatusBadRequest, errors.New("choose either cache_write_tokens or TTL buckets"))
			return
		}
		writes = short + long
	}
	if writes > usage.PromptTokens-extra[config.UsageExtraCache] {
		common.APIRespondWithError(c, http.StatusBadRequest, errors.New("cache reads and writes exceed prompt_tokens"))
		return
	}
	// 仅在模拟路径标记数量；返回结果不能进入真实 Attempt 或授权余额操作。
	usage.MarkProviderReported()
	groupRatio := 1.0
	if request.GroupRatio != nil {
		groupRatio = *request.GroupRatio
	}
	decision, metadata, err := relay_util.PreviewTokenPrice(*price, request.Facts, usage, groupRatio)
	if err != nil {
		common.APIRespondWithError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"decision": decision, "metadata": metadata}})
}

func usageHasPreviewBase(usage *types.Usage) bool {
	return usage.ProviderTokenFields["prompt_tokens"] && usage.ProviderTokenFields["completion_tokens"] && usage.PromptTokens >= 0 && usage.CompletionTokens >= 0 && usage.PromptTokens <= math.MaxInt/2 && usage.CompletionTokens <= math.MaxInt/2
}

func decodePricePreview(c *gin.Context, dst any) error {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, model.MaxPriceRulesBytes*2)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return errors.New("preview requires one JSON object")
	}
	return nil
}
