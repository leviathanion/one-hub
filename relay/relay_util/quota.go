package relay_util

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"one-api/common"
	"one-api/common/authutil"
	"one-api/common/config"
	"one-api/common/groupctx"
	"one-api/common/utils"
	"one-api/internal/billing"
	"one-api/model"
	"one-api/types"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

type Quota struct {
	modelName                    string
	promptTokens                 int
	price                        model.Price
	groupName                    string
	tokenGroupName               string
	isBackupGroup                bool // 新增字段记录是否使用备用分组
	backupGroupName              string
	routingGroupSource           string
	groupRatio                   float64
	freezeRequestPricePolicy     bool
	preConsumedQuota             int
	userId                       int
	channelId                    int
	tokenId                      int
	callerNS                     string
	PreconsumeTruthApplied       bool
	PreconsumeTruthIndeterminate bool
	preconsumeTokenApplied       bool

	startTime              time.Time
	firstResponseTime      time.Time
	requestDuration        time.Duration
	requestFrozen          bool
	extraBillingData       map[string]ExtraBillingData
	affinityMeta           map[string]any
	billingDiagnostics     map[string]bool
	settlementPolicy       *quotaPricePolicy
	settlementTokenBilling *tokenBillingDetails
	requestContext         context.Context
	tokenName              string
	sourceIP               string
	userAgent              string
	logProtocol            string
}

var (
	applyBillingReserve    = model.ApplyBillingReserve
	checkBillingAdmission  = model.CheckBillingAdmission
	applyBillingRefund     = model.ApplyBillingRefund
	applyBillingSettlement = billing.ApplySettlement
)

const (
	LogProtocolHTTP        = "http"
	LogProtocolHTTPStream  = "http_stream"
	LogProtocolRealtimeWS  = "realtime_ws"
	LogProtocolResponsesWS = "responses_ws"
)

func NewQuota(c *gin.Context, modelName string, promptTokens int) *Quota {
	isBackupGroup := c.GetBool("is_backupGroup")
	requestContext := context.Background()
	if c != nil && c.Request != nil {
		requestContext = detachQuotaContext(c.Request.Context())
	}

	quota := &Quota{
		modelName:                modelName,
		promptTokens:             promptTokens,
		userId:                   c.GetInt("id"),
		channelId:                c.GetInt("channel_id"),
		tokenId:                  c.GetInt("token_id"),
		callerNS:                 readQuotaCallerNamespace(c),
		isBackupGroup:            isBackupGroup, // 记录是否使用备用分组
		freezeRequestPricePolicy: c.GetBool("billing_original_model"),
		requestContext:           requestContext,
		tokenName:                c.GetString("token_name"),
		sourceIP:                 c.GetString(config.GinResponsesWSClientIPKey),
		startTime:                c.GetTime("requestStartTime"),
	}
	if quota.startTime.IsZero() {
		quota.startTime = time.Now()
	}
	if quota.sourceIP == "" {
		quota.sourceIP = c.ClientIP()
	}
	if c.Request != nil {
		quota.userAgent = c.GetString(config.GinResponsesWSUserAgentKey)
		if quota.userAgent == "" {
			quota.userAgent = utils.NormalizeUserAgent(c.Request.UserAgent())
		}
	}
	if meta, ok := c.Get(config.GinChannelAffinityMetaKey); ok {
		if typed, ok := meta.(map[string]any); ok && len(typed) > 0 {
			quota.affinityMeta = make(map[string]any, len(typed))
			for key, value := range typed {
				quota.affinityMeta[key] = value
			}
		}
	}

	quota.groupName = groupctx.CurrentRoutingGroup(c)
	quota.tokenGroupName = groupctx.DeclaredTokenGroup(c)
	quota.backupGroupName = groupctx.BackupGroup(c)
	quota.routingGroupSource = groupctx.CurrentRoutingGroupSource(c)
	quota.groupRatio = c.GetFloat64("group_ratio") // 这里的倍率已经在 common.go 中正确设置了

	return quota
}

