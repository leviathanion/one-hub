package codex

import (
	"errors"
	"net/http"
	"strings"

	"one-api/common"
	commonresponses "one-api/common/responses"
	"one-api/types"
)

type codexTurnUsageAccumulator struct {
	seedPromptTokens       int
	seedPromptTokenDetails types.PromptTokensDetails
	observedResponsesUsage *types.ResponsesUsage
	searchServiceType      string
	searchType             string
	imageTracker           commonresponses.ImageGenerationStreamTracker
	toolTracker            commonresponses.ToolBillingStreamTracker
	toolUsage              types.Usage
	emittedExtraBilling    map[string]int
	emittedDiagnostics     map[string]bool
}

func newCodexTurnUsageAccumulator() *codexTurnUsageAccumulator {
	return &codexTurnUsageAccumulator{}
}

func (a *codexTurnUsageAccumulator) SeedFromUsage(usage *types.Usage) {
	if a == nil || usage == nil {
		return
	}
	if usage.PromptTokens > 0 {
		a.seedPromptTokens = usage.PromptTokens
	}
	a.seedPromptTokenDetails = usage.PromptTokensDetails
}

func (a *codexTurnUsageAccumulator) SeedPromptFromRequest(request *types.OpenAIResponsesRequest, preCostType int) {
	if a == nil {
		return
	}
	if request == nil {
		return
	}

	modelName := strings.TrimSpace(request.Model)
	if modelName == "" {
		return
	}

	promptTokens := safeCountCodexPromptTokens(request.Input, modelName, preCostType)
	if promptTokens > 0 {
		a.seedPromptTokens = promptTokens
	}
}

func safeCountCodexPromptTokens(input any, modelName string, preCostType int) (tokens int) {
	defer func() {
		if recover() != nil {
			tokens = 0
		}
	}()
	return common.CountTokenInputMessages(input, modelName, preCostType)
}

func (a *codexTurnUsageAccumulator) ObserveEvent(event *types.OpenAIResponsesStreamResponses) error {
	return a.observeEvent(event, false)
}

// WebSocket 原帧交付独立于计费观察；仅放弃无法证明的工具组件。
func (a *codexTurnUsageAccumulator) observeEventWithoutDeliveryGate(event *types.OpenAIResponsesStreamResponses) {
	_ = a.observeEvent(event, true)
}

func (a *codexTurnUsageAccumulator) observeEvent(event *types.OpenAIResponsesStreamResponses, independentDelivery bool) error {
	if a == nil || event == nil {
		return nil
	}
	event = normalizeCodexUsageEvent(event)
	event.Response.ApplyUsageAttribution(&a.toolUsage)
	candidateImage := a.imageTracker
	trackingErr := a.observeBillingFailure(independentDelivery, types.APIToolTypeImageGeneration, candidateImage.ObserveResponsesEvent(event))
	a.imageTracker = candidateImage
	if event.Type == "response.created" {
		trackingErr = errors.Join(trackingErr, a.observeBillingFailure(independentDelivery, types.APIToolTypeWebSearchPreview, a.updateSearchBilling(event.Response)))
	}
	serviceType, billingType := a.searchServiceType, a.searchType
	if serviceType == "" {
		serviceType = types.APIToolTypeWebSearchPreview
	}
	switch event.Type {
	case "response.output_item.done":
		err := commonresponses.ApplyResponsesStreamOutputItemBillingWithToolTracker(&a.toolUsage, event.Type, event.Item, event.ItemID, event.OutputIndex, serviceType, billingType, &a.toolTracker)
		trackingErr = errors.Join(trackingErr, a.observeBillingFailure(independentDelivery, serviceType, err))
	case "response.completed", "response.failed", "response.incomplete":
		if service, kind := commonresponses.ResponsesSearchBilling(event.Response); service != "" {
			serviceType, billingType = service, kind
		}
		err := commonresponses.ApplyResponsesTerminalOutputItemBillingWithToolTracker(&a.toolUsage, event.Response, serviceType, billingType, &a.toolTracker)
		trackingErr = errors.Join(trackingErr, a.observeBillingFailure(independentDelivery, serviceType, err))
		imageUsage := &types.Usage{}
		candidateImage.ApplyImageGenerationBilling(event.Response, imageUsage)
		commonresponses.MergeResponsesExtraBillingMax(&a.toolUsage, imageUsage.ExtraBilling)
		if event.Response != nil {
			if usage := cloneCodexResponsesUsage(event.Response.Usage); usage != nil {
				a.observedResponsesUsage = usage
			}
		}
	}
	if trackingErr != nil {
		return common.ErrorWrapperLocal(trackingErr, commonresponses.ResponsesStreamTrackingFailureCode(trackingErr), http.StatusBadGateway)
	}
	return nil
}

