package responses

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"

	"one-api/types"
)

// StreamEventFields 只读取观察所需的原始字段。response 的含义由事件类型决定。
type StreamEventFields struct {
	Type              json.RawMessage `json:"type,case:strict"`
	ResponseID        json.RawMessage `json:"response_id,case:strict"`
	Response          json.RawMessage `json:"response,case:strict"`
	Item              json.RawMessage `json:"item,case:strict"`
	ItemID            json.RawMessage `json:"item_id,case:strict"`
	OutputIndex       json.RawMessage `json:"output_index,case:strict"`
	PartialImageIndex json.RawMessage `json:"partial_image_index,case:strict"`
}

func (raw *StreamEventFields) EventType() string {
	var eventType string
	_ = json.Unmarshal(raw.Type, &eventType)
	return strings.TrimSpace(eventType)
}

type StreamUsageEvent struct {
	Type              string                          `json:"type"`
	Item              *types.ResponsesOutput          `json:"item,omitempty"`
	ItemID            string                          `json:"item_id,omitempty"`
	OutputIndex       *int                            `json:"output_index,omitempty"`
	PartialImageIndex *int                            `json:"partial_image_index,omitempty"`
	Response          *types.OpenAIResponsesResponses `json:"response,omitempty"`
}

// 每个 done 只记录一个去重键。保留摘要以限制上游长 ID 占用的内存。
type SearchUsageTracker struct {
	doneIDs              map[[sha256.Size]byte]bool
	doneIndexes          map[int]bool
	count                int
	service, contextSize string
}

const maxToolBillingStreamEntries = 1024

var errToolBillingStreamLimit = errors.New("responses tool billing stream state limit exceeded")

func ParseStreamUsageEvent(payload []byte) (StreamUsageEvent, bool) {
	return parseStreamUsageEvent(payload, "")
}

// 恢复流可能从排队或处理中的快照开始。只接收归属于已有任务的用量证据。
func ParseStoredStreamUsageEvent(payload []byte, ownerID string) (StreamUsageEvent, bool) {
	if ownerID == "" {
		return StreamUsageEvent{}, false
	}
	return parseStreamUsageEvent(payload, ownerID)
}

func parseStreamUsageEvent(payload []byte, ownerID string) (StreamUsageEvent, bool) {
	// 跳过 delta、图片正文和未知扩展。先按事件名筛选，再独立解码所需证据。
	var raw StreamEventFields
	if err := json.Unmarshal(payload, &raw); err != nil {
		return StreamUsageEvent{}, false
	}
	eventType := raw.EventType()
	lifecycle := IsResponseLifecycleEvent(eventType)
	if !lifecycle {
		switch eventType {
		case "response.output_item.added", "response.output_item.done", "response.image_generation_call.partial_image":
		default:
			return StreamUsageEvent{}, false
		}
	}
	event := StreamUsageEvent{Type: eventType}
	types.DecodeOptionalRawValue(raw.Item, &event.Item)
	itemIDValid := types.DecodeOptionalRawValue(raw.ItemID, &event.ItemID)
	outputIndexValid := types.DecodeOptionalRawValue(raw.OutputIndex, &event.OutputIndex)
	partialIndexValid := types.DecodeOptionalRawValue(raw.PartialImageIndex, &event.PartialImageIndex)
	if !lifecycle && (!itemIDValid || !outputIndexValid || !partialIndexValid) {
		// 无法关联的 item 不能降级为匿名收费；其他事件的独立 Response 证据仍可提取。
		return StreamUsageEvent{}, false
	}
	if len(raw.Response) > 0 && !isRawNull(raw.Response) {
		event.Response = &types.OpenAIResponsesResponses{}
		if err := event.Response.DecodeCapturedProviderJSON(raw.Response); err != nil {
			if ownerID != "" {
				return StreamUsageEvent{}, false
			}
			event.Response = nil
		}
	}
	// 工具事件可以省略嵌套响应。持久化的生命周期快照必须自带身份。
	if ownerID != "" && lifecycle && (event.Response == nil || event.Response.ID == "") {
		return StreamUsageEvent{}, false
	}
	id, valid := event.Response.EventResponseID(raw.ResponseID)
	return event, valid && (ownerID == "" || id == "" || id == ownerID)
}

