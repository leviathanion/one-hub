package responses

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"one-api/types"
)

func applyResponsesStreamOutputItemBillingForTest(t *testing.T, usage *types.Usage, eventType string, item *types.ResponsesOutput, searchServiceType, searchType string) {
	t.Helper()
	tracker := StreamUsageTracker{search: SearchUsageTracker{service: searchServiceType, contextSize: searchType}}
	if err := tracker.Observe(usage, StreamUsageEvent{Type: eventType, Item: item}); err != nil {
		t.Fatalf("apply stream output billing: %v", err)
	}
}

func completedSearch(id string) types.ResponsesOutput {
	return types.ResponsesOutput{Type: types.InputTypeWebSearchCall, ID: id, Status: "completed", Action: map[string]any{"type": "search"}}
}

func TestSearchUsageTrackerBoundsCompletedSearches(t *testing.T) {
	usage := &types.Usage{}
	tracker := &SearchUsageTracker{}
	done := func(id string) error {
		item := completedSearch(id)
		return tracker.ObserveDone(usage, &item, id, nil)
	}
	longID := strings.Repeat("a", 1<<20)
	if err := done(longID); err != nil {
		t.Fatal(err)
	}
	for index := 1; index < maxToolBillingStreamEntries; index++ {
		if err := done("ws_" + strconv.Itoa(index)); err != nil {
			t.Fatal(err)
		}
	}
	if err := done(longID); err != nil {
		t.Fatalf("重复的 ID 不应消耗容量，得到 %v", err)
	}
	for _, id := range []string{"overflow", ""} {
		if err := done(id); !errors.Is(err, errToolBillingStreamLimit) {
			t.Fatalf("容量已满，搜索 %q 未被拒绝，得到 %v", id, err)
		}
	}
	if len(tracker.doneIDs) != maxToolBillingStreamEntries || usage.ExtraBilling[types.APIToolTypeWebSearchPreview].CallCount != maxToolBillingStreamEntries {
		t.Fatalf("超限或重复项改变了搜索次数，已记录 %d 个 ID，用量 %+v", len(tracker.doneIDs), usage.ExtraBilling)
	}
}

func TestSearchUsageTrackerAppliesTerminalFrameAtomically(t *testing.T) {
	usage := &types.Usage{}
	tracker := &SearchUsageTracker{}
	terminal := &types.OpenAIResponsesResponses{Output: make([]types.ResponsesOutput, maxToolBillingStreamEntries+1)}
	for index := range terminal.Output {
		terminal.Output[index] = completedSearch("ws_" + strconv.Itoa(index))
	}
	observe := func() error {
		return tracker.ObserveTerminal(usage, terminal)
	}
	if err := observe(); !errors.Is(err, errToolBillingStreamLimit) || len(usage.ProviderExtraBilling) != 0 || len(usage.ExtraBilling) != 0 {
		t.Fatalf("超限终态不应写入任何搜索用量，得到 %+v，错误 %v", usage, err)
	}

	first := &terminal.Output[0]
	if err := tracker.ObserveDone(usage, first, first.ID, nil); err != nil {
		t.Fatal(err)
	}
	key := types.APIToolTypeWebSearchPreview
	if err := observe(); !errors.Is(err, errToolBillingStreamLimit) || usage.ExtraBilling[key].CallCount != 1 {
		t.Fatalf("超限终态应保留此前的完成项，得到 %+v，错误 %v", usage.ExtraBilling, err)
	}
	terminal.Output = terminal.Output[:maxToolBillingStreamEntries]
	for range 2 {
		if err := observe(); err != nil || usage.ExtraBilling[key].CallCount != maxToolBillingStreamEntries {
			t.Fatalf("重复终态应只补齐一次搜索用量，得到 %+v，错误 %v", usage.ExtraBilling, err)
		}
	}
}

func TestSearchUsageTrackerDeduplicatesTerminalSearches(t *testing.T) {
	first := completedSearch("ws_1")
	first.CallID = "call_1"
	terminal := &types.OpenAIResponsesResponses{Output: []types.ResponsesOutput{first}}
	for _, test := range []struct {
		name, id, callID string
		index            *int
	}{
		{name: "输出位置", index: new(int)},
		{name: "输出 ID", id: first.ID},
		{name: "调用 ID", callID: first.CallID},
		{name: "匿名完成项"},
	} {
		t.Run(test.name, func(t *testing.T) {
			usage := &types.Usage{}
			tracker := &SearchUsageTracker{}
			item := completedSearch(test.id)
			item.CallID = test.callID
			if err := tracker.ObserveDone(usage, &item, test.id, test.index); err != nil {
				t.Fatal(err)
			}
			if err := tracker.ObserveTerminal(usage, terminal); err != nil {
				t.Fatal(err)
			}
			if usage.ExtraBilling[types.APIToolTypeWebSearchPreview].CallCount != 1 {
				t.Fatalf("终态重复计数，用量 %+v", usage.ExtraBilling)
			}
		})
	}
}

