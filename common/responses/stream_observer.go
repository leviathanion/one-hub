package responses

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"one-api/types"
)

type StreamObserver struct {
	finalResponse      *types.OpenAIResponsesResponses
	terminalSeen       bool
	terminalKind       StreamTerminalKind
	lifecycleError     error
	terminalError      *StreamErrorEvent
	observedResponseID string
	nonErrorEventSeen  bool
	responseIDObserver func(string)
}

type StreamTerminalKind uint8

const (
	StreamTerminalNone StreamTerminalKind = iota
	StreamTerminalResponse
	StreamTerminalError
)

func NewStreamObserver() *StreamObserver {
	return &StreamObserver{}
}

func (observer *StreamObserver) SetResponseIDObserver(callback func(string)) {
	if observer != nil {
		observer.responseIDObserver = callback
	}
}

func (observer *StreamObserver) ObserveRawEvent(rawEvent string) {
	if observer == nil || observer.lifecycleError != nil {
		return
	}
	if name, payload, ok := SSEEventFields(rawEvent); ok {
		observer.observeSSEPayload(name, payload)
	}
}

func (observer *StreamObserver) ObserveEvent(rawEvent string) error {
	observer.ObserveRawEvent(rawEvent)
	return observer.LifecycleError()
}

// 生命周期只负责资源身份。未识别的事件仍交给用量观察者独立提取证据。
func (observer *StreamObserver) ObserveEventWithUsage(rawEvent string, observe func(string) error) error {
	if err := observer.ObserveEvent(rawEvent); err != nil || observe == nil {
		return err
	}
	return observe(rawEvent)
}

func (observer *StreamObserver) observeSSEPayload(name, payload string) {
	payload = strings.TrimSpace(payload)
	if payload == "" || payload == "[DONE]" {
		return
	}

	raw := []byte(payload)
	observed, err := ObserveEventLifecycle(raw)
	// 只有生命周期事件可以登记资源。错误中的 response 可能只是 HTTP 诊断。
	if isSSEError(name, observed.Type, raw) {
		observer.markTerminal(StreamTerminalError)
		var detail struct {
			StreamErrorEvent
			Error *StreamErrorEvent `json:"error,case:strict"`
		}
		if json.Unmarshal(raw, &detail) == nil {
			observer.terminalError = &detail.StreamErrorEvent
			if detail.Error != nil {
				observer.terminalError = detail.Error
			}
		}
		return
	}
	observer.nonErrorEventSeen = true
	eventType := observed.Type
	if err != nil || !IsResponseLifecycleEvent(eventType) {
		return
	}

	responseID := ""
	if observed.Response != nil {
		responseID = observed.Response.ID
	}
	if IsTerminalEventType(eventType) && responseID == "" {
		if !observed.ResponseObject || observer.observedResponseID == "" {
			observer.setLifecycleError(errors.New("responses stream terminal requires response.id"))
			return
		}
		// 仅在省略 ID 时沿用既有资源归属，不能替其他响应认领终态。
		if id, ok := observed.Response.EventResponseID(observed.topResponseID); !ok || id != "" && id != observer.observedResponseID {
			return
		}
		responseID = observer.observedResponseID
	}
	if responseID != "" && observer.observedResponseID != "" && responseID != observer.observedResponseID {
		observer.setLifecycleError(fmt.Errorf("responses stream response.id changed from %s to %s", observer.observedResponseID, responseID))
		return
	}

	wasResponseTerminal := observer.terminalKind == StreamTerminalResponse
	if IsTerminalEventType(eventType) {
		observer.markTerminal(StreamTerminalResponse)
	}

	if observed.Response != nil {
		responseCopy := *observed.Response
		responseCopy.ID = responseID
		if observer.finalResponse == nil || IsTerminalEventType(eventType) && !wasResponseTerminal {
			observer.finalResponse = &responseCopy
		}
		if responseID != "" && observer.observedResponseID == "" {
			observer.observedResponseID = responseID
			if observer.responseIDObserver != nil {
				observer.responseIDObserver(responseID)
			}
		}
	}
}

// ProviderRejected requires an error before any accepted non-error payload.
// Absence of a response ID alone cannot prove that no provider work occurred.
func (observer *StreamObserver) ProviderRejected() bool {
	return observer != nil && observer.terminalKind == StreamTerminalError && observer.observedResponseID == "" && !observer.nonErrorEventSeen
}

func (observer *StreamObserver) markTerminal(kind StreamTerminalKind) {
	if observer == nil {
		return
	}
	if observer.terminalSeen && observer.terminalKind == StreamTerminalResponse {
		return
	}
	observer.terminalSeen = true
	observer.terminalKind = kind
}

func (observer *StreamObserver) setLifecycleError(err error) {
	if observer == nil {
		return
	}
	if observer.lifecycleError == nil {
		observer.lifecycleError = err
	}
}

func (observer *StreamObserver) LifecycleError() error {
	if observer == nil {
		return errors.New("responses stream observer is required")
	}
	return observer.lifecycleError
}

func (observer *StreamObserver) TerminalSeen() bool {
	return observer != nil && observer.terminalSeen
}

func (observer *StreamObserver) TerminalKind() StreamTerminalKind {
	if observer == nil {
		return StreamTerminalNone
	}
	return observer.terminalKind
}

func (observer *StreamObserver) TerminalError() *StreamErrorEvent {
	if observer == nil || observer.terminalError == nil {
		return nil
	}
	copy := *observer.terminalError
	return &copy
}

func (observer *StreamObserver) ObservedResponseID() string {
	if observer == nil {
		return ""
	}
	return observer.observedResponseID
}

func (observer *StreamObserver) FinalResponse() *types.OpenAIResponsesResponses {
	if observer == nil {
		return nil
	}
	return observer.finalResponse
}

func IsTerminalEventType(eventType string) bool {
	switch strings.TrimSpace(eventType) {
	case "response.completed", "response.failed", "response.incomplete":
		return true
	default:
		return false
	}
}

func IsResponseLifecycleEvent(eventType string) bool {
	return eventType == "response.created" || eventType == "response.queued" || eventType == "response.in_progress" || IsTerminalEventType(eventType)
}
