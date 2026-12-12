package relay

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"one-api/common/logger"
	commonresponses "one-api/common/responses"
	"one-api/common/responsesws"
	"one-api/relay/relay_util"
	"one-api/types"
	"strings"
)

// Client-facing error messages must not expose parser/validation internals.
// Detailed errors are logged server-side; clients receive static messages only.
const (
	responsesWSErrorCodeInvalidResponseCreate = "invalid_response_create"
	responsesWSMessageInvalidWebsocketEvent   = "invalid websocket event"
	responsesWSMessageInvalidResponseCreate   = "invalid response.create"
)

var responsesWSSystemErrorPayloadLiteral = []byte(`{"type":"error","status":500,"error":{"type":"invalid_request_error","code":"system_error","message":"system error"}}`)

func responsesWSErrorPayload(status int, code string, message string) []byte {
	return responsesWSErrorPayloadWithParam(status, code, message, "")
}

func responsesWSSafeErrorDiagnostic(err error) string {
	if err == nil {
		return ""
	}
	return responsesWSSafeDiagnosticValue(err.Error())
}

func responsesWSErrorPayloadWithParam(status int, code string, message string, param string) []byte {
	payload := map[string]any{
		"type":   "error",
		"status": status,
		"error": map[string]any{
			"type":    "invalid_request_error",
			"code":    code,
			"message": message,
		},
	}
	if strings.TrimSpace(param) != "" {
		payload["error"].(map[string]any)["param"] = strings.TrimSpace(param)
	}
	return responsesWSMarshalErrorPayload(payload)
}

func responsesWSMarshalErrorPayload(payload any) []byte {
	encoded, err := json.Marshal(payload)
	if err == nil && len(encoded) > 0 {
		return encoded
	}
	if err != nil {
		logger.LogError(context.Background(), "responses websocket error payload marshal failed: "+err.Error())
	} else {
		logger.LogError(context.Background(), "responses websocket error payload marshal returned empty payload")
	}
	return append([]byte(nil), responsesWSSystemErrorPayloadLiteral...)
}

func responsesWSPreviousResponseNotFoundPayload() []byte {
	return responsesWSErrorPayloadWithParam(http.StatusBadRequest, "previous_response_not_found", responsesWSStaticErrorMessage("previous_response_not_found"), "previous_response_id")
}

func responsesWSFallbackPayload() []byte {
	return responsesWSErrorPayload(http.StatusUpgradeRequired, "responses_ws_unsupported_for_channel", "channel does not support Responses websocket transport")
}

func responsesWSErrorFromOpenAI(apiErr *types.OpenAIErrorWithStatusCode) []byte {
	if apiErr == nil {
		return responsesWSErrorPayload(http.StatusInternalServerError, "system_error", "system error")
	}
	errType := strings.TrimSpace(apiErr.Type)
	if errType == "" {
		errType = "one_hub_error"
	}
	code := openAIErrorCodeString(apiErr.Code, "system_error")
	if code == "previous_response_not_found" {
		return responsesWSPreviousResponseNotFoundPayload()
	}
	message := responsesWSClientMessageFromOpenAI(apiErr, code)
	param := responsesWSClientParamFromOpenAI(apiErr)
	payload := map[string]any{
		"type":   "error",
		"status": apiErr.StatusCode,
		"error": map[string]any{
			"type":    errType,
			"code":    code,
			"message": message,
			"param":   param,
		},
	}
	return responsesWSMarshalErrorPayload(payload)
}

func responsesWSClientMessageFromOpenAI(apiErr *types.OpenAIErrorWithStatusCode, code string) string {
	if apiErr == nil {
		return responsesWSStaticErrorMessage("system_error")
	}
	if apiErr.LocalError && code == unsupportedCapabilityCode && strings.TrimSpace(apiErr.Message) != "" {
		return apiErr.Message
	}
	if !apiErr.LocalError && strings.TrimSpace(apiErr.Message) != "" && apiErr.StatusCode < http.StatusInternalServerError {
		return apiErr.Message
	}
	return responsesWSStaticErrorMessage(code)
}

func responsesWSClientParamFromOpenAI(apiErr *types.OpenAIErrorWithStatusCode) string {
	if apiErr == nil {
		return ""
	}
	if apiErr.LocalError && openAIErrorCodeString(apiErr.Code, "") != unsupportedCapabilityCode {
		return ""
	}
	param := strings.TrimSpace(apiErr.Param)
	if param == "" {
		return ""
	}
	switch param {
	case "model", "input", "instructions", "tools", "tool_choice", "temperature", "top_p", "max_output_tokens", "previous_response_id", "metadata", "stream", "truncation", "context_management", "client_metadata", "service_tier", "processing_class":
		return param
	default:
		return ""
	}
}

