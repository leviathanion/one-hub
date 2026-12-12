package openai

import (
	"bytes"
	"encoding/json"
	"mime"
	"net/http"
	"one-api/common"
	"one-api/common/config"
	"one-api/common/requestctx"
	commonresponses "one-api/common/responses"
	"one-api/types"
)

// ImageResourceOperation 同时决定编辑请求的绑定方式和文件授权范围。
// 仅 multipart 编辑返回空操作，其文件由表单上传。
func ImageResourceOperation(relayMode int, contentType string) (string, *types.OpenAIErrorWithStatusCode) {
	if relayMode != config.RelayModeImagesEdits {
		return "images", nil
	}
	if mediaType, _, err := mime.ParseMediaType(contentType); err == nil {
		switch mediaType {
		case "application/json":
			return "images_edits", nil
		case "multipart/form-data":
			return "", nil
		}
	}
	return "", common.StringErrorWrapperLocal("image edits require a valid application/json or multipart/form-data Content-Type", "invalid_image_request", http.StatusBadRequest)
}

// Authorize the actual body after channel overlays; inspecting the initial DTO
// alone would allow a custom parameter to inject an unowned voice or audio ID.
func (p *OpenAIProvider) authorizeMediaRequestBody(req *http.Request, relayMode int) *types.OpenAIErrorWithStatusCode {
	operation := ""
	switch relayMode {
	case config.RelayModeAudioSpeech:
		operation = "speech"
	case config.RelayModeChatCompletions:
		operation = "chat"
	case config.RelayModeImagesEdits, config.RelayModeImagesGenerations, config.RelayModeImagesVariations:
		var apiErr *types.OpenAIErrorWithStatusCode
		operation, apiErr = ImageResourceOperation(relayMode, req.Header.Get("Content-Type"))
		if apiErr != nil || operation == "" {
			return apiErr
		}
	default:
		return nil
	}
	raw, err := requestBodyCopy(req)
	if err != nil {
		return common.ErrorWrapperLocal(err, "read_request_body_failed", http.StatusInternalServerError)
	}
	var body map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&body) != nil {
		return nil
	}
	refs := commonresponses.ProtocolResourceReferences(body, operation)
	for _, ref := range refs {
		if err := requestctx.AuthorizeResourceReference(p.Context, ref.Kind, ref.ID); err != nil {
			return common.ErrorWrapperLocal(err, "unsupported_capability", http.StatusBadRequest)
		}
	}
	return nil
}
