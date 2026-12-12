package relay

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestPricePreviewZeroTTLDoesNotHideWriteTotal(t *testing.T) {
	r := gin.New()
	r.POST("/preview", PreviewPriceRules)
	w := httptest.NewRecorder()
	body := `{"price":{"model":"sample","type":"tokens","input":1,"output":1},"usage":{"prompt_tokens":100,"completion_tokens":0,"prompt_tokens_details":{"cache_write_tokens":60}},"extra_tokens":{"ttl_30m_tokens":0}}`
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/preview", strings.NewReader(body)))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"FinalQuota":115`)
}

func TestPricePreviewSeparatesCacheWriteTotalFromBuckets(t *testing.T) {
	r := gin.New()
	r.POST("/preview", PreviewPriceRules)
	for _, tc := range []struct {
		extra  string
		status int
	}{
		{`{"ttl_30m_tokens":40,"ttl_12h_tokens":60}`, 200},
		{`{"cache_write_tokens":60,"ttl_12h_tokens":60}`, 400},
		{`{"cached_tokens":80,"cache_write_tokens":60}`, 400},
		{`{"cached_tokens":20,"ttl_30m_tokens":40,"ttl_12h_tokens":50}`, 400},
	} {
		w := httptest.NewRecorder()
		body := `{"price":{"model":"sample","type":"tokens","input":1,"output":1},"usage":{"prompt_tokens":100,"completion_tokens":0},"extra_tokens":` + tc.extra + `}`
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/preview", strings.NewReader(body)))
		require.Equal(t, tc.status, w.Code, w.Body.String())
		if tc.status == 200 {
			require.Contains(t, w.Body.String(), `"FinalQuota":200`)
		}
	}
}