func TestParseStreamUsageEventTracksResponsesEventsOnly(t *testing.T) {
	event, ok := ParseStreamUsageEvent([]byte(`{"type":"response.created","response":{"id":"resp_created"}}`))
	if !ok || event.Type != "response.created" {
		t.Fatalf("expected response lifecycle event to be tracked, got event=%+v ok=%v", event, ok)
	}

	if event, ok = ParseStreamUsageEvent([]byte(`{"type":"response.reasoning_summary_text.delta","delta":"thinking"}`)); ok {
		t.Fatalf("text-only event entered usage tracking: %+v", event)
	}

	if event, ok = ParseStreamUsageEvent([]byte(`{"type":"response.done","response":{"id":"resp_done","status":"completed","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`)); ok {
		t.Fatalf("expected Realtime response.done not to be tracked as a Responses event, got %+v", event)
	}
}

func TestStoredStreamUsageRequiresMatchingResponseIDs(t *testing.T) {
	for _, payload := range []string{
		`{"type":"response.output_item.done","response_id":"other"}`,
		`{"type":"response.output_item.done","response_id":"other","RESPONSE_ID":"owned"}`,
		`{"type":"response.output_item.done","response_id":{},"response":{"id":"owned"}}`,
		`{"type":"response.output_item.done","response_id":"owned","response":{"id":"other"}}`,
		`{"type":"response.output_item.done","response_id":"owned","response":[]}`,
		`{"type":"response.completed","response_id":"other","response":{"id":"owned"}}`,
		`{"type":"response.completed","response_id":"owned","response":{"status":"completed"}}`,
		`{"type":"response.completed","RESPONSE":{"id":"owned"}}`,
		`{"type":"response.in_progress","response":{"id":"other"}}`,
	} {
		if _, ok := ParseStoredStreamUsageEvent([]byte(payload), "owned"); ok {
			t.Fatalf("接受了归属不明的事件 %s", payload)
		}
	}
}

func TestStoredStreamUsageTracksLifecycleSnapshots(t *testing.T) {
	for _, kind := range []string{"response.created", "response.queued", "response.in_progress", "response.completed", "response.failed", "response.incomplete"} {
		payload := []byte(`{"future":1e999,"response":{"id":"owned","usage":{"total_tokens":5}},"item_id":{},"ty\u0070e":" ` + kind + ` "}`)
		event, ok := ParseStoredStreamUsageEvent(payload, "owned")
		if !ok || event.Type != kind || event.Response == nil || event.Response.ID != "owned" || event.Response.Usage == nil || event.Response.Usage.TotalTokens != 5 {
			t.Fatalf("%s 快照缺少用量证据 %+v", kind, event)
		}
		if _, ok := ParseStoredStreamUsageEvent(payload, ""); ok {
			t.Fatalf("未指定任务时接受了 %s", kind)
		}
		if event, ok := ParseStreamUsageEvent(payload); !ok || event.Type != kind {
			t.Fatalf("普通流未识别 %s 快照", kind)
		}
	}
}

func TestStoredStreamUsagePreservesToolEvidence(t *testing.T) {
	for _, kind := range []string{"response.output_item.added", "response.output_item.done"} {
		payload := []byte(`{"type":"` + kind + `","item":{"type":"image_generation_call","id":"im"},"item_id":"im","output_index":0}`)
		event, ok := ParseStoredStreamUsageEvent(payload, "owned")
		if !ok || event.Type != kind || event.Item == nil || event.Item.ID != "im" || event.ItemID != "im" || event.OutputIndex == nil || *event.OutputIndex != 0 {
			t.Fatalf("%s 缺少工具身份 %+v", kind, event)
		}
	}
	payload := []byte(`{"type":"response.image_generation_call.partial_image","response_id":"owned","item_id":"im","output_index":1,"partial_image_index":2,"partial_image_b64":"data"}`)
	event, ok := ParseStoredStreamUsageEvent(payload, "owned")
	if !ok || event.ItemID != "im" || event.OutputIndex == nil || *event.OutputIndex != 1 || event.PartialImageIndex == nil || *event.PartialImageIndex != 2 {
		t.Fatalf("缺少局部图像身份 %+v", event)
	}
}