func responsesWSErrorFromErr(err error) []byte {
	if err == nil {
		return nil
	}
	if payload := responsesws.ClientPayloadFromError(err); len(payload) > 0 {
		return payload
	}
	if errors.Is(err, responsesws.ErrStaleContinuation) {
		return responsesWSPreviousResponseNotFoundPayload()
	}
	var apiErr *types.OpenAIErrorWithStatusCode
	if errors.As(err, &apiErr) && apiErr != nil {
		return responsesWSErrorFromOpenAI(apiErr)
	}
	var event *types.Event
	if errors.As(err, &event) && event != nil && event.IsError() {
		code := openAIErrorCodeString(event.ErrorDetail.Code, "upstream_error")
		message := responsesWSStaticErrorMessage(code)
		return responsesWSErrorPayload(http.StatusBadGateway, code, message)
	}
	logCtx := context.Background()
	logger.LogError(logCtx, "responses websocket upstream error: "+responsesWSSafeErrorDiagnostic(err))
	return responsesWSErrorPayload(http.StatusBadGateway, "upstream_error", responsesWSStaticErrorMessage("upstream_error"))
}

func responsesWSStaticErrorMessage(code string) string {
	switch strings.TrimSpace(code) {
	case "invalid_event":
		return "invalid response.create event"
	case responsesWSErrorCodeInvalidResponseCreate:
		return responsesWSMessageInvalidResponseCreate
	case "responses_affinity_conflict":
		return "responses affinity conflict"
	case "quota_rollback_failed":
		return "quota rollback failed"
	case "responses_ws_attempt_failed":
		return "responses websocket turn attempt failed"
	case "responses_ws_payload_rewrite_failed":
		return "internal payload rewrite failed"
	case "responses_ws_send_queue_full":
		return "responses websocket upstream send queue is full"
	case "previous_response_not_found":
		return "previous response was not found"
	case "provider_connection_closed":
		return "upstream websocket connection closed"
	case "ws_write_failed":
		return "upstream websocket write failed"
	case "upstream_error":
		return "upstream websocket request failed"
	default:
		return "responses websocket request failed"
	}
}

func isProviderReportedContinuationMiss(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, responsesws.ErrStaleContinuation) {
		return false
	}
	payload := responsesWSErrorFromErr(err)
	if len(payload) == 0 {
		return false
	}
	return responsesws.ClassifyResponsesWSEvent(payload).ContinuationMiss || strings.Contains(strings.ToLower(err.Error()), "previous_response_not_found")
}

func mergeResponsesWSUsageEvent(usage *types.Usage, event *types.UsageEvent) {
	if usage == nil || event == nil {
		return
	}
	mergeProjectedResponsesWSUsageEvent(usage, relay_util.ProviderUsageEventForBilling(event))
}

func mergeProjectedResponsesWSUsageEvent(usage *types.Usage, event *types.UsageEvent) {
	if event.ProviderTokenEvidence {
		usage.MarkProviderReported()
		usage.PromptTokens += event.InputTokens
		usage.CompletionTokens += event.OutputTokens
		usage.TotalTokens += event.TotalTokens
		usage.PromptTokensDetails.Merge(&event.InputTokenDetails)
		usage.CompletionTokensDetails.Merge(&event.OutputTokenDetails)
		usage.ExtraTokens = mergeIntMaps(usage.ExtraTokens, event.ExtraTokens)
	}
	mergeResponsesWSIndependentUsageUnits(usage, event.ExtraUsageUnits, event.ProviderIndependentUsageUnits)
	usage.ResponsesSearch.Merge(event.ResponsesSearch)
	usage.MergeExtraBilling(event.ExtraBilling)
	if usage.ProviderExtraBilling == nil && len(event.ProviderExtraBilling) > 0 {
		usage.ProviderExtraBilling = make(map[string]bool)
	}
	for key, present := range event.ProviderExtraBilling {
		if present {
			usage.ProviderExtraBilling[key] = true
		}
	}
	usage.MergeBillingDiagnostics(event.BillingDiagnostics)
	usage.AttributionConflict = usage.AttributionConflict || event.AttributionConflict
	usage.MergeProviderAttribution(event.ResponseModel, event.ServiceTier)
	usage.MergeProviderSpeed(event.Speed, event.SpeedConflict)
}

