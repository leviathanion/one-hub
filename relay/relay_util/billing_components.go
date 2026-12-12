package relay_util

import (
	"math"
	"sort"
	"strings"

	"one-api/model"
	"one-api/types"
)

type PriceComponentStatus string

const (
	PriceComponentPriceable           PriceComponentStatus = "priceable"
	PriceComponentNotApplicable       PriceComponentStatus = "not_applicable"
	PriceComponentMissingEvidence     PriceComponentStatus = "missing_evidence"
	PriceComponentConflictingEvidence PriceComponentStatus = "conflicting_evidence"
)

type PriceComponentDecision struct {
	Name          string
	Status        PriceComponentStatus
	Charge        int64
	ProviderUnits bool
}

type UsageSettlementDecision struct {
	Confirm    bool
	FinalQuota int64
	Components []PriceComponentDecision
}

// EvaluateProviderUsage reduces independent price components. A missing token
// component cannot erase a complete provider tool/search/image unit, while an
// incomplete token partition is never charged partially.
func (q *Quota) EvaluateProviderUsage(usage *types.Usage) UsageSettlementDecision {
	decision := UsageSettlementDecision{}
	if q == nil || usage == nil {
		return decision
	}
	for diagnostic, present := range usage.BillingDiagnostics {
		if present {
			q.addBillingDiagnostic(diagnostic)
		}
	}
	actualModel := usage.ResponseModel
	serviceTier := usage.ServiceTier
	if usage.AttributionConflict {
		q.addBillingDiagnostic("billing_attribution_conflict")
		actualModel = ""
		serviceTier = ""
	}
	policy := q.resolveQuotaPricePolicy(actualModel, serviceTier)
	return q.evaluateProviderUsageWithPolicy(usage, policy)
}

