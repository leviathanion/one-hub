package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"

	"one-api/common"
	"one-api/common/jsonobject"
	commonresponses "one-api/common/responses"
	"one-api/common/responsesws"
	"one-api/model"
	"one-api/types"
)

// 每个真实 response 独立观察工具用量；观察容量不影响原帧交付。
const openAIResponsesWSMaxTrackedResponses = 64

type openAIResponsesWSAdapter struct {
	mu        sync.Mutex
	responses map[string]*openAIResponsesWSToolObservation
}

type openAIResponsesWSToolObservation struct {
	responseModel string
	serviceTier   string
	search        commonresponses.SearchUsageTracker
}

func (p *OpenAIProvider) OpenResponsesWS(ctx context.Context, req *responsesws.OpenRequest) (responsesws.Upstream, *types.OpenAIErrorWithStatusCode) {
	if p == nil {
		return nil, common.StringErrorWrapperLocal("provider is required", "ws_request_failed", http.StatusInternalServerError)
	}
	if req == nil {
		return nil, common.StringErrorWrapperLocal("responses websocket open request is required", "invalid_request_error", http.StatusBadRequest)
	}
	modelName := req.SelectedModel
	if !p.supportsNativeResponsesWSTransport() {
		return nil, responsesWSUnsupportedForChannel()
	}
	conn, credentials, errWithCode := p.openResponsesWSConnWithHeaders(ctx, modelName, req.InboundHeaders)
	if errWithCode != nil {
		return nil, errWithCode
	}
	return responsesws.NewNativeSession(conn, &openAIResponsesWSAdapter{}, responsesws.NativeSessionOptions{
		Credentials:  credentials,
		Context:      ctx,
		Diagnostics:  req.Diagnostics,
		ProviderName: "openai",
		ChannelID:    req.ChannelID,
		Transport:    "responses-ws",
	}), nil
}

func responsesWSUnsupportedForChannel() *types.OpenAIErrorWithStatusCode {
	return common.StringErrorWrapperLocal("channel does not support Responses websocket transport", "responses_ws_unsupported_for_channel", http.StatusUpgradeRequired)
}

func (p *OpenAIProvider) supportsNativeResponsesWSTransport() bool {
	if p == nil {
		return false
	}
	if p.Channel == nil {
		return false
	}
	if p.IsAzure {
		return true
	}
	if strings.TrimSpace(p.Config.Responses) == "" {
		return false
	}
	if model.IsOfficialOpenAIBaseURL(p.GetBaseURL()) {
		return true
	}
	if p.responsesWSNativeExplicitlyEnabled() {
		return true
	}
	return false
}

func (p *OpenAIProvider) responsesWSNativeExplicitlyEnabled() bool {
	if p == nil || p.Channel == nil {
		return false
	}
	enabled, _ := p.Channel.GetOtherBoolField("responses_ws_native")
	return enabled
}

func (a *openAIResponsesWSAdapter) PrepareClientFrame(_ context.Context, frame responsesws.Frame) (responsesws.Frame, error) {
	if frame.Kind() != responsesws.FrameKindText {
		return responsesws.Frame{}, responsesws.ErrInvalidFrame
	}
	if _, err := responsesws.ParseClientEventEnvelope(frame.Payload()); err != nil {
		return responsesws.Frame{}, err
	}
	return frame, nil
}

func (a *openAIResponsesWSAdapter) HandleProviderFrame(_ context.Context, frame responsesws.Frame) responsesws.ProviderFrameResult {
	if frame.Kind() != responsesws.FrameKindText {
		return responsesws.ProviderFrameResult{
			Origin:         responsesws.RecvDetailOriginProviderMalformed,
			Err:            responsesws.ErrNativeProtocol,
			CloseTransport: true,
		}
	}
	payload := frame.Payload()

	envelope, err := responsesws.ParseProviderEventEnvelope(payload)
	if err != nil {
		return responsesws.ProviderFrameResult{
			Origin:         responsesws.RecvDetailOriginProviderMalformed,
			Err:            err,
			CloseTransport: true,
		}
	}
	if envelope.Type == "session.created" || envelope.Type == "session.updated" {
		payload, err = sanitizeOpenAIResponsesWSSession(payload, envelope.Object["session"])
		if err != nil {
			return responsesws.ProviderFrameResult{Origin: responsesws.RecvDetailOriginProviderMalformed, Err: err, CloseTransport: true}
		}
	}
	if responsesws.IsAuxiliaryControlEvent(envelope.Type) {
		out := responsesws.NewTextFrame(payload)
		return responsesws.ProviderFrameResult{EmitFrame: &out, Origin: responsesws.RecvDetailOriginProviderFrame}
	}
	// 计费观察失败不会改变安全原帧的交付。
	usage := a.acceptedProviderUsage(envelope.EventID, payload)

	out := responsesws.NewTextFrame(append([]byte(nil), payload...))
	return responsesws.ProviderFrameResult{
		EmitFrame: &out,
		Usage:     usage,
		Origin:    responsesws.RecvDetailOriginProviderFrame,
	}
}

// 仅移除会话协议中的上游临时凭据；业务数据和无凭据原帧不改写。
func sanitizeOpenAIResponsesWSSession(payload, sessionRaw []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(sessionRaw, &fields) != nil {
		return payload, nil
	}
	if _, exists := fields["client_secret"]; !exists {
		return payload, nil
	}
	session, err := jsonobject.Parse(sessionRaw)
	if err != nil {
		return nil, responsesws.ErrInvalidProviderEventPayload
	}
	session.Delete("client_secret")
	safe, err := session.MarshalJSON()
	if err != nil {
		return nil, err
	}
	envelope, err := jsonobject.Parse(payload)
	if err != nil {
		return nil, responsesws.ErrInvalidProviderEventPayload
	}
	if err := envelope.SetRaw("session", safe); err != nil {
		return nil, err
	}
	return envelope.MarshalJSON()
}

