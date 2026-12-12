package gemini

import (
	"encoding/json"
	"math"
	"net/http"
	"one-api/common"
	"one-api/common/providerresponse"
	"one-api/common/requestctx"
	"one-api/common/requester"
	"one-api/common/responses"
	"one-api/types"
	"strings"
)

type nativeStreamHandler struct {
	usage                *types.Usage
	requireCachedContent bool
	requireInputImage    bool
	expectedCandidates   int
	observedCandidates   map[int64]struct{}
	finishedCandidates   map[int64]struct{}
	terminalObserved     bool

	credentials []string
	framer      *requester.SSEEventFramer
	started     bool
}

func (p *GeminiProvider) CreateGeminiChat(request *NativeRequest) (*GeminiChatResponse, *types.OpenAIErrorWithStatusCode) {
	if request.UsesGoogleSearch() {
		return nil, common.StringErrorWrapperLocal("Google Search grounding has no configured provider-unit price contract", "gemini_grounding_billing_unsupported", http.StatusBadRequest)
	}
	req, errWithCode := p.newChatHTTPRequest(request.Model, request.Stream, request.Raw)
	if errWithCode != nil {
		return nil, errWithCode
	}
	defer req.Body.Close()

	geminiResponse := &GeminiChatResponse{}
	geminiResponse.EnableProviderRawJSONCapture()
	// 发送请求
	httpResponse, errWithCode := p.Requester.SendRequestPreservingNativeDialect(req, geminiResponse, false)
	if errWithCode != nil {
		return nil, errWithCode
	}
	if p.Context != nil && httpResponse != nil {
		p.Context.Set(requestctx.ProviderResponseHeadersContextKey, requestctx.SafeProviderResponseHeaders(httpResponse.Header))
		p.Context.Set(requestctx.ProviderResponseStatusContextKey, httpResponse.StatusCode)
	}

	usage := p.GetUsage()
	if geminiResponse.UsageMetadata != nil {
		*usage = ConvertOpenAIUsage(geminiResponse.UsageMetadata, firstNonEmpty(geminiResponse.ModelVersion, geminiResponse.Model))
		applyGeminiUsageRequirements(usage, request.UsesCachedContent(), request.UsesInputImages())
	}
	geminiResponse.EnableProviderRawJSONReplay()

	return geminiResponse, nil
}

func (p *GeminiProvider) CreateGeminiChatStream(request *NativeRequest) (requester.StreamReaderInterface[string], *types.OpenAIErrorWithStatusCode) {
	if request.UsesGoogleSearch() {
		return nil, common.StringErrorWrapperLocal("Google Search grounding has no configured provider-unit price contract", "gemini_grounding_billing_unsupported", http.StatusBadRequest)
	}
	req, errWithCode := p.newChatHTTPRequest(request.Model, request.Stream, request.Raw)
	if errWithCode != nil {
		return nil, errWithCode
	}
	defer req.Body.Close()

	// 发送请求
	streamRequester := p.Requester.ForHTTPProfile(requester.HTTPProfileLongStream)
	resp, errWithCode := streamRequester.SendRequestRawCheckedNativeDialect(req, providerresponse.OperationUnknown)
	if errWithCode != nil {
		return nil, errWithCode
	}

	if p.Context != nil && resp != nil {
		p.Context.Set(requestctx.ProviderResponseHeadersContextKey, requestctx.SafeProviderResponseHeaders(resp.Header))
		p.Context.Set(requestctx.ProviderResponseStatusContextKey, resp.StatusCode)
	}
	return NewNativeStream(streamRequester, resp, request, p.Usage, p.GetChannel().Key)
}

// NewNativeStream 让 Gemini 和 Vertex AI 共用原生 SSE 的分帧、用量和终态观察。
func NewNativeStream(streamRequester *requester.HTTPRequester, resp *http.Response, request *NativeRequest, usage *types.Usage, credentials ...string) (requester.StreamReaderInterface[string], *types.OpenAIErrorWithStatusCode) {
	h := &nativeStreamHandler{
		usage:                usage,
		requireCachedContent: request.UsesCachedContent(),
		requireInputImage:    request.UsesInputImages(),
		expectedCandidates:   request.expectedCandidateCount(),
		credentials:          credentials,
		framer:               requester.NewSSEEventFramer(16 << 20),
	}
	return requester.RequestNoTrimStreamWithEmitterOptions(streamRequester, resp, h.handleLine, requester.StreamReadOptions{
		SSELines:                  true,
		RequireProtocolTerminal:   true,
		ProtocolTerminalPredicate: h.protocolTerminalObserved,
	})
}