func (q *Quota) evaluateProviderUsageWithPolicy(usage *types.Usage, policy *quotaPricePolicy) UsageSettlementDecision {
	q.applyRateRules(policy, usage)
	decision := UsageSettlementDecision{}
	if usage.ProviderOperationUnits != nil && usage.AttributionConflict {
		decision.Components = append(decision.Components,
			PriceComponentDecision{Name: "operation_units", Status: PriceComponentConflictingEvidence},
			PriceComponentDecision{Name: "tokens", Status: PriceComponentNotApplicable},
		)
	} else if !policy.missing && policy.price.Type == model.TimesPriceType && usage.ProviderOperationUnits != nil {
		if *usage.ProviderOperationUnits < 0 {
			q.addBillingDiagnostic("operation_unit_component_conflict")
			decision.Components = append(decision.Components,
				PriceComponentDecision{Name: "operation_units", Status: PriceComponentConflictingEvidence},
				PriceComponentDecision{Name: "tokens", Status: PriceComponentNotApplicable},
			)
		} else {
			perOperation := policy.operationQuota()
			charge := saturatingMultiplyInt(perOperation, *usage.ProviderOperationUnits)
			decision.Components = append(decision.Components,
				PriceComponentDecision{Name: "operation_units", Status: PriceComponentPriceable, Charge: int64(charge), ProviderUnits: true},
				PriceComponentDecision{Name: "tokens", Status: PriceComponentNotApplicable},
			)
		}
	} else if usage.AttributionConflict || usage.ProviderTokenConflict {
		q.addBillingDiagnostic("billing_attribution_conflict")
		decision.Components = append(decision.Components, PriceComponentDecision{Name: "tokens", Status: PriceComponentConflictingEvidence})
	} else if policy.missing {
		q.addBillingDiagnostic("price_policy_missing_at_settlement")
		decision.Components = append(decision.Components, PriceComponentDecision{Name: "tokens", Status: PriceComponentMissingEvidence})
	} else if policy.rates.Conflict {
		decision.Components = append(decision.Components, PriceComponentDecision{Name: "tokens", Status: PriceComponentConflictingEvidence})
	} else if policy.rates.Missing {
		decision.Components = append(decision.Components, PriceComponentDecision{Name: "tokens", Status: PriceComponentMissingEvidence})
	} else if usage.HasProviderBaseUsage() {
		tokenStatus, partitionAdjustment := assessTokenEvidenceForPrice(usage, policy)
		var charge int
		if tokenStatus == PriceComponentPriceable {
			var ok bool
			if charge, ok = q.tokenQuota(usage, policy, partitionAdjustment); !ok {
				tokenStatus = PriceComponentConflictingEvidence
			}
		}
		switch tokenStatus {
		case PriceComponentConflictingEvidence:
			q.addBillingDiagnostic("token_partition_conflict")
		case PriceComponentMissingEvidence:
			q.addBillingDiagnostic("token_component_missing_evidence")
		}
		decision.Components = append(decision.Components, PriceComponentDecision{Name: "tokens", Status: tokenStatus, Charge: int64(charge), ProviderUnits: tokenStatus == PriceComponentPriceable})
	} else {
		q.addBillingDiagnostic("token_component_missing_evidence")
		decision.Components = append(decision.Components, PriceComponentDecision{Name: "tokens", Status: PriceComponentMissingEvidence})
	}

	if details := q.settlementTokenBilling; details != nil {
		for _, component := range decision.Components {
			if component.Name == "tokens" {
				details.Status = component.Status
				details.Charge = component.Charge
				if component.Status != PriceComponentPriceable {
					// 独立工具收费不能让未获授权的 Token 规则看起来已产生费用。
					details.Rules = details.Rules[:0]
				}
				break
			}
		}
	}

	independentKeys := make([]string, 0, len(usage.ProviderIndependentUsageUnits))
	for key, present := range usage.ProviderIndependentUsageUnits {
		if present {
			independentKeys = append(independentKeys, key)
		}
	}
	sort.Strings(independentKeys)
	for _, key := range independentKeys {
		value, present := usage.ExtraUsageUnits[key]
		componentName := "independent_unit:" + key
		if !present || value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			decision.Components = append(decision.Components, PriceComponentDecision{Name: componentName, Status: PriceComponentConflictingEvidence})
			continue
		}
		if usage.AttributionConflict {
			decision.Components = append(decision.Components, PriceComponentDecision{Name: componentName, Status: PriceComponentConflictingEvidence})
			continue
		}
		if policy.price.ExtraRatios == nil {
			q.addBillingDiagnostic("independent_unit_price_missing:" + key)
			decision.Components = append(decision.Components, PriceComponentDecision{Name: componentName, Status: PriceComponentMissingEvidence})
			continue
		}
		if _, ok := policy.price.ExtraRatios.Data()[key]; !ok {
			q.addBillingDiagnostic("independent_unit_price_missing:" + key)
			decision.Components = append(decision.Components, PriceComponentDecision{Name: componentName, Status: PriceComponentMissingEvidence})
			continue
		}
		baseRate := policy.price.GetInput()
		if !model.GetExtraPriceIsPrompt(key) {
			baseRate = policy.price.GetOutput()
		}
		charge := saturatingCeilToInt(value * baseRate * policy.price.GetExtraRatio(key) * policy.groupRatio)
		decision.Components = append(decision.Components, PriceComponentDecision{Name: componentName, Status: PriceComponentPriceable, Charge: int64(charge), ProviderUnits: true})
	}

	if status := q.reconcileResponsesSearch(usage, policy.modelName); status != "" {
		decision.Components = append(decision.Components, PriceComponentDecision{Name: "unit:" + types.APIToolTypeWebSearch, Status: status})
	}
	q.extraBillingData = nil
	keys := make([]string, 0, len(usage.ExtraBilling))
	for key := range usage.ExtraBilling {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		billing := usage.ExtraBilling[key]
		componentName := "unit:" + key
		serviceType := types.ResolveExtraBillingServiceType(key, billing)
		if usage.HasExtraBillingConflict(serviceType) {
			decision.Components = append(decision.Components, PriceComponentDecision{Name: componentName, Status: PriceComponentConflictingEvidence})
			continue
		}
		if !usage.HasProviderExtraBilling(key) {
			q.addBillingDiagnostic("unit_component_untrusted:" + key)
			decision.Components = append(decision.Components, PriceComponentDecision{Name: componentName, Status: PriceComponentMissingEvidence})
			continue
		}
		if billing.CallCount < 0 {
			q.addBillingDiagnostic("unit_component_conflict:" + key)
			decision.Components = append(decision.Components, PriceComponentDecision{Name: componentName, Status: PriceComponentConflictingEvidence})
			continue
		}
		billingType := types.ResolveExtraBillingType(key, billing)
		price, diagnostic := getDefaultExtraServicePriceDecision(serviceType, policy.modelName, billingType)
		if diagnostic != "" {
			q.addBillingDiagnostic(diagnostic)
		}
		if usage.AttributionConflict && serviceType == types.APIToolTypeWebSearchPreview {
			decision.Components = append(decision.Components, PriceComponentDecision{Name: componentName, Status: PriceComponentConflictingEvidence})
			continue
		}
		if price <= 0 || math.IsNaN(price) || math.IsInf(price, 0) {
			q.addBillingDiagnostic("unit_component_price_missing:" + key)
			decision.Components = append(decision.Components, PriceComponentDecision{Name: componentName, Status: PriceComponentMissingEvidence})
			continue
		}
		charge := saturatingCeilToInt(float64(billing.CallCount) * price * q.effectiveQuotaPerUnit() * policy.groupRatio)
		decision.Components = append(decision.Components, PriceComponentDecision{Name: componentName, Status: PriceComponentPriceable, Charge: int64(charge), ProviderUnits: true})
		if q.extraBillingData == nil {
			q.extraBillingData = make(map[string]ExtraBillingData)
		}
		q.extraBillingData[key] = ExtraBillingData{ServiceType: serviceType, Type: billingType, CallCount: billing.CallCount, Price: price}
	}

	for _, component := range decision.Components {
		if component.Status != PriceComponentPriceable || !component.ProviderUnits {
			continue
		}
		decision.Confirm = true
		if component.Charge > 0 && decision.FinalQuota > math.MaxInt64-component.Charge {
			decision.FinalQuota = math.MaxInt64
		} else {
			decision.FinalQuota += component.Charge
		}
	}
	return decision
}