// 增量沿用首次计数的键，结算时再根据全部声明选择费率。
func (t *SearchUsageTracker) ObserveTools(response *types.OpenAIResponsesResponses) {
	if t.count != 0 {
		return
	}
	if service, size := types.ResponsesWebSearchBilling(response); service != "" {
		t.service, t.contextSize = service, size
	}
}

func (t *SearchUsageTracker) Service() string {
	return cmp.Or(t.service, types.APIToolTypeWebSearchPreview)
}

func (t *SearchUsageTracker) ObserveDone(usage *types.Usage, item *types.ResponsesOutput, itemID string, outputIndex *int) error {
	if usage == nil || item == nil || item.Type != types.InputTypeWebSearchCall {
		return nil
	}
	bill, unknown := types.ShouldBillResponsesWebSearch(*item)
	if !bill {
		return nil
	}
	id := cmp.Or(item.ID, itemID, item.CallID)
	key := sha256.Sum256([]byte(id))
	if t.doneIDs[key] || outputIndex != nil && t.doneIndexes[*outputIndex] {
		return nil
	}
	if err := t.addSearches(usage, 1, unknown); err != nil {
		return err
	}
	if id != "" {
		if t.doneIDs == nil {
			t.doneIDs = make(map[[sha256.Size]byte]bool)
		}
		t.doneIDs[key] = true
	} else if outputIndex != nil {
		if t.doneIndexes == nil {
			t.doneIndexes = make(map[int]bool)
		}
		t.doneIndexes[*outputIndex] = true
	}
	return nil
}

func (t *SearchUsageTracker) ObserveTerminal(usage *types.Usage, response *types.OpenAIResponsesResponses) error {
	if usage == nil || response == nil || len(response.Output) == 0 {
		return nil
	}
	t.ObserveTools(response)
	// 终态是累计快照。只补充 done 未覆盖的搜索，匿名项和重复快照取累计数较大值。
	identified := len(t.doneIDs) + len(t.doneIndexes)
	completed := 0
	unknown := false
	for index := range response.Output {
		item := &response.Output[index]
		if item.Type != types.InputTypeWebSearchCall {
			continue
		}
		bill, unclassified := types.ShouldBillResponsesWebSearch(*item)
		if !bill {
			continue
		}
		completed++
		if !t.doneIndexes[index] && (item.ID != "" || item.CallID != "") && !t.hasDoneID(item.ID) && !t.hasDoneID(item.CallID) {
			identified++
		}
		unknown = unknown || unclassified
	}
	return t.addSearches(usage, max(completed, identified)-t.count, unknown)
}

func (t *SearchUsageTracker) hasDoneID(id string) bool {
	return id != "" && len(t.doneIDs) > 0 && t.doneIDs[sha256.Sum256([]byte(id))]
}

func (t *SearchUsageTracker) addSearches(usage *types.Usage, delta int, unknown bool) error {
	if delta <= 0 {
		return nil
	}
	if t.count+delta > maxToolBillingStreamEntries {
		return errToolBillingStreamLimit
	}
	if unknown {
		usage.AddBillingDiagnostic("web_search_action_unknown")
	}
	service := t.Service()
	current := usage.ExtraBilling[service]
	usage.SetProviderExtraBilling(service, cmp.Or(t.contextSize, "medium"), current.CallCount+delta)
	t.count += delta
	return nil
}

// StreamUsageTracker 在同一条 Responses SSE 中累计工具证据，创建流和恢复流共用。
type StreamUsageTracker struct {
	images ImageGenerationStreamTracker
	search SearchUsageTracker
}

func (t *StreamUsageTracker) Observe(usage *types.Usage, event StreamUsageEvent) error {
	imageErr := ObserveBillingFailure(usage, types.APIToolTypeImageGeneration, t.images.ObserveUsageEvent(event))
	switch event.Type {
	case "response.created", "response.queued", "response.in_progress":
		if usage != nil && event.Response != nil {
			event.Response.ApplyUsageAttribution(usage)
			usage.ResponsesSearch.Observe(event.Response, false)
		}
		t.search.ObserveTools(event.Response)
	case "response.output_item.done":
		err := t.search.ObserveDone(usage, event.Item, event.ItemID, event.OutputIndex)
		return errors.Join(imageErr, err)
	case "response.completed", "response.failed", "response.incomplete":
		if event.Response != nil {
			event.Response.Usage.MarkProviderReported()
		}
		return errors.Join(imageErr, applyResponsesUsageWithTrackers(usage, event.Response, &t.images, &t.search))
	}
	return imageErr
}