func TestStoredStreamUsageIgnoresUntrackedEvents(t *testing.T) {
	for _, payload := range []string{
		`{"type":"response.output_text.delta","delta":"response.completed","response":{"id":"owned"}}`,
		`{"TYPE":"response.completed","response":{"id":"owned"}}`,
		`{"type":"response.completed","type":null,"response":{"id":"owned"}}`,
		`{"type":"response.image_generation_call.partial_image","partial_image_index":"invalid"}`,
	} {
		if event, ok := ParseStoredStreamUsageEvent([]byte(payload), "owned"); ok {
			t.Fatalf("意外采纳事件 %s %+v", payload, event)
		}
	}
}

func TestApplyResponsesStreamOutputItemBillingCoversSharedToolTypes(t *testing.T) {
	usage := &types.Usage{}
	applyResponsesStreamOutputItemBillingForTest(t, usage, "response.output_item.done", &types.ResponsesOutput{Type: types.InputTypeWebSearchCall, Status: "completed", Action: map[string]any{"type": "search"}}, "", "")
	applyResponsesStreamOutputItemBillingForTest(t, usage, "response.output_item.added", &types.ResponsesOutput{Type: types.InputTypeCodeInterpreterCall}, "", "")
	applyResponsesStreamOutputItemBillingForTest(t, usage, "response.output_item.added", &types.ResponsesOutput{Type: types.InputTypeFileSearchCall}, "", "")
	applyResponsesStreamOutputItemBillingForTest(t, usage, "response.output_item.added", &types.ResponsesOutput{Type: types.InputTypeImageGenerationCall, Status: "completed", Quality: "high", Size: "1024x1024"}, "", "")
	applyResponsesStreamOutputItemBillingForTest(t, usage, "response.output_item.done", &types.ResponsesOutput{Type: types.InputTypeImageGenerationCall, Status: "completed", Quality: "high", Size: "1024x1024"}, "", "")

	webSearchKey := types.BuildExtraBillingKey(types.APIToolTypeWebSearchPreview, "medium")
	if usage.ExtraBilling[webSearchKey].CallCount != 1 {
		t.Fatalf("expected one web search billing event, got %+v", usage.ExtraBilling)
	}
	for _, unsupported := range []string{types.APIToolTypeCodeInterpreter, types.APIToolTypeFileSearch} {
		if _, exists := usage.ExtraBilling[types.BuildExtraBillingKey(unsupported, "")]; exists {
			t.Fatalf("unsupported hosted tool %q produced billing evidence: %+v", unsupported, usage.ExtraBilling)
		}
	}
	if _, ok := usage.ExtraBilling[types.BuildExtraBillingKey(types.APIToolTypeImageGeneration, "high-1024x1024")]; ok {
		t.Fatalf("expected image generation to wait for a successful response terminal, got %+v", usage.ExtraBilling)
	}
}

func TestApplyResponsesStreamOutputItemBillingCommitsCompletedWebSearchOnce(t *testing.T) {
	usage := &types.Usage{}
	tracker := &StreamUsageTracker{}
	outputIndex := 2
	added := &types.ResponsesOutput{ID: "ws_1", Type: types.InputTypeWebSearchCall, Status: "in_progress"}
	done := &types.ResponsesOutput{ID: "ws_1", Type: types.InputTypeWebSearchCall, Status: "completed", Action: map[string]any{"type": "search"}}

	_ = tracker.Observe(usage, StreamUsageEvent{Type: "response.output_item.added", Item: added, ItemID: "ws_1", OutputIndex: &outputIndex})
	if len(usage.ExtraBilling) != 0 {
		t.Fatalf("in-progress web search must not be billed, got %+v", usage.ExtraBilling)
	}
	_ = tracker.Observe(usage, StreamUsageEvent{Type: "response.output_item.done", Item: done, ItemID: "ws_1", OutputIndex: &outputIndex})
	_ = tracker.Observe(usage, StreamUsageEvent{Type: "response.output_item.done", Item: done, ItemID: "ws_1", OutputIndex: &outputIndex})
	key := types.BuildExtraBillingKey(types.APIToolTypeWebSearchPreview, "high")
	if usage.ExtraBilling[key].CallCount != 1 || !usage.HasProviderExtraBilling(key) {
		t.Fatalf("completed web search must be billed exactly once, got %+v", usage.ExtraBilling)
	}
}

