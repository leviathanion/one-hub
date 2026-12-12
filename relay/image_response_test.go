package relay

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"one-api/common"
	"one-api/common/config"
	"one-api/common/requester"
	"one-api/model"
	"one-api/providers/openai"
	"one-api/types"
)

func TestImageEditBindsAndAuthorizesByMediaType(t *testing.T) {
	setupRelayTestDB(t, &model.ResourceOwner{})
	seedRequestResource(t, "file", "file_a", 1, 7)
	raw := []byte(` {"model":"gpt-image-1","prompt":"draw","stream":true,"images":[{"file_id":"file_a"},"future"],"future":1e999} `)
	form, contentType := imageStreamCapabilityMultipartBody(t, "true", "gpt-image-1")
	for _, tc := range []struct {
		name, contentType string
		body              []byte
		channel, files    int
	}{
		{"json", "application/json", raw, 7, 0},
		{"mixed case json", "Application/JSON", raw, 7, 0},
		{"json with parameters", "Application/JSON; Charset=UTF-8", raw, 7, 0},
		{"multipart", contentType, form, 0, 1},
		{"mixed case multipart", strings.Replace(contentType, "multipart/form-data", "Multipart/Form-Data", 1), form, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := resourceRequestContext(tc.body, 1)
			ctx.Request.URL.Path = "/v1/images/edits"
			ctx.Request.URL.RawQuery = "model=query"
			ctx.Request.Header.Set("Content-Type", tc.contentType)
			r := NewRelayImageEdits(ctx)
			if err := r.setRequest(); err != nil {
				t.Fatal(err)
			}
			if r.getOriginalModel() != "gpt-image-1" || r.request.Prompt != "draw" || !r.IsStream() || len(r.request.Images) != tc.files {
				t.Fatalf("编辑请求绑定错误，模型 %q，请求 %+v，流式 %v", r.getOriginalModel(), r.request, r.IsStream())
			}
			if got := ctx.GetInt("specific_channel_id"); got != tc.channel {
				t.Fatalf("文件归属渠道 %d，预期 %d", got, tc.channel)
			}
			body, ok := common.GetCanonicalRequestBody(ctx)
			if !ok || !bytes.Equal(body, tc.body) || ctx.Request.Header.Get("Content-Type") != tc.contentType {
				t.Fatal("绑定时改写了请求体或 Content-Type")
			}
		})
	}
}

func TestNativeImageSSEPreservesWireAndSettlesOnce(t *testing.T) {
	for _, edit := range []bool{false, true} {
		t.Run(fmt.Sprintf("edit=%t", edit), func(t *testing.T) {
			event := "image_generation"
			path := "/v1/images/generations"
			contentType := "application/json"
			if edit {
				event = "image_edit"
				path = "/v1/images/edits"
				contentType = "Application/JSON; Charset=UTF-8"
			}
			raw := ` {"model":"` + imageStreamCapabilityImageModel + `","prompt":"draw","stream":true,"future":{"n":1e999}} `
			done := fmt.Sprintf("event: %s.completed\ndata: {\"type\":\"%s.completed\",\"b64_json\":\"final\"}\n\n", event, event)
			wire := fmt.Sprintf(": comment\r\nid: 1\r\nretry: 20\r\nevent: %s.partial_image\r\ndata: {\"type\":\"%s.partial_image\",\"b64_json\":\"preview\"}\r\n\r\n", event, event) + done + done + "event: extension\ndata: {\"future\":true}\n\n"
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != raw || r.Header.Get("Content-Type") != contentType {
					t.Errorf("上游请求发生变化，Content-Type %q，正文 %q，读取错误 %v", r.Header.Get("Content-Type"), body, err)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, wire)
			}))
			defer server.Close()
			old := requester.HTTPClient
			requester.HTTPClient = server.Client()
			defer func() { requester.HTTPClient = old }()
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(raw))
			ctx.Request.Header.Set("Content-Type", contentType)
			if _, err := common.CacheRequestBody(ctx); err != nil {
				t.Fatal(err)
			}
			proxy := ""
			baseURL := server.URL
			p := openai.CreateOpenAIProvider(&model.Channel{Type: config.ChannelTypeOpenAI, Key: "test", Proxy: &proxy, BaseURL: &baseURL}, server.URL)
			p.SetContext(ctx)
			p.SetUsage(&types.Usage{})
			var apiErr *types.OpenAIErrorWithStatusCode
			var doneWork bool
			if edit {
				r := NewRelayImageEdits(ctx)
				if err := r.setRequest(); err != nil {
					t.Fatal(err)
				}
				r.provider = p
				r.modelName = r.getOriginalModel()
				apiErr, doneWork = r.send()
			} else {
				r := NewRelayImageGenerations(ctx)
				if err := r.setRequest(); err != nil {
					t.Fatal(err)
				}
				r.provider = p
				r.modelName = imageStreamCapabilityImageModel
				apiErr, doneWork = r.send()
			}
			if apiErr != nil || !doneWork || calls != 1 {
				t.Fatalf("err=%+v done=%t calls=%d", apiErr, doneWork, calls)
			}
			if recorder.Body.String() != wire {
				t.Fatalf("SSE changed: %q", recorder.Body.String())
			}
			if p.GetUsage().ProviderOperationUnits == nil || *p.GetUsage().ProviderOperationUnits != 1 {
				t.Fatalf("partial or duplicate usage: %+v", p.GetUsage())
			}
			imageStreamCapabilitySettleImageUsage(t, p.GetUsage(), 1)
		})
	}
}

func TestNativeImageServerFailureIsNotReplayable(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"error":{"message":"work may already have run","type":"server_error"}}`)
	}))
	defer server.Close()
	old := requester.HTTPClient
	requester.HTTPClient = server.Client()
	defer func() { requester.HTTPClient = old }()
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"image","stream":true}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	proxy := ""
	baseURL := server.URL
	p := openai.CreateOpenAIProvider(&model.Channel{Type: config.ChannelTypeOpenAI, Key: "test", Proxy: &proxy, BaseURL: &baseURL}, server.URL)
	p.SetContext(ctx)
	p.SetUsage(&types.Usage{})
	r := NewRelayImageGenerations(ctx)
	if err := r.setRequest(); err != nil {
		t.Fatal(err)
	}
	r.provider = p
	r.modelName = "image"
	apiErr, done := r.send()
	if apiErr == nil || !apiErr.UpstreamAmbiguous || !done || calls != 1 {
		t.Fatalf("ambiguous generation can retry: err=%+v done=%t calls=%d", apiErr, done, calls)
	}
}