// ObserveStoredResponsesUsage 仅用于已关联到持久化任务的上游响应。
func ObserveStoredResponsesUsage(response *types.OpenAIResponsesResponses, usage *types.Usage) {
	if response != nil {
		response.Usage.MarkProviderReported()
	}
	ApplyResponsesUsage(usage, response)
}

func ApplyResponsesUsage(usage *types.Usage, response *types.OpenAIResponsesResponses) {
	ApplyResponsesUsageWithImageTracker(usage, response, nil)
}

func ApplyResponsesUsageWithImageTracker(usage *types.Usage, response *types.OpenAIResponsesResponses, imageTracker *ImageGenerationStreamTracker) {
	_ = applyResponsesUsageWithTrackers(usage, response, imageTracker, nil)
}

func applyResponsesUsageWithTrackers(usage *types.Usage, response *types.OpenAIResponsesResponses, imageTracker *ImageGenerationStreamTracker, searchTracker *SearchUsageTracker) error {
	if usage == nil || response == nil {
		return nil
	}
	response.ApplyUsageAttribution(usage)
	if response.Model != "" {
		usage.ResponseModel = response.Model
	}
	if response.ServiceTier != "" {
		usage.ServiceTier = response.ServiceTier
	}
	resolved := response.Usage.ToOpenAIUsage()
	if resolved == nil {
		resolved = &types.Usage{}
	}
	var trackingErr error
	if searchTracker == nil {
		imageTracker.ApplyExtraBilling(response, resolved)
	} else {
		// 流的终态可能只包含一部分 output，沿用已有身份补齐新项。
		imageTracker.ApplyImageGenerationBilling(response, resolved)
		resolved.ResponsesSearch.Observe(response, true)
		trackingErr = searchTracker.ObserveTerminal(usage, response)
	}
	if response.Usage == nil {
		MergeResponsesExtraBillingMax(usage, resolved.ExtraBilling)
		mergeResponsesProviderExtraBilling(usage, resolved.ProviderExtraBilling)
		usage.ResponsesSearch.Merge(resolved.ResponsesSearch)
		usage.MergeBillingDiagnostics(resolved.BillingDiagnostics)
		return trackingErr
	}
	MergeResponsesExtraBillingMax(resolved, usage.ExtraBilling)
	mergeResponsesProviderExtraBilling(resolved, usage.ProviderExtraBilling)
	resolved.ResponsesSearch.Merge(usage.ResponsesSearch)
	resolved.MergeBillingDiagnostics(usage.BillingDiagnostics)
	resolved.AttributionConflict = resolved.AttributionConflict || usage.AttributionConflict
	resolved.ResponseModel = usage.ResponseModel
	resolved.ServiceTier = usage.ServiceTier
	*usage = *resolved
	return trackingErr
}

func mergeResponsesProviderExtraBilling(usage *types.Usage, source map[string]bool) {
	if usage == nil || len(source) == 0 {
		return
	}
	if usage.ProviderExtraBilling == nil {
		usage.ProviderExtraBilling = make(map[string]bool, len(source))
	}
	for key, present := range source {
		if present && strings.TrimSpace(key) != "" {
			usage.ProviderExtraBilling[key] = true
		}
	}
}

// Streaming observations and the terminal response are cumulative views of
// the same tool calls. Taking the larger count recovers terminal-only calls
// without charging calls already observed in the stream twice.
func MergeResponsesExtraBillingMax(usage *types.Usage, source map[string]types.ExtraBilling) {
	if usage == nil || len(source) == 0 {
		return
	}
	if usage.ExtraBilling == nil {
		usage.ExtraBilling = make(map[string]types.ExtraBilling, len(source))
	}
	for key, incoming := range source {
		current, exists := usage.ExtraBilling[key]
		if !exists || incoming.CallCount > current.CallCount {
			usage.ExtraBilling[key] = incoming
		}
	}
}