func TestApplyResponsesStreamOutputItemBillingChargesUnknownCompletedActionOnce(t *testing.T) {
	usage := &types.Usage{}
	applyResponsesStreamOutputItemBillingForTest(t, usage, "response.output_item.done", &types.ResponsesOutput{
		Type: types.InputTypeWebSearchCall, Status: "completed",
	}, "", "")

	key := types.BuildExtraBillingKey(types.APIToolTypeWebSearchPreview, "medium")
	if usage.ExtraBilling[key].CallCount != 1 || !usage.HasProviderExtraBilling(key) {
		t.Fatalf("unknown completed web search action must be charged once, got %+v", usage.ExtraBilling)
	}
	if !usage.BillingDiagnostics["web_search_action_unknown"] {
		t.Fatalf("unknown web search action must remain observable, got %+v", usage.BillingDiagnostics)
	}
}

func TestApplyResponsesStreamOutputItemBillingRetainsGAWebSearchService(t *testing.T) {
	usage := &types.Usage{}
	applyResponsesStreamOutputItemBillingForTest(t, usage, "response.output_item.done", &types.ResponsesOutput{
		Type: types.InputTypeWebSearchCall, Status: "completed", Action: map[string]any{"type": "search"},
	}, types.APIToolTypeWebSearch, "high")
	if got := usage.ExtraBilling[types.BuildExtraBillingKey(types.APIToolTypeWebSearch, "high")].CallCount; got != 1 {
		t.Fatalf("expected GA web search billing evidence, got %+v", usage.ExtraBilling)
	}
}

func TestApplyResponsesStreamOutputItemBillingUsesOutputIndexIdentityFallback(t *testing.T) {
	usage := &types.Usage{}
	tracker := &SearchUsageTracker{}
	outputIndex := 4
	done := &types.ResponsesOutput{Type: types.InputTypeWebSearchCall, Status: "completed", Action: map[string]any{"type": "search"}}
	_ = tracker.ObserveDone(usage, done, "", &outputIndex)
	_ = tracker.ObserveDone(usage, done, "", &outputIndex)
	key := types.BuildExtraBillingKey(types.APIToolTypeWebSearchPreview, "medium")
	if usage.ExtraBilling[key].CallCount != 1 {
		t.Fatalf("output index fallback must deduplicate one tool item, got %+v", usage.ExtraBilling)
	}
}

func TestApplyResponsesStreamOutputItemBillingSkipsFailedImageGeneration(t *testing.T) {
	usage := &types.Usage{}
	applyResponsesStreamOutputItemBillingForTest(t, usage, "response.output_item.done", &types.ResponsesOutput{
		Type: types.InputTypeImageGenerationCall, Status: "failed", Quality: "high", Size: "1024x1024",
	}, "", "")
	if len(usage.ExtraBilling) != 0 {
		t.Fatalf("expected failed image generation not to be billed, got %+v", usage.ExtraBilling)
	}
}

func TestApplyResponsesStreamOutputItemBillingMergesImageToolEvidence(t *testing.T) {
	usage := &types.Usage{}
	tracker := &ImageGenerationStreamTracker{}
	outputIndex, partialIndex := 1, 0
	tracker.ObserveResponsesEvent(&types.OpenAIResponsesStreamResponses{Type: "response.created", Response: &types.OpenAIResponsesResponses{Tools: []types.ResponsesTools{{Type: types.APIToolTypeImageGeneration, Model: "gpt-image-2", Quality: "auto", Size: "auto", PartialImages: 2}}}})
	tracker.ObserveResponsesEvent(&types.OpenAIResponsesStreamResponses{Type: "response.image_generation_call.partial_image", ItemID: "img_1", OutputIndex: &outputIndex, PartialImageIndex: &partialIndex})
	tracker.ObserveResponsesEvent(&types.OpenAIResponsesStreamResponses{Type: "response.output_item.done", OutputIndex: &outputIndex, Item: &types.ResponsesOutput{
		ID: "img_1", Type: types.InputTypeImageGenerationCall, Status: "completed", Quality: "high", Size: "2048x2048",
	}})
	response := &types.OpenAIResponsesResponses{Status: "completed", Tools: []types.ResponsesTools{{Type: types.APIToolTypeImageGeneration, Model: "gpt-image-2", Quality: "auto", Size: "auto", PartialImages: 2}}}
	tracker.ObserveResponsesEvent(&types.OpenAIResponsesStreamResponses{Type: "response.completed", Response: response})
	ApplyResponsesUsageWithImageTracker(usage, response, tracker)
	key := types.BuildExtraBillingKey(types.APIToolTypeImageGeneration, "gpt-image-2|high|2048x2048|1")
	if usage.ExtraBilling[key].CallCount != 1 {
		t.Fatalf("expected observed partial image evidence after successful terminal, got %+v", usage.ExtraBilling)
	}
}

