package gemini

import (
	"encoding/json"
	"net/http"
	"testing"

	"one-api/providers/base"
	"one-api/types"

	"github.com/stretchr/testify/require"
)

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