// acceptedProviderUsage extracts only facts accepted at the provider-frame
// boundary.  Token snapshots keep the existing terminal path.  A completed
// web_search_call is emitted as an independent delta because it is valid
// provider billing evidence even when the overall response has no usage.
func (a *openAIResponsesWSAdapter) acceptedProviderUsage(providerEventID string, payload []byte) *types.UsageEvent {
	event, ok := commonresponses.ParseStreamUsageEvent(payload)
	if !ok {
		return nil
	}
	if a == nil {
		return openAIResponsesWSEventUsage(providerEventID, event)
	}

	responseID := responsesws.ProviderResponseID(payload)
	if responseID == "" || len(responseID) > 1024 {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	state := a.responses[responseID]
	var usage *types.UsageEvent
	var observed types.Usage
	var trackingErr error
	switch event.Type {
	case "response.created", "response.queued", "response.in_progress":
		if state == nil {
			if event.Type != "response.created" || len(a.responses) >= openAIResponsesWSMaxTrackedResponses {
				return nil
			}
			if a.responses == nil {
				a.responses = make(map[string]*openAIResponsesWSToolObservation)
			}
			state = &openAIResponsesWSToolObservation{}
			a.responses[responseID] = state
		}
		state.search.ObserveTools(event.Response)
		if event.Response != nil {
			if state.responseModel == "" {
				state.responseModel = strings.TrimSpace(event.Response.Model)
			}
			if state.serviceTier == "" {
				state.serviceTier = strings.TrimSpace(event.Response.ServiceTier)
			}
		}
		return nil
	case "response.output_item.done":
		if state == nil {
			return nil
		}
		trackingErr = state.search.ObserveDone(&observed, event.Item, event.ItemID, event.OutputIndex)
	case "response.completed", "response.failed", "response.incomplete":
		delete(a.responses, responseID)
		usage = openAIResponsesWSEventUsage(providerEventID, event)
		if state == nil {
			return usage
		}
		trackingErr = state.search.ObserveTerminal(&observed, event.Response)
	default:
		return nil
	}
	if trackingErr != nil {
		observed.AddBillingDiagnostic(commonresponses.ResponsesStreamTrackingFailureCode(trackingErr))
	}
	if len(observed.ExtraBilling) == 0 && len(observed.BillingDiagnostics) == 0 {
		return usage
	}
	if usage == nil {
		usage = &types.UsageEvent{
			ProviderEventID: providerEventID,
			ResponseID:      responseID,
			ResponseModel:   state.responseModel,
			ServiceTier:     state.serviceTier,
			ItemID:          event.ItemID,
		}
	}
	observed.MergeBillingDiagnostics(usage.BillingDiagnostics)
	usage.BillingDiagnostics = observed.BillingDiagnostics
	usage.ExtraBilling = observed.ExtraBilling
	usage.ProviderExtraBilling = observed.ProviderExtraBilling
	return usage
}

func openAIResponsesWSEventUsage(providerEventID string, event commonresponses.StreamUsageEvent) *types.UsageEvent {
	if !commonresponses.IsTerminalEventType(event.Type) || event.Response == nil || event.Response.Usage == nil {
		return nil
	}
	event.Response.Usage.MarkProviderReported()
	usage := event.Response.Usage.ToOpenAIUsage()
	if usage == nil {
		return nil
	}
	event.Response.ApplyUsageAttribution(usage)
	return &types.UsageEvent{
		InputTokens:           usage.PromptTokens,
		OutputTokens:          usage.CompletionTokens,
		TotalTokens:           usage.TotalTokens,
		InputTokenDetails:     usage.PromptTokensDetails,
		OutputTokenDetails:    usage.CompletionTokensDetails,
		Source:                types.UsageSourceResponsesResponse,
		BillingBasis:          types.UsageBillingBasisTokens,
		ProviderEventID:       providerEventID,
		ResponseID:            event.Response.ID,
		ResponseModel:         strings.TrimSpace(event.Response.Model),
		ServiceTier:           strings.TrimSpace(event.Response.ServiceTier),
		ExtraTokens:           usage.GetExtraTokens(),
		ProviderTokenEvidence: usage.HasProviderUsage(),
		ProviderTokenConflict: usage.ProviderTokenConflict,
		AttributionConflict:   usage.AttributionConflict,
		BillingDiagnostics:    usage.BillingDiagnostics,
	}
}

func (a *openAIResponsesWSAdapter) MapProviderClose(_ context.Context, info responsesws.ProviderCloseInfo) responsesws.ProviderCloseResult {
	if openAIResponsesWSNativeProviderCloseInfo(info) {
		return responsesws.ProviderCloseResult{
			ProviderClose: &responsesws.ProviderClose{Code: info.Code, Reason: info.Reason, Err: info.Err},
			Origin:        responsesws.RecvDetailOriginNativeProviderClose,
		}
	}
	return responsesws.ProviderCloseResult{}
}

func openAIResponsesWSNativeProviderCloseInfo(info responsesws.ProviderCloseInfo) bool {
	return info.Kind == responsesws.ProviderCloseKindPeerClose
}

var _ responsesws.ProviderAdapter = (*openAIResponsesWSAdapter)(nil)