func (h *nativeStreamHandler) handleLine(rawLine *[]byte, emitter requester.StreamEmitter[string]) {
	line := *rawLine
	event, complete, err := h.framer.PushLine(line)
	*rawLine = nil
	if err != nil {
		*rawLine = requester.StreamClosed
		emitter.SendError(err)
		return
	}
	if !complete {
		// 末尾心跳可以没有空行。仅单独交付注释，避免拆散已有字段的事件。
		if h.terminalObserved && h.framer.BufferedLen() == len(line) && requester.SSECommentsOnly(string(line)) {
			emitter.SendData(h.framer.TakePending())
		}
		return
	}
	wire := string(event)
	logical := wire
	if !h.started {
		h.started = true
		logical = strings.TrimPrefix(logical, requester.SSEUTF8BOM)
	}
	payload, hasData := responses.SSEDataPayload(logical)
	var geminiResponse GeminiChatResponse
	if !hasData || json.Unmarshal([]byte(payload), &geminiResponse) != nil {
		emitter.SendData(wire)
		return
	}
	if geminiResponse.UsageMetadata != nil {
		usage := ConvertOpenAIUsage(geminiResponse.UsageMetadata, firstNonEmpty(geminiResponse.ModelVersion, geminiResponse.Model))
		usage.MergeProviderAttribution(h.usage.ResponseModel, h.usage.ServiceTier)
		applyGeminiUsageRequirements(&usage, h.requireCachedContent, h.requireInputImage)
		*h.usage = usage
	}
	if !emitter.SendData(wire) {
		return
	}
	if geminiResponse.ErrorInfo != nil {
		for _, credential := range h.credentials {
			cleaningError(geminiResponse.ErrorInfo, credential)
		}
		*rawLine = requester.StreamClosed
		emitter.SendError(geminiResponse.ErrorInfo)
		return
	}
	// Keep reading after a valid whole-response fact. The predicate supplied to
	// the reader accepts only the eventual physical EOF, so trailing usage and
	// provider extensions remain observable and transport timeouts stay errors.
	h.geminiResponseIsTerminal(&geminiResponse)
}

// 仅在观察流终态时读取候选数。ProtoJSON 的 int32 可带引号、小数点或指数。
func (r *NativeRequest) expectedCandidateCount() int {
	var raw map[string]json.RawMessage
	if json.Unmarshal(r.Raw, &raw) != nil {
		return 1
	}
	for _, configField := range []string{"generationConfig", "generation_config"} {
		var config map[string]json.RawMessage
		if json.Unmarshal(raw[configField], &config) != nil {
			continue
		}
		for _, countField := range []string{"candidateCount", "candidate_count"} {
			var number json.Number
			if json.Unmarshal(config[countField], &number) != nil {
				continue
			}
			if n, err := number.Float64(); err == nil && n > 0 && n <= math.MaxInt32 && n == math.Trunc(n) {
				return int(n)
			}
		}
	}
	return 1
}

// geminiResponseIsTerminal records a whole-response terminal fact separately
// from a candidate's finishReason. A prompt block is an explicit whole
// response outcome; otherwise every observed/requested candidate must finish
// before physical EOF is accepted.
func (h *nativeStreamHandler) geminiResponseIsTerminal(response *GeminiChatResponse) bool {
	if h == nil || response == nil {
		return false
	}
	if response.PromptFeedback.blocked() {
		h.terminalObserved = true
		return true
	}

	if h.observedCandidates == nil {
		h.observedCandidates = make(map[int64]struct{})
	}
	if h.finishedCandidates == nil {
		h.finishedCandidates = make(map[int64]struct{})
	}
	for _, candidate := range response.Candidates {
		h.observedCandidates[candidate.Index] = struct{}{}
		if candidate.FinishReason != nil && ConvertFinishReason(strings.TrimSpace(*candidate.FinishReason)) != "" {
			h.finishedCandidates[candidate.Index] = struct{}{}
		} else {
			delete(h.finishedCandidates, candidate.Index)
		}
	}
	if len(h.observedCandidates) == h.expectedCandidates && len(h.finishedCandidates) == h.expectedCandidates {
		h.terminalObserved = true
	} else if len(response.Candidates) > 0 {
		h.terminalObserved = false
	}
	return h.terminalObserved
}

func (h *nativeStreamHandler) protocolTerminalObserved() bool {
	if h == nil || !h.terminalObserved {
		return false
	}
	return h.framer == nil || h.framer.BufferedLen() == 0
}