func (q *Quota) ModelName() string {
	if q == nil {
		return ""
	}
	return q.modelName
}

func (q *Quota) PreConsumedQuota() int {
	if q == nil {
		return 0
	}
	return q.preConsumedQuota
}

// ReservationQuota returns the established small pre-consume amount without
// applying it. Durable owners use it to reserve quota and create their owner
// row in one SQL transaction.
func (q *Quota) ReservationQuota() (int, error) {
	if q == nil {
		return 0, errors.New("quota is required")
	}
	if err := q.preparePreConsumedQuota(); err != nil {
		return 0, err
	}
	return q.preConsumedQuota, nil
}

func readQuotaCallerNamespace(c *gin.Context) string {
	if c != nil {
		if tokenID := c.GetInt("token_id"); tokenID > 0 {
			return "token:" + strconv.Itoa(tokenID)
		}
		if userID := c.GetInt("id"); userID > 0 {
			return "user:" + strconv.Itoa(userID)
		}
		if namespace := authutil.StableRequestCredentialNamespace(c.Request); namespace != "" {
			return namespace
		}
	}
	return "anonymous"
}

func (q *Quota) preQuotaConsumptionWithContext(ctx context.Context) *types.OpenAIErrorWithStatusCode {
	if q == nil {
		return common.StringErrorWrapperLocal("quota transaction is required", "quota_transaction_missing", http.StatusInternalServerError)
	}
	if ctx == nil {
		ctx = q.requestContext
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if q.PreconsumeTruthIndeterminate {
		return common.StringErrorWrapperLocal("pre-consumption commit outcome is indeterminate", "pre_consume_commit_indeterminate", http.StatusInternalServerError)
	}
	if q.HasPreConsumedSideEffect() {
		return nil
	}
	var (
		applyResult model.BillingBalanceResult
		err         error
	)
	if priceErr := q.preparePreConsumedQuota(); priceErr != nil {
		return common.ErrorWrapperLocal(priceErr, "price_policy_unavailable", http.StatusServiceUnavailable)
	}
	if q.preConsumedQuota > 0 {
		applyResult, err = applyBillingReserve(ctx, q.userId, q.tokenId, int64(q.preConsumedQuota))
	} else {
		applyResult, err = checkBillingAdmission(ctx, q.userId, q.tokenId)
	}
	if err != nil {
		if applyResult.Outcome == model.BillingBalanceCommitUnknown {
			q.PreconsumeTruthIndeterminate = true
			return common.ErrorWrapper(err, "pre_consume_commit_indeterminate", http.StatusInternalServerError)
		}
		return billingAdmissionError(err)
	}
	q.PreconsumeTruthApplied = q.preConsumedQuota > 0
	q.preconsumeTokenApplied = applyResult.TokenQuotaApplied
	return nil
}

func billingAdmissionError(err error) *types.OpenAIErrorWithStatusCode {
	switch {
	case errors.Is(err, model.ErrBillingUserQuotaInsufficient):
		return common.ErrorWrapperLocal(err, "insufficient_user_quota", http.StatusPaymentRequired)
	case errors.Is(err, model.ErrTokenQuotaInsufficient):
		return common.ErrorWrapperLocal(err, "insufficient_token_quota", http.StatusForbidden)
	case errors.Is(err, model.ErrBillingUserUnavailable), errors.Is(err, model.ErrBillingTokenUnavailable), errors.Is(err, model.ErrBillingOwnership):
		return common.ErrorWrapperLocal(err, "billing_principal_unavailable", http.StatusForbidden)
	default:
		return common.ErrorWrapperLocal(err, "billing_admission_unavailable", http.StatusServiceUnavailable)
	}
}

func (q *Quota) HasPreConsumedSideEffect() bool {
	return q != nil && (q.PreconsumeTruthApplied || q.PreconsumeTruthIndeterminate)
}

func (q *Quota) preparePreConsumedQuota() error {
	if q == nil {
		return errors.New("quota is required")
	}
	if err := q.refreshCurrentRequestPrice(); err != nil {
		return err
	}
	q.preConsumedQuota = 0
	inputRatio := q.price.GetInput() * q.groupRatio
	if q.price.Type == model.TimesPriceType {
		q.preConsumedQuota = saturatingTruncToInt(1000 * inputRatio)
	} else if q.groupRatio > 0 && (q.price.Input != 0 || q.price.Output != 0) {
		q.preConsumedQuota = saturatingAddInt(saturatingTruncToInt(float64(q.promptTokens)*inputRatio), q.effectivePreConsumedQuotaBase())
	}
	if q.preConsumedQuota < 0 {
		return errors.New("pre-consumed quota cannot be negative")
	}
	return nil
}

func (q *Quota) effectivePreConsumedQuotaBase() int {
	return config.GlobalOption.RuntimeSnapshot().Int("PreConsumedQuota", config.PreConsumedQuota)
}

func (q *Quota) effectiveQuotaPerUnit() float64 {
	return config.GlobalOption.RuntimeSnapshot().Float64("QuotaPerUnit", config.QuotaPerUnit)
}

func (q *Quota) refreshCurrentRequestPrice() error {
	if q == nil || model.PricingInstance == nil {
		return errors.New("prices are not initialized")
	}
	price, ok := model.PricingInstance.FindPrice(q.modelName)
	if !ok {
		return fmt.Errorf("no price policy matches model %q", q.modelName)
	}
	q.price = *price
	groupRatio, err := q.currentGroupRatio()
	if err != nil {
		return err
	}
	q.groupRatio = groupRatio
	return nil
}

func (q *Quota) currentGroupRatio() (float64, error) {
	if q == nil {
		return 0, errors.New("quota is required")
	}
	if strings.TrimSpace(q.groupName) == "" {
		return 0, errors.New("billing group is required")
	}
	group := model.GlobalUserGroupRatio.GetBySymbol(q.groupName)
	if group == nil || math.IsNaN(group.Ratio) || math.IsInf(group.Ratio, 0) || group.Ratio < 0 {
		return 0, fmt.Errorf("billing group %q is unavailable", q.groupName)
	}
	return group.Ratio, nil
}

func (q *Quota) undoSynchronouslyWithContext(ctx context.Context) error {
	if q == nil || !q.HasPreConsumedSideEffect() {
		return nil
	}
	if ctx == nil {
		ctx = q.requestContext
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if q.PreconsumeTruthIndeterminate {
		return errors.New("pre-consumption commit outcome is indeterminate; automatic rollback is unsafe")
	}
	if q.PreconsumeTruthApplied {
		var lastErr error
		for attempt := 0; attempt < 2; attempt++ {
			result, err := applyBillingRefund(ctx, q.userId, q.tokenId, q.preconsumeTokenApplied, int64(q.preConsumedQuota))
			if err == nil {
				lastErr = nil
				break
			}
			lastErr = err
			if result.Outcome == model.BillingBalanceCommitUnknown {
				q.PreconsumeTruthApplied = false
				q.PreconsumeTruthIndeterminate = true
				return fmt.Errorf("billing rollback commit outcome is unknown: %w", err)
			}
			if result.Outcome != model.BillingBalanceDefinitelyRolledBack || ctx.Err() != nil {
				return err
			}
		}
		if lastErr != nil {
			return fmt.Errorf("billing rollback remained unsettled: %w", lastErr)
		}
		q.PreconsumeTruthApplied = false
		q.preconsumeTokenApplied = false
	}
	return nil
}

func (q *Quota) buildSettlementEnvelope(finalQuota int, usage *types.Usage, isStream bool, requestKind billing.SettlementRequestKind) *billing.SettlementEnvelope {
	if q == nil {
		return nil
	}

	if usage == nil {
		usage = &types.Usage{}
	}

	return &billing.SettlementEnvelope{
		Command: billing.SettlementCommand{
			RequestKind:            requestKind,
			UserID:                 q.userId,
			TokenID:                q.tokenId,
			ChannelID:              q.channelId,
			ModelName:              q.modelName,
			PreConsumedQuota:       q.preConsumedQuota,
			FinalQuota:             finalQuota,
			UsageSummary:           billing.NewUsageSummary(usage),
			PreconsumeTokenApplied: q.preconsumeTokenApplied,
		},
		Options: billing.SettlementOptions{
			Projection: billing.SettlementProjection{
				TokenName:   q.tokenName,
				RequestTime: q.getRequestTime(),
				IsStream:    isStream,
				Metadata:    q.getLogMetaForSettlement(usage, isStream),
				SourceIP:    q.sourceIP,
			},
		},
	}
}

func (q *Quota) consumeFinalQuota(operationCtx context.Context, finalQuota int64, usage *types.Usage, isStream bool, requestKind billing.SettlementRequestKind) (int64, error) {
	if q == nil {
		return 0, nil
	}
	if finalQuota < 0 {
		return 0, errors.New("fixed final quota cannot be negative")
	}
	maxInt := int64(int(^uint(0) >> 1))
	if finalQuota > maxInt {
		return 0, errors.New("fixed final quota exceeds platform int range")
	}

	if operationCtx == nil {
		operationCtx = detachQuotaContext(q.requestContext)
	}
	envelope := q.buildSettlementEnvelope(int(finalQuota), usage, isStream, requestKind)
	if envelope == nil {
		return 0, nil
	}

	var (
		result billing.SettlementResult
		err    error
	)
	for attempt := 0; attempt < 2; attempt++ {
		result, err = applyBillingSettlement(operationCtx, envelope.Command, &envelope.Options)
		if err == nil {
			break
		}
		if result.BalanceOutcome == model.BillingBalanceCommitUnknown {
			break
		}
		if result.BalanceOutcome != model.BillingBalanceDefinitelyRolledBack || operationCtx.Err() != nil {
			break
		}
	}
	if err != nil {
		if result.BalanceOutcome == model.BillingBalanceCommitUnknown {
			return 0, fmt.Errorf("billing settlement commit outcome is unknown: %w", err)
		}
		if operationCtx.Err() != nil {
			return 0, fmt.Errorf("billing settlement deadline exhausted: %w", errors.Join(err, operationCtx.Err()))
		}
		return 0, fmt.Errorf("error applying settlement: %w", err)
	}
	if result.TruthApplied {
		q.PreconsumeTruthApplied = false
		q.PreconsumeTruthIndeterminate = false
		return int64(envelope.Command.FinalQuota), nil
	}
	return int64(envelope.Command.FinalQuota), nil
}

func detachQuotaContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return context.WithoutCancel(ctx)
}

func (q *Quota) SetLogProtocol(protocol string) {
	if q == nil {
		return
	}
	q.logProtocol = strings.TrimSpace(protocol)
}

func logProtocolForStream(isStream bool) string {
	if isStream {
		return LogProtocolHTTPStream
	}
	return LogProtocolHTTP
}

func (q *Quota) GetLogMeta(usage *types.Usage) map[string]any {
	policy := q.settlementPolicy
	price, groupRatio := &q.price, q.groupRatio
	if policy != nil {
		price, groupRatio = &policy.price, policy.groupRatio
	}
	inputRatio, outputRatio := price.GetInput(), price.GetOutput()
	inputMultiplier, outputMultiplier := 1.0, 1.0
	if policy != nil && price.Type == model.TokensPriceType {
		one := decimal.NewFromInt(1)
		if !policy.rates.Input.Equal(one) {
			inputRatio = tokenRateForLog(inputRatio, policy.rates.Input)
			inputMultiplier = policy.rates.Input.InexactFloat64()
		}
		if !policy.rates.Output.Equal(one) {
			outputRatio = tokenRateForLog(outputRatio, policy.rates.Output)
			outputMultiplier = policy.rates.Output.InexactFloat64()
		}
	}
	meta := map[string]any{
		"group_name":           q.groupName,
		"using_group":          q.groupName,
		"token_group":          q.tokenGroupName,
		"backup_group_name":    q.backupGroupName,
		"routing_group_source": q.routingGroupSource,
		"is_backup_group":      q.isBackupGroup, // 添加是否使用备用分组的标识
		"price_type":           price.Type,
		"group_ratio":          groupRatio,
		"input_ratio":          inputRatio,
		"output_ratio":         outputRatio,
	}
	for _, key := range []string{"input_ratio", "output_ratio"} {
		if value, ok := meta[key].(float64); ok && (math.IsNaN(value) || math.IsInf(value, 0)) {
			delete(meta, key)
			q.addBillingDiagnostic("token_billing_rates_unrepresentable")
		}
	}
	if policy != nil {
		if policy.version > 0 {
			meta["price_version"] = policy.version
		}
		if policy.modelName != "" {
			meta["billing_model"] = policy.modelName
		}
		if policy.speed != "" {
			meta["effective_speed"] = policy.speed
		}
		meta["effective_service_tier"] = policy.serviceTier
		meta["billing_input_multiplier"] = inputMultiplier
		meta["billing_output_multiplier"] = outputMultiplier
	}

	if protocol := strings.TrimSpace(q.logProtocol); protocol != "" {
		meta["protocol"] = protocol
	}

	firstResponseTime := q.GetFirstResponseTime()
	if firstResponseTime > 0 {
		meta["first_response"] = firstResponseTime
	}

	if usage != nil {
		extraTokens := usage.GetExtraTokens()
		for key, value := range extraTokens {
			meta[key] = value
			extraRatio := price.GetExtraRatio(key)
			meta[key+"_ratio"] = extraRatio
		}
		for key, value := range usage.ExtraUsageUnits {
			meta[key+"_units"] = value
			meta[key+"_ratio"] = price.GetExtraRatio(key)
		}
	}

	if q.extraBillingData != nil {
		meta["extra_billing"] = q.extraBillingData
	}
	if q.settlementTokenBilling != nil {
		details := *q.settlementTokenBilling
		details.Rules = append([]billingRateRule{}, details.Rules...)
		details.ExtraMultipliers = make(map[string]float64, len(model.ExtraKeyIsPrompt))
		effectiveExtras := make(map[string]float64, len(model.ExtraKeyIsPrompt))
		for key, prompt := range model.ExtraKeyIsPrompt {
			base, rate, multiplier := price.GetOutput(), outputRatio, outputMultiplier
			if prompt {
				base, rate, multiplier = price.GetInput(), inputRatio, inputMultiplier
			}
			if key != config.UsageExtraInputAudioTranscription {
				if override, ok := policy.rates.Extra[key]; ok {
					multiplier = override.InexactFloat64()
				}
				details.ExtraMultipliers[key] = multiplier
			}
			ratio, ok := policy.extraTokenRatio(key, prompt)
			if !ok {
				continue
			}
			if !ratio.Equal(policy.rates.For("", prompt)) {
				rate = tokenRateForLog(base, ratio)
			}
			if !math.IsNaN(rate) && !math.IsInf(rate, 0) {
				effectiveExtras[key] = rate
			}
		}
		meta["effective_extra_ratios"] = effectiveExtras
		meta["token_billing"] = details
	}
	if len(q.billingDiagnostics) > 0 {
		diagnostics := make([]string, 0, len(q.billingDiagnostics))
		for diagnostic := range q.billingDiagnostics {
			diagnostics = append(diagnostics, diagnostic)
		}
		sort.Strings(diagnostics)
		meta["billing_diagnostics"] = diagnostics
	}
	if len(q.affinityMeta) > 0 {
		for key, value := range q.affinityMeta {
			meta[key] = value
		}
	}

	// Display-only trade-off: keep user-agent in JSON metadata until query use cases justify a dedicated column.
	meta = utils.AppendUserAgentMetadata(meta, q.userAgent)
	return meta
}

func tokenRateForLog(base float64, multiplier decimal.Decimal) float64 {
	if base == 0 || math.IsNaN(base) || math.IsInf(base, 0) {
		return base
	}
	return decimal.NewFromFloat(base).Mul(multiplier).InexactFloat64()
}

func (q *Quota) getLogMetaForSettlement(usage *types.Usage, isStream bool) map[string]any {
	meta := q.GetLogMeta(usage)
	if _, ok := meta["protocol"]; !ok {
		meta["protocol"] = logProtocolForStream(isStream)
	}
	return meta
}

func (q *Quota) getRequestTime() int {
	if q.requestFrozen {
		if q.requestDuration < 0 {
			return 0
		}
		return int(q.requestDuration.Milliseconds())
	}
	if q.startTime.IsZero() {
		return 0
	}
	return int(time.Since(q.startTime).Milliseconds())
}

type quotaPricePolicy struct {
	price       model.Price
	modelName   string
	serviceTier string
	speed       string
	missing     bool
	version     int64
	groupRatio  float64
	rates       model.PriceRuleResult
}

func (q *Quota) addBillingDiagnostic(diagnostic string) {
	if q == nil || strings.TrimSpace(diagnostic) == "" {
		return
	}
	if q.billingDiagnostics == nil {
		q.billingDiagnostics = make(map[string]bool)
	}
	q.billingDiagnostics[diagnostic] = true
}

func (q *Quota) clearCurrentPolicyDiagnostics() {
	if q == nil || len(q.billingDiagnostics) == 0 {
		return
	}
	for diagnostic := range q.billingDiagnostics {
		switch diagnostic {
		case "billing_group_unavailable", "billing_actual_model_price_missing", "billing_model_price_type_mismatch", "price_policy_missing_at_settlement", "billing_tier_unknown", "billing_speed_unknown", "token_billing_rates_unrepresentable", "token_billing_units_unrepresentable":
			delete(q.billingDiagnostics, diagnostic)
		default:
			if strings.HasPrefix(diagnostic, "billing_rule_") || strings.HasPrefix(diagnostic, "billing_rate_rules_") || strings.HasPrefix(diagnostic, "independent_unit_price_missing:") || strings.HasPrefix(diagnostic, "unit_component_price_missing:") {
				delete(q.billingDiagnostics, diagnostic)
			}
		}
	}
}

func (q *Quota) resolveQuotaPricePolicy(actualModel, serviceTier string) *quotaPricePolicy {
	q.clearCurrentPolicyDiagnostics()
	policy := &quotaPricePolicy{
		modelName:   q.modelName,
		serviceTier: strings.ToLower(strings.TrimSpace(serviceTier)),
	}
	if groupRatio, err := q.currentGroupRatio(); err == nil {
		policy.groupRatio = groupRatio
	} else {
		policy.missing = true
		q.addBillingDiagnostic("billing_group_unavailable")
	}
	actualModel = strings.TrimSpace(actualModel)
	if model.PricingInstance != nil {
		prices, version := model.PricingInstance.FindPricesWithVersion(q.modelName, actualModel)
		policy.version = version
		policy.price = prices[q.modelName]
		if !q.freezeRequestPricePolicy && actualModel != "" {
			if actualPrice, ok := prices[actualModel]; !ok {
				q.addBillingDiagnostic("billing_actual_model_price_missing")
			} else if policy.price.Model == "" || actualPrice.Type == policy.price.Type {
				policy.price = actualPrice
				policy.modelName = actualModel
			} else {
				q.addBillingDiagnostic("billing_model_price_type_mismatch")
			}
		}
	}
	policy.missing = policy.missing || policy.price.Model == ""
	if policy.missing {
		policy.price = model.Price{Model: policy.modelName, Type: model.TokensPriceType}
		q.addBillingDiagnostic("price_policy_missing_at_settlement")
	}

	return policy
}

func (q *Quota) applyRateRules(policy *quotaPricePolicy, usage *types.Usage) {
	q.settlementPolicy = policy
	q.settlementTokenBilling = nil
	// 按次价已包含每次调用的全部费用，不应用 Token 倍率。
	if policy.price.Type == model.TokensPriceType {
		policy.speed = usage.Speed
		facts := model.PriceRuleFacts{ServiceTier: policy.serviceTier, Speed: policy.speed, SpeedConflict: usage.SpeedConflict, StartedAt: q.startTime}
		if usage.HasProviderBaseUsage() {
			inputTokens := usage.PromptTokens
			facts.InputTokens = &inputTokens
		}
		policy.rates = policy.price.EffectiveRateRules().Evaluate(facts)
		for _, diagnostic := range policy.rates.Diagnostics {
			q.addBillingDiagnostic(diagnostic)
		}
		q.settlementTokenBilling = &tokenBillingDetails{
			UnitsIncludeRules: true,
			BaseInputRatio:    policy.price.GetInput(),
			BaseOutputRatio:   policy.price.GetOutput(),
			Rules:             policy.rates.Matches,
			Facts:             facts,
		}
	}
	if policy.serviceTier == "" || policy.serviceTier == "auto" {
		policy.serviceTier = "default"
	}
}

func (policy *quotaPricePolicy) operationQuota() int {
	return saturatingCeilToInt(1000 * (policy.price.GetInput() * policy.groupRatio))
}

// 从已选定的倍率到最终额度都用十进制计算。逐项浮点相加会让 map 遍历顺序影响向上取整。
func (q *Quota) tokenQuota(usage *types.Usage, policy *quotaPricePolicy, adjustment tokenPartitionAdjustment) (int, bool) {
	if policy.price.Type == model.TimesPriceType {
		return policy.operationQuota(), true
	}
	inputPrice, outputPrice := policy.price.GetInput(), policy.price.GetOutput()
	if math.IsNaN(inputPrice) || math.IsInf(inputPrice, 0) || math.IsNaN(outputPrice) || math.IsInf(outputPrice, 0) {
		return 0, false
	}
	prompt, ok := policy.weightedTokenUnits(usage, true, adjustment.prompt)
	if !ok {
		return 0, false
	}
	completion, ok := policy.weightedTokenUnits(usage, false, adjustment.completion)
	if !ok {
		return 0, false
	}
	if details := q.settlementTokenBilling; details != nil {
		details.InputUnits = prompt.InexactFloat64()
		details.OutputUnits = completion.InexactFloat64()
		if math.IsInf(details.InputUnits, 0) || math.IsInf(details.OutputUnits, 0) {
			q.settlementTokenBilling = nil
			q.addBillingDiagnostic("token_billing_units_unrepresentable")
		}
	}
	input := prompt.Mul(decimal.NewFromFloat(inputPrice))
	output := completion.Mul(decimal.NewFromFloat(outputPrice))
	charge := input.Add(output).Mul(decimal.NewFromFloat(policy.groupRatio)).Ceil()
	if charge.GreaterThan(decimal.NewFromInt(math.MaxInt)) {
		return math.MaxInt, true
	}
	if charge.IsZero() && policy.hasTokenBasePrice(true) && (prompt.IsPositive() || completion.IsPositive()) {
		return 1, true
	}
	return int(charge.IntPart()), true
}

func saturatingCeilToInt(value float64) int {
	if math.IsNaN(value) {
		return 0
	}
	maxInt := int(^uint(0) >> 1)
	minInt := -maxInt - 1
	if value >= float64(maxInt) {
		return maxInt
	}
	if value <= float64(minInt) {
		return minInt
	}
	return int(math.Ceil(value))
}

func saturatingTruncToInt(value float64) int {
	if math.IsNaN(value) {
		return 0
	}
	maxInt := int(^uint(0) >> 1)
	minInt := -maxInt - 1
	if value >= float64(maxInt) {
		return maxInt
	}
	if value <= float64(minInt) {
		return minInt
	}
	return int(value)
}

func saturatingAddInt(left, right int) int {
	maxInt := int(^uint(0) >> 1)
	minInt := -maxInt - 1
	if right > 0 && left > maxInt-right {
		return maxInt
	}
	if right < 0 && left < minInt-right {
		return minInt
	}
	return left + right
}

func (policy *quotaPricePolicy) extraTokenRatio(key string, prompt bool) (decimal.Decimal, bool) {
	ratio := policy.price.GetExtraRatio(key)
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio < 0 {
		return decimal.Zero, false
	}
	multiplier := policy.rates.For(key, prompt)
	if ratio == 1 {
		return multiplier, true
	}
	return decimal.NewFromFloat(ratio).Mul(multiplier), true
}

func (policy *quotaPricePolicy) weightedTokenUnits(usage *types.Usage, prompt bool, adjustment decimal.Decimal) (decimal.Decimal, bool) {
	base := usage.PromptTokens
	if !prompt {
		base = usage.CompletionTokens
	}
	side := policy.rates.For("", prompt)
	units := decimal.NewFromInt(int64(base)).Mul(side).Add(adjustment)
	for key, value := range usage.ExtraTokens {
		if model.GetExtraPriceIsPrompt(key) != prompt || value <= 0 {
			continue
		}
		ratio, ok := policy.extraTokenRatio(key, prompt)
		if !ok {
			return decimal.Zero, false
		}
		// 分区数量已在总量中，只调整与基础倍率的差额。
		units = units.Add(decimal.NewFromInt(int64(value)).Mul(ratio.Sub(side)))
	}
	for key, value := range usage.ExtraUsageUnits {
		if usage.ProviderIndependentUsageUnits[key] || model.GetExtraPriceIsPrompt(key) != prompt || value <= 0 {
			continue
		}
		ratio, ok := policy.extraTokenRatio(key, prompt)
		if !ok {
			return decimal.Zero, false
		}
		units = units.Add(decimal.NewFromFloat(value).Mul(ratio))
	}
	return units, !units.IsNegative()
}

func (q *Quota) GetFirstResponseTime() int64 {
	if q.startTime.IsZero() || q.firstResponseTime.IsZero() || q.firstResponseTime.Before(q.startTime) {
		return 0
	}

	return q.firstResponseTime.Sub(q.startTime).Milliseconds()
}

func (q *Quota) SeedTiming(startedAt, firstResponseAt, completedAt time.Time) {
	if q == nil {
		return
	}
	effectiveStart := q.startTime
	if !startedAt.IsZero() {
		q.startTime = startedAt
		effectiveStart = startedAt
	}
	if !firstResponseAt.IsZero() && (effectiveStart.IsZero() || !firstResponseAt.Before(effectiveStart)) {
		q.firstResponseTime = firstResponseAt
	}
	if !effectiveStart.IsZero() && !completedAt.IsZero() {
		duration := completedAt.Sub(effectiveStart)
		if duration < 0 {
			duration = 0
		}
		q.requestDuration = duration
		q.requestFrozen = true
	}
}

func (q *Quota) SetFirstResponseTime(firstResponseTime time.Time) {
	q.firstResponseTime = firstResponseTime
}

type ExtraBillingData struct {
	ServiceType string  `json:"service_type,omitempty"`
	Type        string  `json:"type"`
	CallCount   int     `json:"call_count"`
	Price       float64 `json:"price"`
}
