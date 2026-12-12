package gemini

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"one-api/common/requester"
	"one-api/providers/base"
	"one-api/types"

	"github.com/stretchr/testify/require"
)

func geminiChatFixture(t *testing.T, body string) *GeminiProvider {
	t.Helper()
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if strings.HasPrefix(body, "data:") {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(func() {
		server.Close()
		require.Equal(t, 1, calls)
	})
	withGeminiUsageEvidenceHTTPClient(t, server)
	return newGeminiUsageEvidenceGeminiChatProvider(t, server)
}

func geminiChatChunks(t *testing.T, req *types.ChatCompletionRequest, frames ...string) ([]types.ChatCompletionStreamChoice, *types.Usage, error) {
	t.Helper()
	return geminiChatWire(t, req, "data: "+strings.Join(frames, "\n\ndata: ")+"\n\n")
}

func geminiChatWire(t *testing.T, req *types.ChatCompletionRequest, wire string) ([]types.ChatCompletionStreamChoice, *types.Usage, error) {
	t.Helper()
	provider := geminiChatFixture(t, wire)
	req.Stream = true
	stream, apiErr := provider.CreateChatCompletionStream(req)
	require.Nil(t, apiErr)
	defer requester.CloseAndDrainStream(stream)
	data, errs := stream.Recv()
	var choices []types.ChatCompletionStreamChoice
	for raw := range data {
		var chunk types.ChatCompletionStreamResponse
		require.NoError(t, json.Unmarshal([]byte(raw), &chunk))
		require.Len(t, chunk.Choices, 1)
		choices = append(choices, chunk.Choices[0])
	}
	return choices, provider.GetUsage(), <-errs
}

func TestGeminiChatStreamAcceptsInitialBOM(t *testing.T) {
	req := newGeminiUsageEvidenceChatRequest(true)
	chunks, _, err := geminiChatWire(t, req, requester.SSEUTF8BOM+`data: {"candidates":[{"content":{"parts":[{"text":"hello"}]},"finishReason":"STOP"}]}`+"\n\n")
	require.ErrorIs(t, err, io.EOF)
	require.Len(t, chunks, 2)
	require.Equal(t, types.ChatMessageRoleAssistant, chunks[0].Delta.Role)
	require.Equal(t, "hello", chunks[0].Delta.Content)
	require.Empty(t, chunks[1].Delta.Role)
	_, _, err = geminiChatWire(t, req, requester.SSEUTF8BOM+`data: {"error":{"code":429,"message":"busy","status":"RESOURCE_EXHAUSTED"}}`+"\n\n")
	var apiErr *types.OpenAIErrorWithStatusCode
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, 429, apiErr.Code)
}

func TestGeminiChatStreamEmptyCompletionIncludesAssistantRole(t *testing.T) {
	chunks, usage, err := geminiChatChunks(t, newGeminiUsageEvidenceChatRequest(true),
		geminiUsageEvidenceGeminiCandidate, geminiUsageEvidenceGeminiUsage)
	require.ErrorIs(t, err, io.EOF)
	require.Len(t, chunks, 1)
	require.Equal(t, "length", chunks[0].FinishReason)
	delta, err := json.Marshal(chunks[0].Delta)
	require.NoError(t, err)
	require.JSONEq(t, `{"role":"assistant"}`, string(delta))
	assertGeminiUsageEvidenceUsage(t, usage)
}

func TestGeminiChatStreamRequiresCompleteSSEEvents(t *testing.T) {
	req := newGeminiUsageEvidenceChatRequest(true)
	const stop = `data: {"candidates":[{"finishReason":"STOP"}]}`
	chunks, _, err := geminiChatWire(t, req, stop+"\n")
	require.ErrorIs(t, err, requester.ErrStreamProtocolTerminalMissing)
	require.Empty(t, chunks)
	_, _, err = geminiChatWire(t, req, stop+"\n\ndata: "+geminiUsageEvidenceGeminiUsage+"\n")
	require.ErrorIs(t, err, requester.ErrStreamProtocolTerminalMissing)
	chunks, _, err = geminiChatWire(t, req, "data: {\r\ndata: \"candidates\":[{\"finishReason\":\"STOP\"}]}\r\n\r\n")
	require.ErrorIs(t, err, io.EOF)
	require.Len(t, chunks, 1)
	require.Equal(t, "stop", chunks[0].FinishReason)
}