func mergeResponsesWSIndependentUsageUnits(usage *types.Usage, units map[string]float64, providerEvidence map[string]bool) {
	for key, present := range providerEvidence {
		if !present {
			continue
		}
		if usage.ProviderIndependentUsageUnits == nil {
			usage.ProviderIndependentUsageUnits = make(map[string]bool, len(providerEvidence))
		}
		usage.ProviderIndependentUsageUnits[key] = true
		if value, exists := units[key]; exists {
			if usage.ExtraUsageUnits == nil {
				usage.ExtraUsageUnits = make(map[string]float64, len(providerEvidence))
			}
			usage.ExtraUsageUnits[key] += value
		}
	}
}

// 终态 usage 是绝对快照，只有缺少整个 usage 时才沿用累计 token。
// 工具和独立计费单位可由先前的事件单独提供。
func mergeResponsesWSTerminalResponse(observed *types.Usage, response *types.OpenAIResponsesResponses, tracker *commonresponses.ImageGenerationStreamTracker) *types.Usage {
	if observed == nil || response == nil {
		return nil
	}
	response.Usage.MarkProviderReported()
	terminal := &types.Usage{}
	commonresponses.ApplyResponsesUsageWithImageTracker(terminal, response, tracker)
	observed.MergeProviderAttribution(terminal.ResponseModel, terminal.ServiceTier)
	observed.AttributionConflict = observed.AttributionConflict || terminal.AttributionConflict
	observed.ProviderTokenConflict = observed.ProviderTokenConflict || terminal.ProviderTokenConflict
	observed.MergeBillingDiagnostics(terminal.BillingDiagnostics)
	observed.ResponsesSearch.Merge(terminal.ResponsesSearch)
	commonresponses.MergeResponsesExtraBillingMax(observed, terminal.ExtraBilling)
	for key, billing := range terminal.ExtraBilling {
		observed.MarkProviderExtraBilling(key, billing)
	}
	if response.Usage == nil {
		return nil
	}
	observed.PromptTokens = terminal.PromptTokens
	observed.CompletionTokens = terminal.CompletionTokens
	observed.TotalTokens = terminal.TotalTokens
	observed.PromptTokensDetails = terminal.PromptTokensDetails
	observed.CompletionTokensDetails = terminal.CompletionTokensDetails
	observed.ExtraTokens = maps.Clone(terminal.ExtraTokens)
	observed.ProviderTokenFields = maps.Clone(terminal.ProviderTokenFields)
	observed.ProviderReported = terminal.ProviderReported

	terminal.ExtraBilling = maps.Clone(observed.ExtraBilling)
	terminal.ProviderExtraBilling = maps.Clone(observed.ProviderExtraBilling)
	terminal.ResponsesSearch = observed.ResponsesSearch
	terminal.BillingDiagnostics = maps.Clone(observed.BillingDiagnostics)
	terminal.AttributionConflict = observed.AttributionConflict
	terminal.ProviderTokenConflict = observed.ProviderTokenConflict
	terminal.MergeProviderAttribution(observed.ResponseModel, observed.ServiceTier)
	terminal.MergeProviderSpeed(observed.Speed, observed.SpeedConflict)
	mergeResponsesWSIndependentUsageUnits(terminal, observed.ExtraUsageUnits, observed.ProviderIndependentUsageUnits)
	if observed.ProviderOperationUnits != nil {
		terminal.ProviderOperationUnits = new(*observed.ProviderOperationUnits)
	}
	return terminal
}

func mergeResponsesWSAttachedFrameUsage(usage *types.Usage, classified responsesws.ResponsesTerminalResult, eventUsage *types.UsageEvent) {
	if usage == nil || eventUsage == nil {
		return
	}
	eventUsage = relay_util.ProviderUsageEventForBilling(eventUsage)
	// 同帧的 response.usage 已提供绝对 token 快照，附带事件只补独立的增量证据。
	if classified.Response != nil && classified.Response.Usage != nil {
		eventUsage.ProviderTokenEvidence = false
	}
	mergeProjectedResponsesWSUsageEvent(usage, eventUsage)
}

func mergeIntMaps(dst map[string]int, src map[string]int) map[string]int {
	if len(src) == 0 {
		return dst
	}
	if dst == nil {
		dst = make(map[string]int, len(src))
	}
	for key, value := range src {
		dst[key] += value
	}
	return dst
}

// 明确的 create 续接拒绝发生在绑定 Response 之前；泛化 error 不提供该事实。
