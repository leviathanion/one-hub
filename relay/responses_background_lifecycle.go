package relay

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"one-api/common"
	"one-api/common/logger"
	"one-api/common/providerresponse"
	"one-api/common/requestctx"
	commonresponses "one-api/common/responses"
	"one-api/model"
	"one-api/types"
)

func storedBackgroundSink(c *gin.Context, owner *model.ResponseOwner) *backgroundObservationSink {
	if owner == nil || owner.TaskOwnerID == nil {
		return nil
	}
	sink := newBackgroundObservationSink(c.Request.Context(), *owner.TaskOwnerID)
	c.Set(responsesBackgroundObserverDoneContextKey, sink.done)
	return sink
}

func observeStoredBackground(sink *backgroundObservationSink, owner *model.ResponseOwner, raw []byte) {
	if sink == nil || owner == nil {
		return
	}
	var response types.OpenAIResponsesResponses
	if response.DecodeCapturedProviderJSON(raw) != nil || response.ID != owner.ResponseID {
		return
	}
	usage := &types.Usage{}
	commonresponses.ObserveStoredResponsesUsage(&response, usage)
	sink.Submit(&response, usage)
}

type storedBackgroundStream struct {
	tracker commonresponses.StreamUsageTracker
	usage   types.Usage
}

// 终态已提交或跟踪超限时停止观察，原始事件仍继续交付。
func (s *storedBackgroundStream) observe(sink *backgroundObservationSink, ownerID, event string) (stop bool) {
	payload, ok := commonresponses.SSEDataPayload(event)
	if !ok {
		return false
	}
	observed, ok := commonresponses.ParseStoredStreamUsageEvent([]byte(payload), ownerID)
	if !ok {
		return false
	}
	if err := s.tracker.Observe(&s.usage, observed); err != nil {
		return true
	}
	if !commonresponses.IsResponseLifecycleEvent(observed.Type) {
		return false
	}
	if commonresponses.IsTerminalEventType(observed.Type) {
		sink.Submit(observed.Response, &s.usage)
		return true
	}
	// 恢复可能从 in_progress 开始；保留已确认的快照与声明，但不授权中间汇总。
	snapshot := &types.Usage{}
	commonresponses.ObserveStoredResponsesUsage(observed.Response, snapshot)
	snapshot.ResponsesSearch = s.usage.ResponsesSearch
	sink.Submit(&types.OpenAIResponsesResponses{ID: ownerID}, snapshot)
	return false
}

// Retrieval/cancel already have an owner. Billing observation must not delay
// their raw body or create another generation billing owner.
func responseStoredLifecycleClient(c *gin.Context, response *http.Response, owner *model.ResponseOwner, policy providerresponse.Policy) *types.OpenAIErrorWithStatusCode {
	sink := storedBackgroundSink(c, owner)
	defer sink.Close()
	if strings.HasPrefix(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream") {
		return responseStoredLifecycleStream(c, response, owner, policy, sink)
	}
	if sink == nil || response.StatusCode < 200 || response.StatusCode >= 300 {
		return responseMultipart(c, response, policy)
	}
	capture := &boundedBackgroundCapture{}
	response.Body = &backgroundObservedBody{Reader: io.TeeReader(response.Body, capture), Closer: response.Body}
	apiErr := responseMultipart(c, response, policy)
	if apiErr == nil && !capture.overflow {
		observeStoredBackground(sink, owner, capture.Bytes())
	}
	return apiErr
}

type backgroundObservedBody struct {
	io.Reader
	io.Closer
}
type boundedBackgroundCapture struct {
	bytes.Buffer
	overflow bool
}

func (capture *boundedBackgroundCapture) Write(p []byte) (int, error) {
	if !capture.overflow {
		if len(p) > backgroundPollBodyLimit-capture.Len() {
			capture.overflow = true
			capture.Reset()
		} else {
			_, _ = capture.Buffer.Write(p)
		}
	}
	return len(p), nil
}

func responseStoredLifecycleStream(c *gin.Context, response *http.Response, owner *model.ResponseOwner, policy providerresponse.Policy, sink *backgroundObservationSink) *types.OpenAIErrorWithStatusCode {
	defer response.Body.Close()
	ioOwner, err := newResponsesHTTPIO(c)
	if err != nil {
		return common.ErrorWrapperLocal(err, "response_write_deadline_unsupported", http.StatusInternalServerError)
	}
	defer ioOwner.Close()
	stop := context.AfterFunc(ioOwner.ctx, func() { _ = response.Body.Close() })
	defer stop()
	headers := providerresponse.Filter(response.Header, policy)
	// 后续错误事件可能脱敏改写正文，提交响应头前就要移除原始正文的元数据。
	providerresponse.StripRewrittenBodyHeaders(headers)
	for key, values := range headers {
		c.Writer.Header()[key] = append([]string(nil), values...)
	}
	c.Writer.WriteHeader(response.StatusCode)
	framer := commonresponses.NewSSEChunkFramer(responsesStreamMaxEventBytes)
	credentials := requestctx.ProviderCredentials(c)
	var stream storedBackgroundStream
	firstEvent := true
	write := func(bom, event string) error {
		return ioOwner.WriteEvent(bom + redactProviderSSEEvent(event, credentials...))
	}
	deliver := func(event string) (bool, error) {
		bom, event := splitSSEStart(c, event, firstEvent)
		firstEvent = false
		if err := write(bom, event); err != nil {
			return true, err
		}
		if sink != nil && response.StatusCode >= 200 && response.StatusCode < 300 {
			if stream.observe(sink, owner.ResponseID, event) {
				sink = nil
			}
		}
		return false, nil
	}
	buffer := make([]byte, 32<<10)
	for {
		n, readErr := response.Body.Read(buffer)
		if n > 0 {
			if _, err := framer.PushChunk(string(buffer[:n]), deliver); err != nil {
				logger.LogError(c.Request.Context(), "stored response stream delivery failed: "+err.Error())
				panic(http.ErrAbortHandler)
			}
		}
		if readErr != nil {
			// Read 可以同时返回数据和错误。未分帧的尾部只交付，不参与计费。
			if pending := framer.TakePending(); pending != "" {
				if err := write(splitSSEStart(c, pending, firstEvent)); err != nil {
					panic(http.ErrAbortHandler)
				}
			}
			if readErr != io.EOF {
				logger.LogError(c.Request.Context(), "stored response stream read failed: "+readErr.Error())
				panic(http.ErrAbortHandler)
			}
			// 恢复流可能在搜索 done 后结束，已确认的调用留给同一任务后续结算。
			if sink != nil && len(stream.usage.ExtraBilling) > 0 {
				sink.Submit(&types.OpenAIResponsesResponses{ID: owner.ResponseID}, &stream.usage)
			}
			return nil
		}
	}
}
