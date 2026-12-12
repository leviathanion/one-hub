package codex

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"one-api/common/responsesws"
	"one-api/common/wsconn"
	runtimesession "one-api/runtime/session"
	"one-api/types"
)

func TestCodexRealtimeOnlyLifecycleEventsBindAndStartTurns(t *testing.T) {
	const first = `{"type":"response.done","response":{"id":"resp_a","status":"completed","tool_usage":{"web_search":{"num_requests":2}}}}`
	const created = `{"type":"response.created","response":{"id":"resp_b","status":"in_progress"}}`
	const second = `{"type":"response.done","response":{"id":"resp_b","status":"completed","usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`
	const lateItem = `{"type":"response.output_item.done","response_id":"resp_a","item":{"id":"s","type":"web_search_call","status":"completed","action":{"type":"search"}}}`
	const foreignItem = `{"type":"response.output_item.done","response_id":"resp_other","item":{"id":"s2","type":"web_search_call","status":"completed","action":{"type":"search"}}}`
	const errorCreated = `{"type":"response.created","response":{"id":"resp_error","status":"in_progress"}}`
	const scopedError = `{"type":"error","response_id":"resp_error","error":{"message":"failed"}}`
	const receipt = `{"type":"response.steer.accepted","response_id":"other"}`
	const extension = `{"type":"response.future","response_id":"other"}`
	const snapshot = `{"type":"response.future","response":{"id":"resp_b","status":"completed","usage":{"input_tokens":99}}}`
	turns := [][]string{
		{errorCreated, scopedError},
		{first, extension, receipt, foreignItem},
		{extension, first, receipt, created, lateItem, foreignItem, snapshot, second, extension},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, ok := acceptCodexRealtimeTestConn(t, w, r)
		if !ok {
			return
		}
		defer conn.Close()
		for _, frames := range turns {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			for _, raw := range frames {
				_ = conn.WriteMessage(wsconn.TextMessage, []byte(raw))
			}
		}
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()
	provider := newTestCodexProviderWithContext(t, `{"access_token":"token","account_id":"acct"}`, `{}`, map[string]string{"X-Session-Id": "search-turns"})
	provider.Context.Set("token_id", 117)
	provider.Channel.BaseURL = stringPtr(server.URL)
	session, apiErr := provider.OpenRealtimeSession("gpt-5")
	if apiErr != nil {
		t.Fatal(apiErr)
	}
	defer cleanupCodexManagedSession(t, provider, "gpt-5")
	defer session.Abort("test_cleanup")
	recorder := &recordingTurnObserver{}
	session.SetTurnObserverFactory(func() runtimesession.TurnObserver { return recorder })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for turn, frames := range turns {
		if err := session.SendClient(ctx, codexTestTextFrame([]byte(`{"type":"response.create","model":"gpt-5","input":"hello"}`))); err != nil {
			t.Fatal(err)
		}
		for _, want := range frames {
			_, raw, usage, _, err := codexTestRecv(ctx, session)
			if err != nil || string(raw) != want || (usage != nil) != (turn == 1 && want == first || want == second) {
				t.Fatalf("unexpected frame=%s usage=%+v err=%v", raw, usage, err)
			}
		}
		final := recorder.lastPayload()
		if recorder.finalizeCount() != turn+1 || recorder.providerInitiatedCount() != 0 {
			t.Fatalf("第 %d 轮结束后结算 %d 次，上游发起 %d 次", turn+1, recorder.finalizeCount(), recorder.providerInitiatedCount())
		}
		if turn == 0 && (final.LastResponseID != "resp_error" || final.TerminationReason != "error") {
			t.Fatalf("response-scoped error did not finish the bound turn: %+v", final)
		}
		if turn == 1 && (final.LastResponseID != "resp_a" || final.Usage == nil || final.Usage.ResponsesSearch.NumRequests == nil || *final.Usage.ResponsesSearch.NumRequests != 2) {
			t.Fatalf("搜索用量未归属到原响应 %+v", final)
		}
	}
	final := recorder.lastPayload()
	if recorder.observeCount() != 2 || final.LastResponseID != "resp_b" || final.Usage == nil || final.Usage.TotalTokens != 8 || final.Usage.ResponsesSearch.NumRequests != nil || len(final.Usage.ExtraBilling) != 0 {
		t.Fatalf("扩展帧或前一轮影响了本轮结算 %+v", final)
	}
}

func TestCodexSearchDeclarationAfterDoneSurvivesCancellation(t *testing.T) {
	const done = `{"type":"response.output_item.done","item":{"type":"web_search_call","id":"s1","status":"completed","action":{"type":"search"}}}`
	const progress = `{"type":"response.in_progress","response":{"tools":[{"type":"web_search"}]}}`
	const cancel = `{"type":"response.cancelled","response":{"status":"cancelled"}}`
	const cancelGA = `{"type":"response.cancelled","response":{"status":"cancelled","tools":[{"type":"web_search"}]}}`
	for _, frames := range [][]string{{done, cancelGA}, {done, progress, cancel}} {
		acc := newCodexTurnUsageAccumulator()
		var total types.UsageEvent
		for _, frame := range frames {
			usage, err := parseCodexSupplierPayload([]byte(frame)).observeUsage(acc)
			if err != nil {
				t.Fatal(err)
			}
			total.Merge(usage)
		}
		if !total.ResponsesSearch.GA || total.ProviderTokenEvidence || len(total.ExtraBilling) != 1 || total.ExtraBilling[types.APIToolTypeWebSearchPreview].CallCount != 1 {
			t.Fatalf("应保留一次搜索和后续声明，得到 %+v", total)
		}
	}
}

func TestCodexResponsesSearchCancellationPreservesAttributionConflict(t *testing.T) {
	a := newCodexTurnUsageAccumulator()
	a.SeedFromUsage(&types.Usage{PromptTokens: 99})
	_, err := parseCodexSupplierPayload([]byte(`{"type":"response.created","response":{"id":"resp_a","model":"gpt-5","tools":[{"type":"web_search_preview"}]}}`)).observeUsage(a)
	if err != nil {
		t.Fatal(err)
	}
	usage, err := parseCodexSupplierPayload([]byte(`{"type":"response.cancelled","response":{"id":"resp_a","model":"gpt-4o","status":"cancelled","tool_usage":{"web_search":{"num_requests":1}}}}`)).observeUsage(a)
	if err != nil || usage == nil || usage.ProviderTokenEvidence || !usage.AttributionConflict || !usage.BillingDiagnostics["billing_model_conflict"] || !usage.ResponsesSearch.Preview || usage.ResponsesSearch.NumRequests == nil {
		t.Fatalf("cancelled usage lost attribution: %+v err=%v", usage, err)
	}
}

func TestCodexResponsesSearchSummaryIsNotADelta(t *testing.T) {
	const created = `{"type":"response.created","response":{"id":"resp_a"}}`
	const progress = `{"type":"response.in_progress","response":{"id":"resp_a","tools":[{"type":"web_search"}],"tool_usage":{"web_search":{"num_requests":99}}}}`
	const done = `{"type":"response.output_item.done","output_index":0,"item":{"id":"s","type":"web_search_call","status":"completed","action":{"type":"search"}}}`
	const terminal = `{"type":"response.completed","response":{"id":"resp_a","status":"completed","tool_usage":{"web_search":{"num_requests":0}}}}`
	stream := newCodexResponsesStreamHandler(&types.Usage{})
	accumulator := newCodexTurnUsageAccumulator()
	var events types.UsageEvent
	for _, raw := range []string{created, progress, done, terminal, terminal} {
		if err := stream.ObserveResponsesEvent("data: " + raw); err != nil {
			t.Fatal(err)
		}
		delta, err := parseCodexSupplierPayload([]byte(raw)).observeUsage(accumulator)
		if err != nil {
			t.Fatal(err)
		}
		events.Merge(delta.Clone())
	}
	for _, usage := range []*types.Usage{stream.Usage, events.ToChatUsage()} {
		search := usage.ResponsesSearch
		if !search.GA || search.Conflict || search.NumRequests == nil || *search.NumRequests != 0 || usage.ExtraBilling[types.APIToolTypeWebSearch].CallCount != 1 {
			t.Fatalf("search snapshot and observed item were not independent: %+v", usage)
		}
	}
}

func TestCodexResponsesSearchLateDeclarationKeepsDistinctItems(t *testing.T) {
	const first = `{"id":"s1","type":"web_search_call","status":"completed","action":{"type":"search"}}`
	const second = `{"id":"s2","type":"web_search_call","status":"completed","action":{"type":"search"}}`
	const created = `{"type":"response.created","response":{"id":"resp_a"}}`
	const done = `{"type":"response.output_item.done","output_index":0,"item":` + first + `}`
	const terminal = `{"type":"response.completed","response":{"id":"resp_a","status":"completed","tools":[{"type":"web_search"}],"output":[` + first + `,` + second + `]}}`
	stream := newCodexResponsesStreamHandler(&types.Usage{})
	accumulator := newCodexTurnUsageAccumulator()
	var events types.UsageEvent
	for index, frame := range []struct {
		raw   string
		count int
	}{{created, 0}, {done, 1}, {done, 1}, {terminal, 2}, {terminal, 2}} {
		if err := stream.ObserveResponsesEvent("data: " + frame.raw); err != nil {
			t.Fatal(err)
		}
		delta, err := parseCodexSupplierPayload([]byte(frame.raw)).observeUsage(accumulator)
		if err != nil {
			t.Fatal(err)
		}
		events.Merge(delta.Clone())
		for _, usage := range []*types.Usage{stream.Usage, events.ToChatUsage()} {
			if usage.ExtraBilling[types.APIToolTypeWebSearchPreview].CallCount != frame.count || usage.HasProviderExtraBilling(types.APIToolTypeWebSearch) {
				t.Fatalf("第 %d 帧后已去重的搜索应累计为 %d，得到 %+v", index+1, frame.count, usage.ExtraBilling)
			}
			if frame.raw == terminal && (!usage.ResponsesSearch.GA || usage.ResponsesSearch.Preview || usage.ResponsesSearch.NumRequests != nil || usage.ResponsesSearch.Conflict) {
				t.Fatalf("终态 GA 声明与推断次数混淆 %+v", usage.ResponsesSearch)
			}
		}
	}
}

func TestCodexResponsesWSSearchSummaryStaysWithItsLane(t *testing.T) {
	adapter := &codexResponsesWSAdapter{provider: &CodexProvider{}, model: "gpt-5"}
	send := func(raw string) *types.UsageEvent {
		t.Helper()
		result := adapter.HandleProviderFrame(context.Background(), responsesws.NewTextFrame([]byte(raw)))
		if result.Err != nil || result.EmitFrame == nil {
			t.Fatalf("provider frame lost: %+v", result)
		}
		return result.Usage
	}
	send(`{"type":"response.created","stream_id":"a","response":{"id":"resp_a","tools":[{"type":"web_search"}]}}`)
	send(`{"type":"response.created","stream_id":"b","response":{"id":"resp_b","tools":[{"type":"web_search_preview"}]}}`)
	for count, lane := range []string{"b", "a"} {
		usage := send(fmt.Sprintf(`{"type":"response.done","stream_id":%q,"response":{"id":%q,"status":"completed","tool_usage":{"web_search":{"num_requests":%d}}}}`, lane, "resp_"+lane, count))
		if usage == nil || usage.ResponseID != "resp_"+lane || len(usage.ExtraBilling) != 0 || usage.ProviderTokenEvidence {
			t.Fatalf("invalid terminal usage: %+v", usage)
		}
		s := usage.ResponsesSearch
		if s.NumRequests == nil || *s.NumRequests != count || s.GA != (lane == "a") || s.Preview != (lane == "b") {
			t.Fatalf("cross-lane search evidence: %+v", s)
		}
	}
}
