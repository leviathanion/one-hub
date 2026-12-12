package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"one-api/common/logger"
	commonresponses "one-api/common/responses"
	"one-api/types"
)

const codexSupplierMalformedPayloadLogLimit = 4096

func isCodexSupplierBootstrapPayload(payload []byte) bool {
	var event struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(payload, &event); err != nil {
		return false
	}
	return strings.TrimSpace(event.Type) == types.EventTypeSessionCreated
}

func isCodexSupplierTerminalEvent(event *types.OpenAIResponsesStreamResponses) bool {
	if event == nil {
		return false
	}
	return classifyCodexSupplierTerminal(event.Type, event.Response, event.Type == types.EventTypeError).isTerminal()
}

// 同一帧的归属、终态和用量使用同一份解析结果，交付仍使用原始载荷。
type codexSupplierEvent struct {
	types.OpenAIResponsesStreamResponses
	ResponseID     string
	lifecycle      bool
	terminalReason string
}

func parseCodexSupplierPayload(payload []byte) *codexSupplierEvent {
	var wire commonresponses.StreamEventFields
	if err := json.Unmarshal(payload, &wire); err != nil {
		logger.LogError(context.Background(), "codex supplier message unmarshal failed: "+err.Error())
		return &codexSupplierEvent{}
	}
	event := &codexSupplierEvent{}
	event.Type = wire.EventType()
	switch event.Type {
	case types.EventTypeSessionCreated:
		return event
	case types.EventTypeError:
		// 错误帧不参与计费。无可用 ID 时按连接错误收尾，两个 ID 冲突时只交付。
		var nested struct {
			ID string `json:"id,case:strict"`
		}
		_ = types.DecodeOptionalRawValue(wire.Response, &nested)
		_ = types.DecodeOptionalRawValue(wire.ResponseID, &event.ResponseID)
		if event.ResponseID == "" {
			event.ResponseID = nested.ID
		} else if nested.ID != "" && nested.ID != event.ResponseID {
			return &codexSupplierEvent{}
		}
		if event.ResponseID != "" {
			event.terminalReason = types.EventTypeError
		}
		return event
	case "response.output_item.added", "response.output_item.done", "response.image_generation_call.partial_image":
		var nested struct {
			ID json.RawMessage `json:"id,case:strict"`
		}
		if !types.DecodeOptionalRawValue(wire.Response, &nested) {
			return &codexSupplierEvent{}
		}
		id, ok := types.ResponsesEventID(wire.ResponseID, nested.ID)
		if !ok {
			return &codexSupplierEvent{}
		}
		event.ResponseID = id
		if !types.DecodeOptionalRawValue(wire.Item, &event.Item) ||
			!types.DecodeOptionalRawValue(wire.ItemID, &event.ItemID) ||
			!types.DecodeOptionalRawValue(wire.OutputIndex, &event.OutputIndex) ||
			!types.DecodeOptionalRawValue(wire.PartialImageIndex, &event.PartialImageIndex) {
			return &codexSupplierEvent{}
		}
		return event
	case types.EventTypeResponseDone, "response.updated", "response.cancelled", "response.canceled":
		// Codex 私有生命周期事件。
	default:
		if !commonresponses.IsResponseLifecycleEvent(event.Type) {
			return &codexSupplierEvent{}
		}
	}
	if len(wire.Response) > 0 && string(wire.Response) != "null" {
		event.Response = &types.OpenAIResponsesResponses{}
		if err := event.Response.DecodeCapturedProviderJSON(wire.Response); err != nil {
			return &codexSupplierEvent{}
		}
	}
	id, ok := event.Response.EventResponseID(wire.ResponseID)
	if !ok {
		return &codexSupplierEvent{}
	}
	event.ResponseID = id
	event.lifecycle = true
	if isCodexSupplierTerminalEvent(&event.OpenAIResponsesStreamResponses) {
		event.terminalReason = codexSupplierTerminationReason(event.Type, event.Response)
	}
	return event
}

func (event *codexSupplierEvent) observeUsage(accumulator *codexTurnUsageAccumulator) (*types.UsageEvent, error) {
	if event.Type == types.EventTypeError || event.Type == "" || event.Type == types.EventTypeSessionCreated {
		return nil, nil
	}
	if accumulator == nil {
		accumulator = newCodexTurnUsageAccumulator()
	}
	before := accumulator.toolUsage.ResponsesSearch
	if err := accumulator.ObserveEvent(&event.OpenAIResponsesStreamResponses); err != nil {
		return accumulator.BillingUsageEvent(), err
	}
	if event.terminalReason != "" && event.Response != nil {
		cancelledWithoutUsage := event.Response.Usage == nil && strings.TrimSpace(event.Response.Status) == types.ResponseStatusCancelled
		usage := accumulator.ResolveUsageEvent(event.Response)
		if !cancelledWithoutUsage || usage.ResponsesSearch.NumRequests != nil || usage.ResponsesSearch.Conflict {
			return usage, nil
		}
	} else if usage := accumulator.BillingUsageEvent(); usage != nil {
		return usage, nil
	}
	// 工具声明可能晚于已交付的完成项。只补归类，不重发次数或估算 token。
	if search := accumulator.toolUsage.ResponsesSearch; search != before && len(accumulator.emittedExtraBilling) > 0 {
		return &types.UsageEvent{ResponsesSearch: search}, nil
	}
	return nil, nil
}