func TestGeminiChatStreamAllowsOnlyCommentsAfterLastCompleteEvent(t *testing.T) {
	const wire = `data: {"candidates":[{"finishReason":"STOP"}]}` + "\n\ndata: " + geminiUsageEvidenceGeminiUsage + "\n\n"
	for _, test := range []struct {
		tail string
		want error
	}{
		{": ping\n", io.EOF},
		{": ping\r", io.EOF},
		{": ping\r\n: pong\n", io.EOF},
		{": ping\ndata: {\n", requester.ErrStreamProtocolTerminalMissing},
		{"data: {}\r: ping\r", requester.ErrStreamProtocolTerminalMissing},
	} {
		t.Run(strconv.Quote(test.tail), func(t *testing.T) {
			chunks, usage, err := geminiChatWire(t, newGeminiUsageEvidenceChatRequest(true), wire+test.tail)
			require.ErrorIs(t, err, test.want)
			require.Len(t, chunks, 1)
			require.Equal(t, "stop", chunks[0].FinishReason)
			assertGeminiUsageEvidenceUsage(t, usage)
		})
	}
}

func TestGeminiChatUnaryRequiresFinishReason(t *testing.T) {
	for name, candidates := range map[string]string{
		"missing":     `{"content":{"parts":[{"text":"partial"}]}}`,
		"unspecified": `{"finishReason":"FINISH_REASON_UNSPECIFIED","content":{"parts":[{"text":"partial"}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"candidates":[` + candidates + `],` + strings.TrimPrefix(geminiUsageEvidenceGeminiUsage, "{")
			provider := geminiChatFixture(t, body)
			response, apiErr := provider.CreateChatCompletion(newGeminiUsageEvidenceChatRequest(false))
			require.Nil(t, response)
			require.NotNil(t, apiErr)
			require.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
			require.Equal(t, "invalid_provider_response", apiErr.Code)
			require.True(t, apiErr.UpstreamAccepted)
			assertGeminiUsageEvidenceUsage(t, provider.GetUsage())
		})
	}
}

func TestGeminiChatPartsPreserveTextReasoningAndToolOrder(t *testing.T) {
	const frame = `{"candidates":[{"content":{"parts":[{"text":"{\"a\":"},{"thought":true,"text":"th"},{"text":" 1}"},{"thought":true,"text":"ink"},{"text":"\n"},{"functionCall":{"id":"call_a","name":"first","args":{"x":1}}},{"text":"after"},{"functionCall":{"name":"second"}}]},"finishReason":"STOP"}]}`
	req := newGeminiUsageEvidenceChatRequest(false)
	response, apiErr := geminiChatFixture(t, frame).CreateChatCompletion(req)
	require.Nil(t, apiErr)
	choice := response.Choices[0]
	require.Equal(t, "{\"a\": 1}\nafter", choice.Message.Content)
	require.Equal(t, "think", choice.Message.ReasoningContent)
	require.Len(t, choice.Message.ToolCalls, 2)
	require.Equal(t, `{"x":1}`, choice.Message.ToolCalls[0].Function.Arguments)
	require.Equal(t, "{}", choice.Message.ToolCalls[1].Function.Arguments)
	require.Equal(t, "tool_calls", choice.FinishReason)

	chunks, usage, err := geminiChatChunks(t, req, frame, `{"candidates":[{"finishReason":"STOP"}]}`, geminiUsageEvidenceGeminiUsage)
	require.ErrorIs(t, err, io.EOF)
	assertGeminiUsageEvidenceUsage(t, usage)
	require.Len(t, chunks, 11)
	for _, chunk := range chunks[:10] {
		require.Nil(t, chunk.FinishReason)
	}
	require.Equal(t, `{"a":`, chunks[0].Delta.Content)
	require.Equal(t, "th", chunks[1].Delta.ReasoningContent)
	require.Equal(t, " 1}", chunks[2].Delta.Content)
	require.Equal(t, "ink", chunks[3].Delta.ReasoningContent)
	require.Equal(t, "\n", chunks[4].Delta.Content)
	require.Equal(t, "after", chunks[7].Delta.Content)
	for index, pos := range []int{5, 8} {
		start, args := chunks[pos].Delta.ToolCalls[0], chunks[pos+1].Delta.ToolCalls[0]
		require.Equal(t, index, start.Index)
		require.Equal(t, index, args.Index)
		require.NotEmpty(t, start.Id)
		require.Equal(t, choice.Message.ToolCalls[index].Function.Name, start.Function.Name)
		require.Empty(t, start.Function.Arguments)
		require.Equal(t, choice.Message.ToolCalls[index].Function.Arguments, args.Function.Arguments)
	}
	require.Equal(t, "call_a", chunks[5].Delta.ToolCalls[0].Id)
	require.NotEqual(t, "call_a", chunks[8].Delta.ToolCalls[0].Id)
	require.Equal(t, "tool_calls", chunks[10].FinishReason)
	require.Empty(t, chunks[10].Delta.ToolCalls)
}

