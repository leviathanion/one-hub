package openai

import (
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"one-api/common/config"
	"one-api/common/requestctx"
	"one-api/model"
)

func TestResponsesEffectiveInputResourceAuthorization(t *testing.T) {
	for _, tc := range []struct{ name, item string }{
		{"function file", `{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_file","file_id":"file_injected"}]}`},
		{"function image", `{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_image","file_id":"file_injected"}]}`},
		{"custom tool file", `{"type":"custom_tool_call_output","call_id":"call_1","output":[{"type":"input_file","file_id":"file_injected"}]}`},
		{"audio", `{"role":"user","content":[{"type":"input_audio","file_id":"file_injected"}]}`},
		{"video", `{"role":"user","content":[{"type":"input_video_reference","file_id":"file_injected"}]}`},
		{"screenshot", `{"type":"computer_call_output","output":{"type":"computer_screenshot","file_id":"file_injected"}}`},
		{"additional tool mask", `{"type":"additional_tools","tools":[{"type":"image_generation","input_image_mask":{"file_id":"file_injected"}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := ""
			custom := `{"overwrite":true,"input":[` + tc.item + `]}`
			provider := CreateOpenAIProvider(&model.Channel{
				Type: config.ChannelTypeOpenAI, Key: "test", Proxy: &proxy, CustomParameter: &custom,
			}, "https://api.openai.com")
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
			policy := &recordingMediaPolicy{err: errors.New("resource owner denied")}
			requestctx.SetResourceReferencePolicy(c, policy)
			provider.SetContext(c)
			raw := openAIResponsesRawRequestForTest(t, `{"model":"gpt-5","input":"hello"}`, "gpt-5", false, "")
			request, apiErr := provider.buildResponsesCreateRequest(raw, responsesRequestProjection(raw), false)
			if request != nil || apiErr == nil || apiErr.Code != "unsupported_resource_reference" {
				t.Fatalf("effective resource authorization skipped: request=%v err=%v", request, apiErr)
			}
			if len(policy.refs) != 1 || policy.refs[0] != "file:file_injected" {
				t.Fatalf("wrong semantic reference: %v", policy.refs)
			}
		})
	}
}