func (a *codexTurnUsageAccumulator) observeBillingFailure(independentDelivery bool, service string, err error) error {
	fatal := commonresponses.ObserveBillingFailure(&a.toolUsage, service, err)
	if fatal != nil && independentDelivery {
		a.toolUsage.MarkExtraBillingConflict(service)
		a.toolUsage.AddBillingDiagnostic(commonresponses.ResponsesStreamTrackingFailureCode(fatal))
		return nil
	}
	return fatal
}

func (a *codexTurnUsageAccumulator) updateSearchBilling(response *types.OpenAIResponsesResponses) error {
	if a == nil {
		return nil
	}
	serviceType, billingType := commonresponses.ResponsesSearchBilling(response)
	if serviceType == "" {
		return nil
	}
	if billingType == "" {
		billingType = "medium"
	}
	serviceType = strings.TrimSpace(serviceType)
	billingType = strings.TrimSpace(billingType)
	if err := commonresponses.ValidateResponsesStreamToolBillingDimensions(serviceType, billingType); err != nil {
		return common.ErrorWrapperLocal(err, commonresponses.ResponsesStreamTrackingFailureCode(err), http.StatusBadGateway)
	}
	// Web search price is keyed by service (and model tier), not context type.
	// The type remains diagnostic; if pricing becomes type-dependent, its
	// aggregate key and settlement contract must change together.
	a.searchServiceType = strings.Clone(serviceType)
	a.searchType = strings.Clone(billingType)
	return nil
}

func normalizeCodexUsageEvent(event *types.OpenAIResponsesStreamResponses) *types.OpenAIResponsesStreamResponses {
	if event == nil || event.Type != types.EventTypeResponseDone {
		return event
	}
	evidence, terminal := interpretCodexSupplierTerminal(event.Type, event.Response)
	if !terminal || evidence.publicEventType == "" {
		return event
	}
	normalized := *event
	normalized.Type = evidence.publicEventType
	if event.Response != nil {
		response := *event.Response
		if strings.TrimSpace(response.Status) == "" {
			response.Status = evidence.responseStatus
		}
		normalized.Response = &response
	}
	return &normalized
}

func (a *codexTurnUsageAccumulator) ResolveUsage(response *types.OpenAIResponsesResponses) *types.Usage {
	if response == nil {
		return nil
	}

	providerUsage := response.Usage != nil
	usageSource := cloneCodexResponsesUsage(response.Usage)
	if usageSource == nil {
		usageSource = cloneCodexResponsesUsage(a.observedResponsesUsage)
		providerUsage = usageSource != nil
	}
	if usageSource == nil {
		usageSource = a.seedResponsesUsage()
	}
	if providerUsage {
		usageSource.MarkProviderReported()
	}
	if usageSource == nil {
		usageSource = &types.ResponsesUsage{}
	}

	response.Usage = usageSource
	resolved := usageSource.ToOpenAIUsage()
	response.ApplyUsageAttribution(resolved)
	resolved.MergeProviderAttribution(a.toolUsage.ResponseModel, a.toolUsage.ServiceTier)
	resolved.AttributionConflict = resolved.AttributionConflict || a.toolUsage.AttributionConflict
	resolved.ExtraBilling = cloneCodexExtraBilling(a.toolUsage.ExtraBilling)
	for key, billing := range resolved.ExtraBilling {
		resolved.MarkProviderExtraBilling(key, billing)
	}
	resolved.MergeBillingDiagnostics(a.toolUsage.BillingDiagnostics)
	return resolved
}