func codexSupplierTerminationReason(eventType string, response *types.OpenAIResponsesResponses) string {
	if response != nil {
		if status := strings.TrimSpace(response.Status); status != "" {
			return "response." + status
		}
	}
	if trimmed := strings.TrimSpace(eventType); trimmed != "" {
		return trimmed
	}
	return "response.completed"
}

type codexSupplierErrorDetail struct {
	Type       string
	Code       string
	Message    string
	Param      string
	Status     int
	ResponseID string
}

type codexSupplierErrorPayload struct {
	Type       *string                         `json:"type,omitempty"`
	Status     int                             `json:"status,omitempty"`
	StatusCode int                             `json:"status_code,omitempty"`
	Code       *string                         `json:"code,omitempty"`
	Message    *string                         `json:"message,omitempty"`
	Param      any                             `json:"param,omitempty"`
	Error      *types.OpenAIError              `json:"error,omitempty"`
	Response   *types.OpenAIResponsesResponses `json:"response,omitempty"`
}

func codexSupplierErrorDetailFromPayload(event *types.OpenAIResponsesStreamResponses, payload []byte) codexSupplierErrorDetail {
	detail := codexSupplierErrorDetail{Type: "provider_error", Message: "provider websocket error"}
	if event != nil {
		if event.Response != nil {
			detail.ResponseID = strings.TrimSpace(event.Response.ID)
			applyCodexSupplierOpenAIErrorDetail(&detail, event.Response.Error)
		}
		if event.Code != nil {
			if code := strings.TrimSpace(*event.Code); code != "" {
				detail.Code = code
			}
		}
		if event.Message != nil {
			if message := strings.TrimSpace(*event.Message); message != "" {
				detail.Message = message
			}
		}
		if event.Param != nil {
			if param := codexSupplierAnyString(*event.Param); param != "" {
				detail.Param = param
			}
		}
	}

	var wire codexSupplierErrorPayload
	if len(payload) > 0 && json.Unmarshal(payload, &wire) == nil {
		if wire.Status > 0 {
			detail.Status = wire.Status
		} else if wire.StatusCode > 0 {
			detail.Status = wire.StatusCode
		}
		if wire.Type != nil {
			if errType := strings.TrimSpace(*wire.Type); errType != "" && errType != types.EventTypeError {
				detail.Type = errType
			}
		}
		applyCodexSupplierOpenAIErrorDetail(&detail, wire.Error)
		if wire.Response != nil {
			if responseID := strings.TrimSpace(wire.Response.ID); responseID != "" {
				detail.ResponseID = responseID
			}
			applyCodexSupplierOpenAIErrorDetail(&detail, wire.Response.Error)
		}
		if wire.Code != nil {
			if code := strings.TrimSpace(*wire.Code); code != "" {
				detail.Code = code
			}
		}
		if wire.Message != nil {
			if message := strings.TrimSpace(*wire.Message); message != "" {
				detail.Message = message
			}
		}
		if param := codexSupplierAnyString(wire.Param); param != "" {
			detail.Param = param
		}
	}

	if strings.TrimSpace(detail.Type) == "" {
		detail.Type = "provider_error"
	}
	if strings.TrimSpace(detail.Code) == "" || (detail.Code == "provider_error" && detail.Type != "provider_error") {
		detail.Code = detail.Type
	}
	if strings.TrimSpace(detail.Code) == "" {
		detail.Code = "provider_error"
	}
	if strings.TrimSpace(detail.Message) == "" {
		detail.Message = "provider websocket error"
	}
	return detail
}

func applyCodexSupplierOpenAIErrorDetail(detail *codexSupplierErrorDetail, openAIError *types.OpenAIError) {
	if detail == nil || openAIError == nil {
		return
	}
	if errType := strings.TrimSpace(openAIError.Type); errType != "" {
		detail.Type = errType
	}
	if code := codexRealtimeErrorCodeString(openAIError.Code, ""); code != "" {
		detail.Code = code
	}
	if message := strings.TrimSpace(openAIError.Message); message != "" {
		detail.Message = message
	}
	if param := strings.TrimSpace(openAIError.Param); param != "" {
		detail.Param = param
	}
}

func codexSupplierAnyString(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(typed)
	default:
		return strings.TrimSpace(fmt.Sprint(typed))
	}
}

func codexSupplierErrorLogMessage(detail codexSupplierErrorDetail, payload []byte) string {
	return fmt.Sprintf(
		"codex supplier error: type=%s code=%s status=%d message=%s param=%s response_id=%s payload=%s",
		codexRealtimeLogValue(detail.Type),
		codexRealtimeLogValue(detail.Code),
		detail.Status,
		codexRealtimeLogValue(detail.Message),
		codexRealtimeLogValue(detail.Param),
		codexRealtimeLogValue(detail.ResponseID),
		codexRealtimeLogValue(codexSupplierPayloadSnippet(payload)),
	)
}

func codexSupplierPayloadSnippet(payload []byte) string {
	if len(payload) <= codexSupplierMalformedPayloadLogLimit {
		return string(payload)
	}
	return string(payload[:codexSupplierMalformedPayloadLogLimit]) + "...(truncated)"
}
