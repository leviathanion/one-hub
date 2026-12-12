package relay

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"one-api/common"
	"one-api/model"
)

func TestMediaReferencesDeniedBeforeChannelSelection(t *testing.T) {
	for _, tc := range []struct {
		name, raw      string
		speech, denied bool
	}{
		{"chat custom voice", `{"model":"gpt-4o","messages":[],"audio":{"voice":{"id":"voice_other"}}}`, false, true},
		{"chat historical audio", `{"model":"gpt-4o","messages":[{"role":"assistant","audio":{"id":"audio_other"}}]}`, false, true},
		{"chat builtin voice", `{"model":"gpt-4o","messages":[],"audio":{"voice":"alloy"}}`, false, false},
		{"chat future union", `{"model":"gpt-4o","messages":[],"audio":{"voice":{"future":"union"}}}`, false, false},
		{"speech custom voice", `{"model":"tts-1","input":"hello","voice":{"id":"voice_other"}}`, true, true},
		{"speech custom voice after extension", `{"model":"tts-1","input":"hello","future":1e999,"voice":{"id":"voice_other"}}`, true, true},
		{"speech builtin voice", `{"model":"tts-1","input":"hello","voice":"alloy"}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.raw))
			c.Request.Header.Set("Content-Type", "application/json")
			var err error
			if tc.speech {
				err = NewRelaySpeech(c).setRequest()
			} else {
				err = NewRelayChat(c).setRequest()
			}
			if (err != nil) != tc.denied {
				t.Fatalf("err=%v denied=%v", err, tc.denied)
			}
			if tc.denied && c.GetInt("channel_id") != 0 {
				t.Fatal("selected channel before resource authorization")
			}
		})
	}
}

func TestChatResourceAuthorizationRunsOncePerDecodedBody(t *testing.T) {
	db := setupRelayTestDB(t, &model.ResourceOwner{})
	seedRequestResource(t, "chat_audio", "audio_a", 1, 7)
	queries := 0
	if err := db.Callback().Query().Before("gorm:query").Register("test:count_resource_lookups", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*model.ResourceOwner); ok {
			queries++
		}
	}); err != nil {
		t.Fatal(err)
	}
	c := resourceRequestContext([]byte(`{"model":"gpt-4o","messages":[{"role":"assistant","audio":{"id":"audio_a"}}]}`), 1)
	r := NewRelayChat(c)
	if err := r.setRequest(); err != nil {
		t.Fatal(err)
	}
	if queries != 1 || c.GetInt("specific_channel_id") != 7 {
		t.Fatalf("首次解码查询 %d 次，渠道 %d", queries, c.GetInt("specific_channel_id"))
	}
	for _, tc := range []struct{ body, code string }{
		{`{"model":"gpt-4o","messages":[{"role":"assistant","audio":{"id":"audio_other"}}]}`, "resource_not_found"},
		{`{"model":"gpt-4o","messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"file_other"}}]}]}`, "resource_not_found"},
		{`{"model":"gpt-4o","messages":[],"audio":{"voice":{"id":"voice_other"}}}`, "unsupported_capability"},
	} {
		common.SetReusableRequestBody(c, []byte(tc.body))
		common.SetRequestBodyReparseNeeded(c, true)
		if code := resourceRequestErrorCode(t, materializeSelectedProviderRequest(r)); code != tc.code {
			t.Fatalf("重映射后请求 %s 返回 %v，预期 %s", tc.body, code, tc.code)
		}
	}
}
