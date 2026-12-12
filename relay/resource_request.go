package relay

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/gin-gonic/gin"
	"one-api/common/requestctx"
	commonresponses "one-api/common/responses"
	"one-api/relay/relay_util"
)

// 资源检查只读取字符串标记和 ID，扩展字段中的数字不受 float64 范围限制。
func decodeResourceProjection[T any](raw []byte) (T, error) {
	var value T
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return value, err
	}
	if len(bytes.Trim(raw[decoder.InputOffset():], " \t\r\n")) != 0 {
		return value, errors.New("request body must contain a single JSON value")
	}
	return value, nil
}

// prepareResourceRequest projects only known resource locations. It preserves
// the raw payload and leaves parameter/business validation to the upstream.
func prepareResourceRequest(c *gin.Context, raw []byte, operation string) error {
	policy := relay_util.ResourceReferencePolicy{Context: c}
	requestctx.SetResourceReferencePolicy(c, policy)
	// 请求格式由各入口处理，媒体请求可能没有 JSON 对象。
	var body map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&body) != nil {
		return nil
	}
	refs := commonresponses.ProtocolResourceReferences(body, operation)
	for _, ref := range refs {
		if err := policy.AuthorizeResourceReference(ref.Kind, ref.ID); err != nil {
			return err
		}
	}
	return nil
}