// 所有流增量、终态和后台快照合并后，才用绝对次数替换两类搜索推断。
func (q *Quota) reconcileResponsesSearch(usage *types.Usage, modelName string) PriceComponentStatus {
	search := usage.ResponsesSearch
	if search == (types.ResponsesSearchEvidence{}) {
		return ""
	}
	service, other := types.APIToolTypeWebSearchPreview, types.APIToolTypeWebSearch
	if search.GA && !search.Preview {
		service, other = other, service
	}
	conflict := search.Conflict || usage.HasExtraBillingConflict(service) || usage.HasExtraBillingConflict(other)
	var billing types.ExtraBilling
	hasCurrent := usage.HasProviderExtraBilling(service)
	if hasCurrent {
		billing = usage.ExtraBilling[service]
	}
	if search.NumRequests != nil {
		billing.CallCount = *search.NumRequests
	} else if !conflict {
		// 同一流的完成项已按身份累计。独立快照可能使用另一计数键，
		// 两个累计视图取较大值，无汇总的混合声明沿用 preview 费率。
		if !usage.HasProviderExtraBilling(other) {
			return ""
		}
		inferred := usage.ExtraBilling[other]
		if hasCurrent {
			billing.CallCount = max(inferred.CallCount, billing.CallCount)
		} else {
			billing = inferred
		}
	}
	for _, key := range []string{service, other} {
		delete(usage.ExtraBilling, key)
		delete(usage.ProviderExtraBilling, key)
	}
	if conflict {
		q.addBillingDiagnostic("responses_web_search_conflict")
		return PriceComponentConflictingEvidence
	}
	if billing.CallCount == 0 {
		return PriceComponentNotApplicable
	}
	if search.NumRequests != nil && search.GA == search.Preview { // 无声明或混合声明
		ga := getDefaultExtraServicePrice(types.APIToolTypeWebSearch, modelName, "")
		if ga != getDefaultExtraServicePrice(types.APIToolTypeWebSearchPreview, modelName, "") {
			q.addBillingDiagnostic("responses_web_search_price_ambiguous")
			return PriceComponentMissingEvidence
		}
	}
	usage.SetProviderExtraBilling(service, billing.Type, billing.CallCount)
	return ""
}

func saturatingMultiplyInt(value, count int) int {
	if value <= 0 || count <= 0 {
		return 0
	}
	maxInt := int(^uint(0) >> 1)
	if value > maxInt/count {
		return maxInt
	}
	return value * count
}

func componentDiagnostics(components []PriceComponentDecision) []string {
	diagnostics := make([]string, 0, len(components))
	for _, component := range components {
		if component.Status == PriceComponentPriceable || component.Status == PriceComponentNotApplicable {
			continue
		}
		diagnostics = append(diagnostics, strings.TrimSpace(component.Name)+":"+string(component.Status))
	}
	sort.Strings(diagnostics)
	return diagnostics
}