const geminiToolFrame = `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"f","args":{}}}]}}]}`

func TestGeminiChatStreamKeepsToolIndicesAcrossFrames(t *testing.T) {
	chunks, _, err := geminiChatChunks(t, newGeminiUsageEvidenceChatRequest(true), geminiToolFrame,
		`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"f","args":{"n":2}}}]}}]}`,
		`{"candidates":[{"finishReason":"STOP"}]}`)
	require.ErrorIs(t, err, io.EOF)
	require.Len(t, chunks, 5)
	require.Equal(t, types.ChatMessageRoleAssistant, chunks[0].Delta.Role)
	first, second := chunks[0].Delta.ToolCalls[0], chunks[2].Delta.ToolCalls[0]
	require.NotEqual(t, first.Id, second.Id)
	require.Zero(t, first.Index)
	require.Equal(t, 1, second.Index)
	require.Equal(t, `{"n":2}`, chunks[3].Delta.ToolCalls[0].Function.Arguments)
	require.Equal(t, "tool_calls", chunks[4].FinishReason)
	require.Empty(t, chunks[4].Delta.Role)
}

func TestGeminiChatToolsTakePriorityOverEmptyFunctions(t *testing.T) {
	const body = `{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hello"}],"functions":[],"tools":[{"type":"function","function":{"name":"f"}}]}`
	const frame = `{"candidates":[{"content":{"parts":[{"functionCall":{"id":"a","name":"f"}},{"functionCall":{"id":"b","name":"f"}}]},"finishReason":"STOP"}]}`
	var req types.ChatCompletionRequest
	require.NoError(t, json.Unmarshal([]byte(body), &req))
	upstream, apiErr := ConvertFromChatOpenai(&req)
	require.Nil(t, apiErr)
	require.Len(t, upstream.Tools, 1)
	require.Len(t, upstream.Tools[0].FunctionDeclarations, 1)
	require.Equal(t, "f", upstream.Tools[0].FunctionDeclarations[0].Name)

	response, apiErr := geminiChatFixture(t, frame).CreateChatCompletion(&req)
	require.Nil(t, apiErr)
	choice := response.Choices[0]
	require.Equal(t, "tool_calls", choice.FinishReason)
	require.Len(t, choice.Message.ToolCalls, 2)
	require.Nil(t, choice.Message.FunctionCall)

	chunks, _, err := geminiChatChunks(t, &req, frame)
	require.ErrorIs(t, err, io.EOF)
	require.Len(t, chunks, 5)
	require.Equal(t, "a", chunks[0].Delta.ToolCalls[0].Id)
	require.Equal(t, "b", chunks[2].Delta.ToolCalls[0].Id)
	require.Equal(t, "tool_calls", chunks[4].FinishReason)
}