func (a *codexTurnUsageAccumulator) ResolveUsageEvent(response *types.OpenAIResponsesResponses) *types.UsageEvent {
	resolved := a.ResolveUsage(response)
	if resolved == nil {
		return nil
	}
	extraBilling := a.takeExtraBillingDelta(resolved.ExtraBilling)
	event := &types.UsageEvent{
		InputTokens:           resolved.PromptTokens,
		OutputTokens:          resolved.CompletionTokens,
		TotalTokens:           resolved.TotalTokens,
		InputTokenDetails:     resolved.PromptTokensDetails,
		ExtraTokens:           resolved.ExtraTokens,
		ProviderTokenConflict: resolved.ProviderTokenConflict,
		OutputTokenDetails:    resolved.CompletionTokensDetails,
		ResponseModel:         resolved.ResponseModel,
		ServiceTier:           resolved.ServiceTier,
		ExtraBilling:          extraBilling,
		BillingDiagnostics:    a.takeBillingDiagnosticsDelta(resolved.BillingDiagnostics),
		ProviderExtraBilling:  providerExtraBillingEvidence(extraBilling),
		ProviderTokenEvidence: resolved.HasProviderUsage(),
		AttributionConflict:   resolved.AttributionConflict,
	}
	if resolved.ProviderReported {
		event.Source = types.UsageSourceResponsesResponse
	}
	return event
}

func (a *codexTurnUsageAccumulator) BillingUsageEvent() *types.UsageEvent {
	if a == nil || (len(a.toolUsage.ExtraBilling) == 0 && len(a.toolUsage.BillingDiagnostics) == 0) {
		return nil
	}
	extraBilling := a.takeExtraBillingDelta(a.toolUsage.ExtraBilling)
	diagnostics := a.takeBillingDiagnosticsDelta(a.toolUsage.BillingDiagnostics)
	if len(extraBilling) == 0 && len(diagnostics) == 0 {
		return nil
	}
	return &types.UsageEvent{
		ExtraBilling:         extraBilling,
		BillingDiagnostics:   diagnostics,
		ProviderExtraBilling: providerExtraBillingEvidence(extraBilling),
	}
}

func providerExtraBillingEvidence(extraBilling map[string]types.ExtraBilling) map[string]bool {
	if len(extraBilling) == 0 {
		return nil
	}
	evidence := make(map[string]bool, len(extraBilling))
	for key := range extraBilling {
		evidence[key] = true
	}
	return evidence
}

// Provider UsageEvents are merged as increments by the relay. The Codex
// accumulator owns the cumulative supplier evidence, so it converts snapshots
// to deltas exactly once at this boundary.
func (a *codexTurnUsageAccumulator) takeExtraBillingDelta(current map[string]types.ExtraBilling) map[string]types.ExtraBilling {
	if a == nil || len(current) == 0 {
		return nil
	}
	if a.emittedExtraBilling == nil {
		a.emittedExtraBilling = make(map[string]int, len(current))
	}
	var delta map[string]types.ExtraBilling
	for key, billing := range current {
		alreadyEmitted := a.emittedExtraBilling[key]
		if billing.CallCount <= alreadyEmitted {
			continue
		}
		if delta == nil {
			delta = make(map[string]types.ExtraBilling)
		}
		increment := billing
		increment.CallCount -= alreadyEmitted
		delta[key] = increment
		a.emittedExtraBilling[key] = billing.CallCount
	}
	return delta
}

func (a *codexTurnUsageAccumulator) takeBillingDiagnosticsDelta(current map[string]bool) map[string]bool {
	if a == nil || len(current) == 0 {
		return nil
	}
	if a.emittedDiagnostics == nil {
		a.emittedDiagnostics = make(map[string]bool, len(current))
	}
	var delta map[string]bool
	for diagnostic, present := range current {
		if !present || a.emittedDiagnostics[diagnostic] {
			continue
		}
		if delta == nil {
			delta = make(map[string]bool)
		}
		delta[diagnostic] = true
		a.emittedDiagnostics[diagnostic] = true
	}
	return delta
}

func (a *codexTurnUsageAccumulator) seedResponsesUsage() *types.ResponsesUsage {
	if a == nil {
		return nil
	}

	seed := (&types.Usage{
		PromptTokens:        a.seedPromptTokens,
		PromptTokensDetails: a.seedPromptTokenDetails,
	}).ToResponsesUsage()
	seed.OutputTokens = 0
	seed.TotalTokens = seed.InputTokens
	seed.OutputTokensDetails = nil
	return seed
}

func cloneCodexResponsesUsage(usage *types.ResponsesUsage) *types.ResponsesUsage {
	if usage == nil {
		return nil
	}

	cloned := *usage
	if usage.InputTokensDetails != nil {
		details := *usage.InputTokensDetails
		cloned.InputTokensDetails = &details
	}
	if usage.OutputTokensDetails != nil {
		details := *usage.OutputTokensDetails
		cloned.OutputTokensDetails = &details
	}
	return &cloned
}
