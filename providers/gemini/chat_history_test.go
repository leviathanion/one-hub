package gemini_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"one-api/common/config"
	"one-api/model"
	"one-api/providers"
	"one-api/providers/base"
	"one-api/providers/gemini"
	"one-api/types"

	"github.com/stretchr/testify/require"
)

func TestGeminiResponsesHistoryPreservesInstructionsAndToolOutput(t *testing.T) {
	var input types.OpenAIResponsesRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"gemini-2.5-pro","instructions":"first","input":[
		{"role":"developer","content":[{"type":"input_text","text":"retain "},{"type":"input_text","text":"this policy"}]},
		{"role":"user","content":"ask"},
		{"type":"function_call","name":"search","call_id":"c1","arguments":"{}"},
		{"type":"function_call_output","call_id":"c1","output":[{"type":"input_text","text":"answer "},{"type":"input_text","text":"42"}]}
	]}`), &input))
	request, err := input.ToChatCompletionRequest()
	require.NoError(t, err)
	upstream, apiErr := gemini.ConvertFromChatOpenai(request)
	require.Nil(t, apiErr)
	require.Equal(t, &gemini.GeminiChatContent{Parts: []gemini.GeminiPart{{Text: "first\nretain this policy"}}}, upstream.SystemInstruction)
	require.Len(t, upstream.Contents, 3)
	result := upstream.Contents[2].Parts[0].FunctionResponse
	require.Equal(t, `"c1"`, string(result.ID))
	require.Equal(t, gemini.GeminiFunctionResponseContent{Name: "search", Content: "answer 42"}, result.Response)
}

func TestGeminiChatPreservesAssistantImageOrderWithToolCalls(t *testing.T) {
	const body = `{"model":"gemini-2.5-pro","messages":[
		{"role":"assistant","content":"before![one-hub-gemini-image](image upload err)after","image":[{"data":"` + imageHistoryImageData + `"}],
		 "tool_calls":[{"type":"function","id":"c1","function":{"name":"search","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"result "},{"type":"text","text":"1"}]}
	]}`
	for name, kind := range map[string]int{"Gemini": config.ChannelTypeGemini, "Vertex": config.ChannelTypeVertexAI} {
		t.Run(name, func(t *testing.T) {
			var request types.ChatCompletionRequest
			require.NoError(t, json.Unmarshal([]byte(body), &request))
			channel := &model.Channel{Type: kind, Proxy: new("")}
			_, err := providers.AssessChatRequest(channel, request.Model, &request, nil)
			require.NoError(t, err)
			fetcher := &imageHistoryNoFetch{}
			require.NoError(t, providers.PrepareChatRemoteMedia(providers.GetProvider(channel, nil), &request, fetcher))
			require.Zero(t, fetcher.calls.Load())
			upstream, apiErr := gemini.ConvertFromChatOpenai(&request)
			require.Nil(t, apiErr)
			require.True(t, upstream.UsesInputImages())
			wire, err := json.Marshal(upstream.Contents)
			require.NoError(t, err)
			require.JSONEq(t, `[
				{"role":"model","parts":[{"text":"before"},{"inlineData":{"mimeType":"image/png","data":"`+imageHistoryImageData+`"}},{"text":"after"},{"functionCall":{"id":"c1","name":"search","args":{}}}]},
				{"role":"function","parts":[{"functionResponse":{"id":"c1","name":"search","response":{"name":"search","content":"result 1"}}}]}
			]`, string(wire))
		})
	}
}

func TestGeminiChatRejectsImagesInTextOnlyHistoryBeforeMediaPreparation(t *testing.T) {
	for _, role := range []string{"tool", "function", "developer", "system"} {
		t.Run(role, func(t *testing.T) {
			request := &types.ChatCompletionRequest{
				Model: "gemini-2.5-pro",
				Messages: []types.ChatCompletionMessage{{
					Role: role, Name: new("search"),
					Content: []types.ChatMessagePart{
						{Type: types.ContentTypeText, Text: "result"},
						{Type: types.ContentTypeImageURL, ImageURL: &types.ChatMessageImageURL{URL: "https://example.com/image.png"}},
					},
				}},
			}
			_, apiErr := gemini.ConvertFromChatOpenai(request)
			require.NotNil(t, apiErr)
			require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
			require.False(t, apiErr.UpstreamAccepted)
			for _, kind := range []int{config.ChannelTypeGemini, config.ChannelTypeVertexAI} {
				_, err := providers.AssessChatRequest(&model.Channel{Type: kind}, request.Model, request, nil)
				var capabilityErr *base.RequestCapabilityError
				require.ErrorAs(t, err, &capabilityErr)
				require.Equal(t, "messages", capabilityErr.Param)
				require.Equal(t, capabilityErr.Message, apiErr.Message)
			}
		})
	}
}
