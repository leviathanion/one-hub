package responsesws

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	commonresponses "one-api/common/responses"
	"one-api/types"
	"strings"
)

// RawResponsesCreateFrame preserves the original response.create envelope and
// a typed projection for relay-side admission and provider rewrite.
type RawResponsesCreateFrame struct {
	Raw               json.RawMessage
	Object            map[string]json.RawMessage
	Projection        types.OpenAIResponsesRequest
	EventID           string
	MultiAgentEnabled bool
}

// ProviderEventEnvelope is the minimal parsed shape of a provider event.
type ProviderEventEnvelope struct {
	Type    string
	EventID string
	Object  map[string]json.RawMessage
}

// Steering 控制回执没有当前 Response 的用量或序号语义。仅识别公开事件名，
// 其余字段由上游定义；不能因观察器不认识扩展字段而丢弃原帧。
func IsSteeringControlEvent(eventType string) bool {
	switch eventType {
	case "response.steer.accepted", "response.steer.pending", "response.steer.failed":
		return true
	default:
		return false
	}
}

// 辅助回执及其未来扩展不修改当前 Response 的使用量或序号。
func IsAuxiliaryControlEvent(eventType string) bool {
	return strings.HasPrefix(eventType, "response.steer.") || strings.HasPrefix(eventType, "response.inject.")
}

// ClientEventEnvelope is the minimal parsed shape of a client event.
type ClientEventEnvelope struct {
	Type    string
	EventID string
	Object  map[string]json.RawMessage
}

var ErrInvalidClientEventPayload = errors.New("responses websocket client event payload is invalid")
var ErrInvalidProviderEventPayload = errors.New("responses websocket provider event payload is invalid")

func ParseRawResponsesCreateFrame(raw []byte) (*RawResponsesCreateFrame, error) {
	return parseRawResponsesCreateFrame(raw, false)
}

// ParseRawResponsesCreateFrameOwned transfers ownership of raw to the returned
// frame. Callers must not mutate raw after a successful call.
func ParseRawResponsesCreateFrameOwned(raw []byte) (*RawResponsesCreateFrame, error) {
	return parseRawResponsesCreateFrame(raw, true)
}

func parseRawResponsesCreateFrame(raw []byte, owned bool) (*RawResponsesCreateFrame, error) {
	object, err := decodeTopLevelObjectNoDuplicateKeys(raw)
	if err != nil {
		return nil, err
	}

	eventType := rawStringField(object, "type")
	if eventType != "response.create" {
		return nil, fmt.Errorf("unsupported responses websocket event type %q", eventType)
	}

	projection, err := commonresponses.ProjectRawRequest(raw)
	if err != nil {
		return nil, fmt.Errorf("decode response.create envelope: %w", err)
	}
	if strings.TrimSpace(projection.Model) == "" {
		projection.Model = rawStringField(object, "model")
	}
	if strings.TrimSpace(projection.Model) == "" {
		return nil, errors.New("response.create model is required")
	}
	multiAgentEnabled, err := commonresponses.ProjectMultiAgentEnabled(object["multi_agent"])
	if err != nil {
		return nil, err
	}

	retainedRaw := bytes.TrimSpace(raw)
	if !owned {
		retainedRaw = append([]byte(nil), retainedRaw...)
	}
	return &RawResponsesCreateFrame{
		Raw:               json.RawMessage(retainedRaw),
		Object:            object,
		Projection:        projection,
		EventID:           rawStringField(object, "event_id"),
		MultiAgentEnabled: multiAgentEnabled,
	}, nil
}

func (f *RawResponsesCreateFrame) CloneForModel(model string) ([]byte, error) {
	if f == nil {
		return nil, errors.New("responses create frame is required")
	}
	trimmedModel := strings.TrimSpace(model)
	if trimmedModel == "" {
		return nil, errors.New("response.create model is required")
	}
	if rawStringField(f.Object, "model") == trimmedModel {
		return append([]byte(nil), f.Raw...), nil
	}
	object := cloneRawObject(f.Object)
	encodedModel, err := json.Marshal(trimmedModel)
	if err != nil {
		return nil, err
	}
	object["model"] = encodedModel
	return json.Marshal(object)
}