func TestGeminiChatLegacyFunctionRespectsProviderFinishReason(t *testing.T) {
	for reason, want := range map[string]string{"STOP": "function_call", "MAX_TOKENS": "length", "SAFETY": "content_filter"} {
		t.Run(reason, func(t *testing.T) {
			req := newGeminiUsageEvidenceChatRequest(false)
			req.Functions = []*types.ChatCompletionFunction{{Name: "f"}}
			frame := `{"candidates":[{"finishReason":"` + reason + `","content":{"parts":[{"functionCall":{"name":"f"}}]}}]}`
			response, apiErr := geminiChatFixture(t, frame).CreateChatCompletion(req)
			require.Nil(t, apiErr)
			require.Equal(t, want, response.Choices[0].FinishReason)
			require.Equal(t, "f", response.Choices[0].Message.FunctionCall.Name)
			require.Equal(t, "{}", response.Choices[0].Message.FunctionCall.Arguments)
			chunks, _, err := geminiChatChunks(t, req, frame)
			require.ErrorIs(t, err, io.EOF)
			require.Len(t, chunks, 3)
			require.Equal(t, "f", chunks[0].Delta.FunctionCall.Name)
			require.Equal(t, "{}", chunks[1].Delta.FunctionCall.Arguments)
			require.Equal(t, want, chunks[2].FinishReason)
		})
	}
}

func TestGeminiChatToolResultsKeepCallIDs(t *testing.T) {
	var req types.ChatCompletionRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"gemini-2.5-pro","messages":[
		{"role":"assistant","tool_calls":[{"type":"function","id":"a","function":{"name":"f","arguments":{"future":[9007199254740993,{"n":1.0}]}}},{"type":"function","id":"b","function":{"name":"g","arguments":""}}]},
		{"role":"tool","tool_call_id":"b","content":"second"},
		{"role":"tool","tool_call_id":"a","content":"first"}]}`), &req))
	require.NoError(t, ValidateNativeChatRequest(req.Model, &req, "Gemini"))
	converted, apiErr := ConvertFromChatOpenai(&req)
	require.Nil(t, apiErr)
	require.Len(t, converted.Contents, 2)
	require.Equal(t, `{"future":[9007199254740993,{"n":1.0}]}`, string(converted.Contents[0].Parts[0].FunctionCall.Args))
	require.Equal(t, "{}", string(converted.Contents[0].Parts[1].FunctionCall.Args))
	for i, id := range []string{`"a"`, `"b"`} {
		require.Equal(t, id, string(converted.Contents[0].Parts[i].FunctionCall.ID))
		result := converted.Contents[1].Parts[1-i].FunctionResponse
		require.Equal(t, id, string(result.ID))
		require.Equal(t, req.Messages[0].ToolCalls[i].Function.Name, result.Name)
	}
}

func TestGeminiChatLegacyFunctionHistoryUsesNamesWithoutIDs(t *testing.T) {
	var req types.ChatCompletionRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"gemini-2.5-pro","messages":[
		{"role":"assistant","function_call":{"name":"f","arguments":"{\"n\":1}"}},
		{"role":"function","name":"f","content":"result"}]}`), &req))
	require.NoError(t, ValidateNativeChatRequest(req.Model, &req, "Gemini"))
	converted, apiErr := ConvertFromChatOpenai(&req)
	require.Nil(t, apiErr)
	call := converted.Contents[0].Parts[0].FunctionCall
	require.Empty(t, call.ID)
	require.Equal(t, `{"n":1}`, string(call.Args))
	result := converted.Contents[1].Parts[0].FunctionResponse
	require.Equal(t, "f", result.Name)
	require.Empty(t, result.ID)
}

