package vertexai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"one-api/common/requester"
	"one-api/model"
	"one-api/providers/base"
	"one-api/types"

	"github.com/stretchr/testify/require"
)

func TestVertexGeminiChatRejectsUnresolvedToolResultBeforeCredentials(t *testing.T) {
	factory := VertexAIProviderFactory{}
	channel := &model.Channel{Key: "invalid credentials"}
	request := &types.ChatCompletionRequest{
		Model:    "gemini-2.5-pro",
		Messages: []types.ChatCompletionMessage{{Role: types.ChatMessageRoleTool, ToolCallID: "missing", Content: "42"}},
	}
	_, err := factory.AssessChatRequest(channel, request.Model, request)
	var capabilityErr *base.RequestCapabilityError
	require.ErrorAs(t, err, &capabilityErr)
	require.Equal(t, "messages", capabilityErr.Param)

	provider := factory.Create(channel).(*VertexAIProvider)
	_, apiErr := provider.getChatRequest(request)
	require.NotNil(t, apiErr)
	require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	require.Equal(t, capabilityErr.Message, apiErr.Message)
}

func TestVertexGeminiChatStreamRejectsUnterminatedFinishEvent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"candidates":[{"finishReason":"STOP"}]}`+"\n")
	}))
	t.Cleanup(server.Close)
	withGeminiUsageEvidenceVertexHTTPClient(t, server)
	provider := newGeminiUsageEvidenceVertexProvider(t, server)
	stream, apiErr := provider.CreateChatCompletionStream(&types.ChatCompletionRequest{
		Model: "gemini-2.5-pro", Stream: true,
		Messages: []types.ChatCompletionMessage{{Role: types.ChatMessageRoleUser, Content: "hello"}},
	})
	require.Nil(t, apiErr)
	require.ErrorIs(t, collectGeminiUsageEvidenceVertexStream(t, stream), requester.ErrStreamProtocolTerminalMissing)
}