func ValidateProviderEventPayload(raw []byte) error {
	_, err := ParseProviderEventEnvelope(raw)
	return err
}

func ValidateClientEventPayload(raw []byte) error {
	_, err := ParseClientEventEnvelope(raw)
	return err
}

func ParseClientEventEnvelope(raw []byte) (*ClientEventEnvelope, error) {
	object, err := decodeTopLevelObjectNoDuplicateKeys(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidClientEventPayload, err)
	}
	eventType := rawStringField(object, "type")
	if eventType == "" {
		return nil, fmt.Errorf("%w: top-level type must be a non-empty string", ErrInvalidClientEventPayload)
	}
	return &ClientEventEnvelope{
		Type:    eventType,
		EventID: rawStringField(object, "event_id"),
		Object:  cloneRawObject(object),
	}, nil
}

func ParseProviderEventEnvelope(raw []byte) (*ProviderEventEnvelope, error) {
	object, err := decodeTopLevelObjectNoDuplicateKeys(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidProviderEventPayload, err)
	}
	eventType := rawStringField(object, "type")
	if eventType == "" {
		return nil, fmt.Errorf("%w: top-level type must be a non-empty string", ErrInvalidProviderEventPayload)
	}
	return &ProviderEventEnvelope{
		Type:    eventType,
		EventID: rawStringField(object, "event_id"),
		Object:  cloneRawObject(object),
	}, nil
}

func decodeTopLevelObjectNoDuplicateKeys(raw []byte) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()

	token, err := decoder.Token()
	if err != nil {
		return nil, fmt.Errorf("decode json object: %w", err)
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return nil, errors.New("top-level JSON value must be an object")
	}

	object := map[string]json.RawMessage{}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("decode object key: %w", err)
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, errors.New("object key must be a string")
		}
		if _, exists := object[key]; exists {
			return nil, fmt.Errorf("duplicate top-level key %q", key)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, fmt.Errorf("decode object value %q: %w", key, err)
		}
		object[key] = append(json.RawMessage(nil), value...)
	}

	token, err = decoder.Token()
	if err != nil {
		return nil, fmt.Errorf("decode object end: %w", err)
	}
	delim, ok = token.(json.Delim)
	if !ok || delim != '}' {
		return nil, errors.New("invalid top-level JSON object")
	}
	if decoder.More() {
		return nil, errors.New("unexpected trailing JSON data")
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err == nil {
		return nil, errors.New("unexpected trailing JSON data")
	} else if !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing JSON data")
	}
	return object, nil
}

func cloneRawObject(object map[string]json.RawMessage) map[string]json.RawMessage {
	cloned := make(map[string]json.RawMessage, len(object))
	for key, value := range object {
		cloned[key] = append(json.RawMessage(nil), value...)
	}
	return cloned
}

func rawStringField(object map[string]json.RawMessage, key string) string {
	var value string
	if raw, ok := object[key]; ok {
		_ = json.Unmarshal(raw, &value)
	}
	if key == "type" || key == "model" {
		return strings.TrimSpace(value)
	}
	return value
}

// ProviderResponseID 只提取原帧中的响应身份，不使用最近一次发送或 lane 猜测。
// 两个身份位置冲突时保留交付，但不授权计费关联。
func ProviderResponseID(payload []byte) string {
	id, _ := ProviderResponseIDs(payload)
	return id
}

// ProviderResponseIDs 分别返回可关联到执行的 ID 和实际交付的 response.id。
// 顶层 response_id 不能代替资源 ID，也不能在关联冲突时抹掉资源归属。
func ProviderResponseIDs(payload []byte) (correlationID, resourceID string) {
	object, err := decodeTopLevelObjectNoDuplicateKeys(payload)
	if err != nil || rawStringField(object, "type") == "" {
		return "", ""
	}
	var nested json.RawMessage
	if raw := bytes.TrimSpace(object["response"]); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		response, err := decodeTopLevelObjectNoDuplicateKeys(raw)
		if err != nil {
			return "", ""
		}
		nested = response["id"]
	}
	id, valid := types.ResponsesEventID(object["response_id"], nested)
	if len(nested) == 0 {
		return id, ""
	}
	if valid {
		return id, id
	}
	_ = json.Unmarshal(nested, &resourceID)
	return "", resourceID
}
