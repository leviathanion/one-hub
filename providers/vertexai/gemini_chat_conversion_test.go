package vertexai

import (
	"net/http"
	"testing"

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