func TestGeminiChatRejectsUnrepresentableToolHistory(t *testing.T) {
	for name, message := range map[string]string{
		"unknown call": `{"role":"tool","tool_call_id":"missing","content":"42"}`,
		"array":        `{"role":"assistant","tool_calls":[{"type":"function","id":"a","function":{"name":"f","arguments":"[11]"}}]}`,
		"invalid JSON": `{"role":"assistant","function_call":{"name":"f","arguments":"{broken}"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var req types.ChatCompletionRequest
			require.NoError(t, json.Unmarshal([]byte(`{"model":"gemini-2.5-pro","messages":[`+message+`]}`), &req))
			var capabilityErr *base.RequestCapabilityError
			require.ErrorAs(t, ValidateNativeChatRequest(req.Model, &req, "Gemini"), &capabilityErr)
			require.Equal(t, "messages", capabilityErr.Param)
			_, apiErr := ConvertFromChatOpenai(&req)
			require.NotNil(t, apiErr)
			require.Equal(t, capabilityErr.Message, apiErr.Message)
			require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
			require.False(t, apiErr.UpstreamAccepted)
		})
	}
}

func TestGeminiChatLegacyMultipleCallsFailWithoutReplay(t *testing.T) {
	req := newGeminiUsageEvidenceChatRequest(false)
	req.Functions = []*types.ChatCompletionFunction{{Name: "f"}}
	const frame = `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"f"}},{"functionCall":{"name":"f"}}]},"finishReason":"STOP"}]}`
	response, apiErr := geminiChatFixture(t, frame).CreateChatCompletion(req)
	require.Nil(t, response)
	require.True(t, apiErr.UpstreamAccepted)
	require.Equal(t, "invalid_provider_response", apiErr.Code)
	withUsage := strings.TrimSuffix(frame, "}") + "," + strings.TrimPrefix(geminiUsageEvidenceGeminiUsage, "{")
	chunks, usage, err := geminiChatChunks(t, req, withUsage)
	require.ErrorAs(t, err, &apiErr)
	require.Empty(t, chunks)
	assertGeminiUsageEvidenceUsage(t, usage)
	chunks, usage, err = geminiChatChunks(t, req, geminiToolFrame, geminiUsageEvidenceGeminiUsage, geminiToolFrame, `{"candidates":[{"finishReason":"STOP"}]}`)
	require.ErrorAs(t, err, &apiErr)
	assertGeminiUsageEvidenceUsage(t, usage)
	require.True(t, apiErr.UpstreamAccepted)
	require.Len(t, chunks, 2)
	require.Nil(t, chunks[1].FinishReason)
}

func TestGeminiChatStreamNeedsRealTerminalAndPreservesUpstreamErrors(t *testing.T) {
	req := newGeminiUsageEvidenceChatRequest(true)
	chunks, usage, err := geminiChatChunks(t, req, geminiToolFrame, `{"candidates":[{"finishReason":"FINISH_REASON_UNSPECIFIED"}]}`, geminiUsageEvidenceGeminiUsage)
	require.ErrorIs(t, err, requester.ErrStreamProtocolTerminalMissing)
	require.Len(t, chunks, 2)
	assertGeminiUsageEvidenceUsage(t, usage)
	chunks, _, err = geminiChatChunks(t, req, geminiToolFrame, `{"error":{"code":429,"message":"i056-key exhausted","status":"RESOURCE_EXHAUSTED"}}`, `{"candidates":[{"finishReason":"STOP"}]}`)
	var apiErr *types.OpenAIErrorWithStatusCode
	require.ErrorAs(t, err, &apiErr)
	require.True(t, apiErr.UpstreamAccepted)
	require.Equal(t, 429, apiErr.Code)
	require.Equal(t, "xxxxx exhausted", apiErr.Message)
	require.Len(t, chunks, 2)
	chunks, _, err = geminiChatChunks(t, req, `{"promptFeedback":{"blockReason":"BLOCK_REASON_UNSPECIFIED"}}`, `{"candidates":[{"finishReason":"STOP"}]}`)
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, "stop", chunks[0].FinishReason)
	chunks, _, err = geminiChatChunks(t, req, `{"promptFeedback":{"blockReason":"SAFETY"}}`)
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, "content_filter", chunks[0].FinishReason)
	require.Equal(t, types.ChatMessageRoleAssistant, chunks[0].Delta.Role)
}