func TestApplyResponsesUsageReconcilesStreamingAndTerminalToolBilling(t *testing.T) {
	usage := &types.Usage{}
	usage.IncProviderExtraBilling(types.APIToolTypeWebSearchPreview, "medium")
	usage.AddBillingDiagnostic("stream_diagnostic")

	response := &types.OpenAIResponsesResponses{
		Status: "completed",
		Usage:  &types.ResponsesUsage{InputTokens: 3, OutputTokens: 5, TotalTokens: 8},
		Output: []types.ResponsesOutput{
			{Type: types.InputTypeWebSearchCall, Status: "completed", Action: map[string]any{"type": "search"}},
			{Type: types.InputTypeFileSearchCall, Status: "completed"},
		},
	}
	ApplyResponsesUsage(usage, response)

	if usage.PromptTokens != 3 || usage.CompletionTokens != 5 || usage.TotalTokens != 8 {
		t.Fatalf("expected terminal token counters, got %+v", usage)
	}
	if usage.ExtraBilling[types.BuildExtraBillingKey(types.APIToolTypeWebSearchPreview, "medium")].CallCount != 1 {
		t.Fatalf("expected streaming and terminal views not to double bill web search, got %+v", usage.ExtraBilling)
	}
	if !usage.HasProviderExtraBilling(types.BuildExtraBillingKey(types.APIToolTypeWebSearchPreview, "medium")) {
		t.Fatalf("expected provider search evidence to survive terminal usage replacement: %+v", usage)
	}
	if _, exists := usage.ExtraBilling[types.BuildExtraBillingKey(types.APIToolTypeFileSearch, "")]; exists {
		t.Fatalf("unsupported terminal-only tool call produced billing evidence, got %+v", usage.ExtraBilling)
	}
	if !usage.BillingDiagnostics["stream_diagnostic"] {
		t.Fatalf("expected stream-only diagnostics to survive terminal usage: %+v", usage.BillingDiagnostics)
	}
}

func TestApplyResponsesUsageWithoutTerminalCountersPreservesObservedBilling(t *testing.T) {
	usage := &types.Usage{PromptTokens: 7}
	usage.IncProviderExtraBilling(types.APIToolTypeWebSearchPreview, "high")
	response := &types.OpenAIResponsesResponses{Status: "completed"}

	ApplyResponsesUsage(usage, response)

	key := types.BuildExtraBillingKey(types.APIToolTypeWebSearchPreview, "high")
	if usage.PromptTokens != 7 || usage.ExtraBilling[key].CallCount != 1 || !usage.HasProviderExtraBilling(key) {
		t.Fatalf("expected missing terminal usage/output not to erase observations, got %+v", usage)
	}
}

func TestApplyResponsesUsageMarksTerminalSearchWithoutTokenUsage(t *testing.T) {
	usage := &types.Usage{}
	response := &types.OpenAIResponsesResponses{
		Status: "completed",
		Output: []types.ResponsesOutput{{
			ID: "ws_terminal", Type: types.InputTypeWebSearchCall, Status: "completed",
			Action: map[string]any{"type": "search"},
		}},
	}

	ApplyResponsesUsage(usage, response)

	key := types.BuildExtraBillingKey(types.APIToolTypeWebSearchPreview, "medium")
	if usage.ExtraBilling[key].CallCount != 1 || !usage.HasProviderExtraBilling(key) {
		t.Fatalf("terminal search without token usage lost provider evidence: %+v", usage)
	}
}

func TestStreamUsageProjectionDoesNotTurnInvalidIdentityIntoAnonymousCharge(t *testing.T) {
	for _, field := range []string{`"item_id":{}`, `"output_index":[]`, `"partial_image_index":"future"`} {
		payload := []byte(`{"type":"response.output_item.done",` + field + `,"item":{"type":"web_search_call","status":"completed","action":{"type":"search"}}}`)
		if event, ok := ParseStreamUsageEvent(payload); ok {
			t.Fatalf("uninterpretable identity became a billable anonymous item: %+v", event)
		}
		terminal := []byte(`{"type":"response.completed",` + field + `,"response":{"id":"resp_valid","usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}`)
		event, ok := ParseStreamUsageEvent(terminal)
		if !ok || event.Response == nil || event.Response.ID != "resp_valid" || event.Response.Usage == nil || event.Response.Usage.TotalTokens != 5 {
			t.Fatalf("unrelated item projection erased terminal evidence: %+v", event)
		}
	}
}
