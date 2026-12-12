package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"one-api/model"
	"one-api/types"
)

func TestResponsesSearchHTTPZeroOverridesDone(t *testing.T) {
	toolUsageEvidenceRunHTTPSettlement(t, toolUsageEvidenceHTTPCase{body: strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_search","tools":[{"type":"web_search_preview"}]}}`,
		`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"item","type":"web_search_call","status":"completed","action":{"type":"search"}}}`,
		`data: {"type":"response.completed","response":{"id":"resp_search","status":"completed","tool_usage":{"web_search":{"num_requests":0}}}}`,
		`data: [DONE]`, "",
	}, "\n\n")})
}

func TestResponsesWSSearchTerminalReplacesInferredUsage(t *testing.T) {
	for _, test := range []struct {
		name, summary string
		quota         int64
	}{
		{"tool only", `"tool_usage":{"web_search":{"num_requests":2}}`, 10000},
		{"zero", `"tool_usage":{"web_search":{"num_requests":0}}`, 0},
		{"invalid", `"tool_usage":{"web_search":{"num_requests":"1"}}`, 0},
		{"终态改为 preview 并重述同项", `"tools":[{"type":"web_search_preview"}],"output":[{"id":"item","type":"web_search_call","status":"completed","action":{"type":"search"}}]`, 5000},
		{"终态只补充不同位置的新项", `"output":[{"type":"message"},{"id":"other","type":"web_search_call","status":"completed","action":{"type":"search"}}]`, 10000},
		{"exact tokens", `"tool_usage":{"web_search":{"num_requests":0}},"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}`, 5},
	} {
		t.Run(test.name, func(t *testing.T) {
			payloads := [][]byte{
				[]byte(`{"type":"response.created","response":{"id":"resp_search","tools":[{"type":"web_search"}],"tool_usage":{"web_search":{"num_requests":9}}}}`),
				[]byte(`{"type":"response.output_item.done","response_id":"resp_search","output_index":0,"item":{"id":"item","type":"web_search_call","status":"completed","action":{"type":"search"}}}`),
				[]byte(`{"type":"response.completed","response":{"id":"resp_search","status":"completed",` + test.summary + `}}`),
			}
			h := newToolUsageEvidenceNativeRelayHarness(t, toolUsageEvidenceNativeProviderFactories()[0].factory, payloads, true)
			toolUsageEvidenceWaitNativeRelayDone(t, h)
			if result := h.attempt.AppliedSettlement; result == nil || result.AppliedFinalQuota != test.quota || h.attempt.RolledBack != (test.quota == 0) {
				t.Fatalf("settlement=%+v rolledBack=%t want=%d", result, h.attempt.RolledBack, test.quota)
			}
			if !h.attempt.Usage.ResponsesSearch.GA {
				t.Fatal("created search declaration lost")
			}
		})
	}
}

func TestStoredResponsesStreamCountsSearchesWithoutSummary(t *testing.T) {
	const tool = `{"type":"web_search"}`
	const first = `{"id":"s1","type":"web_search_call","status":"completed","action":{"type":"search"}}`
	const second = `{"id":"s2","type":"web_search_call","status":"completed","action":{"type":"search"}}`
	const created = `data: {"type":"response.created","response":{"id":"resp_s","status":"in_progress","tools":[` + tool + `]}}` + "\n\n"
	const progress = `data: {"type":"response.in_progress","response":{"id":"resp_s","status":"in_progress","tools":[` + tool + `]}}` + "\n\n"
	const done = `data: {"type":"response.output_item.done","response_id":"resp_s","output_index":0,"item":` + first + `}` + "\n\n"
	const doneSecond = `data: {"type":"response.output_item.done","response_id":"resp_s","output_index":1,"item":` + second + `}` + "\n\n"
	for _, test := range []struct {
		name, stream, output string
		count                int
	}{
		{"created", created + done, first, 1},
		{"in_progress", progress + done, first, 1},
		{"output_item.done", done, first, 1},
		{"终态补充第二项", done, first + "," + second, 2},
		{"两次完成之间补充声明", done + progress + done + doneSecond, "", 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			r, _ := backgroundFixture(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"resp_s","status":"queued","tools":[`+tool+`]}`)
			}, `{"model":"gpt-5","background":true,"tools":[`+tool+`],"input":"hello"}`)
			apiErr, _ := RelayHandler(r)
			require.Nil(t, apiErr)
			waitBackgroundObserver(t, r.c)
			owner, err := model.GetResponseOwner(ctx, "resp_s", 1)
			require.NoError(t, err)
			require.NotNil(t, owner.TaskOwnerID)

			wire := test.stream + `data: {"type":"response.completed","response":{"id":"resp_s","status":"completed","tools":[` + tool + `],"output":[` + test.output + `],"future":9007199254740993}}` + "\n\n"
			task := resumeStoredBackgroundTask(t, owner, wire)
			require.NotNil(t, task.ChargedQuota)
			require.EqualValues(t, 5000*test.count, *task.ChargedQuota)
			billed := backgroundTaskData(task).Evidence.restore().ExtraBilling
			require.Equal(t, test.count, billed[types.APIToolTypeWebSearch].CallCount)
			require.NotContains(t, billed, types.APIToolTypeWebSearchPreview)
		})
	}
}

func TestStoredResponsesSearchStreamIgnoresIntermediateCountWithoutStatus(t *testing.T) {
	sink := &backgroundObservationSink{queue: make(chan []byte, 2)}
	owner := &model.ResponseOwner{ResponseID: "resp_search"}
	var stream storedBackgroundStream
	stream.observe(sink, owner.ResponseID, `data: {"type":"response.created","response":{"id":"resp_search","tools":[{"type":"web_search"}],"tool_usage":{"web_search":{"num_requests":9}}}}`)
	stream.observe(sink, owner.ResponseID, `data: {"type":"response.completed","response":{"id":"resp_search","status":"completed","tool_usage":{"web_search":{"num_requests":2}}}}`)
	sink.Close()
	var merged backgroundObservation
	for raw := range sink.queue {
		var observation backgroundObservation
		if err := json.Unmarshal(raw, &observation); err != nil {
			t.Fatal(err)
		}
		merged.Evidence = captureUsageEvidence(owner.ResponseID, mergeBackgroundUsage(merged.Evidence.restore(), observation.Evidence.restore()))
	}
	if s := merged.Evidence.restore().ResponsesSearch; !s.GA || s.NumRequests == nil || *s.NumRequests != 2 || s.Conflict {
		t.Fatalf("invalid resumed evidence: %+v", s)
	}
}

func TestStoredResponsesResumeRetainsInProgressEvidence(t *testing.T) {
	sink := &backgroundObservationSink{queue: make(chan []byte, 2)}
	var stream storedBackgroundStream
	stream.observe(sink, "resp_a", `data: {"type":"response.in_progress","response":{"id":"resp_a","tools":[{"type":"web_search"}],"usage":{"input_tokens":3,"output_tokens":1},"tool_usage":{"web_search":{"num_requests":9}}}}`)
	stream.observe(sink, "resp_a", `data: {"type":"response.completed","response":{"id":"resp_a","status":"completed","tool_usage":{"web_search":{"num_requests":2}}}}`)
	sink.Close()
	var usage *types.Usage
	for raw := range sink.queue {
		var observation backgroundObservation
		if err := json.Unmarshal(raw, &observation); err != nil {
			t.Fatal(err)
		}
		usage = mergeBackgroundUsage(usage, observation.Evidence.restore())
	}
	if !usage.HasProviderBaseUsage() || usage.PromptTokens != 3 || !usage.ResponsesSearch.GA || usage.ResponsesSearch.Conflict || usage.ResponsesSearch.NumRequests == nil || *usage.ResponsesSearch.NumRequests != 2 {
		t.Fatalf("resume lost or double-counted evidence: %+v", usage)
	}
}

func TestStoredResponsesSearchCountsOnlyOwnedItems(t *testing.T) {
	sink := &backgroundObservationSink{queue: make(chan []byte, 1)}
	var stream storedBackgroundStream
	stream.observe(sink, "resp_a", `data: {"type":"response.output_item.done","response_id":"resp_b","output_index":0,"item":{"id":"unrelated","type":"web_search_call","status":"completed"}}`)
	if len(stream.usage.ExtraBilling) != 0 {
		t.Fatal("unrelated item accepted")
	}
	stream.observe(sink, "resp_a", `data: {"type":"response.output_item.done","response_id":"resp_a","output_index":0,"item":{"id":"s1","type":"web_search_call","status":"completed","action":{"type":"search"}}}`)
	stream.observe(sink, "resp_a", `data: {"type":"response.completed","response":{"id":"resp_a","status":"completed","output":[{"id":"s1","type":"web_search_call","status":"completed","action":{"type":"search"}}],"tool_usage":{"web_search":{"num_requests":1}}}}`)
	var observed backgroundObservation
	if len(sink.queue) != 1 || json.Unmarshal(<-sink.queue, &observed) != nil || observed.Evidence.restore().ExtraBilling[types.APIToolTypeWebSearchPreview].CallCount != 1 {
		t.Fatal("恢复流未正确计入本轮搜索")
	}
}

func TestBackgroundResponsesSearchOnlyUsesFinalCount(t *testing.T) {
	ctx := context.Background()
	r, _ := backgroundFixture(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodPost {
			_, _ = io.WriteString(w, `{"id":"resp_search","status":"queued","tools":[{"type":"web_search"}],"tool_usage":{"web_search":{"num_requests":17}},"output":[{"type":"web_search_call","status":"completed","action":{"type":"search"}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"resp_search","status":"completed","tool_usage":{"web_search":{"num_requests":0}}}`)
	}, `{"model":"gpt-5","background":true,"input":"hello"}`)
	if apiErr, _ := RelayHandler(r); apiErr != nil {
		t.Fatal(apiErr)
	}
	waitBackgroundObserver(t, r.c)
	owner, err := model.GetResponseOwner(ctx, "resp_search", 1)
	if err != nil || owner.TaskOwnerID == nil {
		t.Fatalf("owner=%+v err=%v", owner, err)
	}
	task, err := model.GetBackgroundResponseTask(ctx, *owner.TaskOwnerID)
	if err != nil {
		t.Fatal(err)
	}
	prior := backgroundTaskData(task).Evidence.restore()
	if prior.ResponsesSearch.NumRequests != nil || !prior.ResponsesSearch.GA || len(prior.ExtraBilling) != 1 {
		t.Fatalf("invalid queued snapshot: %+v", prior)
	}
	if err := pollBackgroundResponse(ctx, task); err != nil {
		t.Fatal(err)
	}
	s := backgroundTaskData(task).Evidence.restore().ResponsesSearch
	if !s.GA || s.NumRequests == nil || *s.NumRequests != 0 || s.Conflict || task.SettlementDecision != "cancel" {
		t.Fatalf("persisted summary=%+v decision=%s", s, task.SettlementDecision)
	}
}

func TestBatchResponsesSearchCheckpointSettlesEachItemOnce(t *testing.T) {
	ctx := context.Background()
	_, makeContext := batchFixture(t, func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/files/file-input/content":
			for _, id := range []string{"zero", "paid", "conflict"} {
				fmt.Fprintf(w, `{"custom_id":%q,"method":"POST","url":"/v1/responses","body":{"model":"gpt-5"}}`+"\n", id)
			}
		case "/v1/batches", "/v1/batches/batch-search":
			io.WriteString(w, `{"id":"batch-search","status":"completed","output_file_id":"file-search","error_file_id":"file-later"}`)
		case "/v1/files/file-search/content":
			fmt.Fprintln(w, `{"custom_id":"zero","response":{"status_code":200,"body":{"id":"resp_zero","output":[{"type":"web_search_call","status":"completed","action":{"type":"search"}}],"tool_usage":{"web_search":{"num_requests":0}}}}}`)
			for _, n := range []int{2, 4} {
				fmt.Fprintln(w, `{"custom_id":"paid","response":{"status_code":200,"body":{"id":"resp_paid","tool_usage":{"web_search":{"num_requests":2}}}}}`)
				fmt.Fprintf(w, `{"custom_id":"conflict","response":{"status_code":200,"body":{"id":"resp_conflict","tool_usage":{"web_search":{"num_requests":%d}}}}}`+"\n", n)
			}
		case "/v1/files/file-later/content":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			t.Errorf("unexpected request: %s", req.URL)
		}
	})
	c, rec := makeContext("POST", "/v1/batches", strings.NewReader(`{"input_file_id":"file-input","endpoint":"/v1/responses"}`))
	BatchRelay(c)
	if rec.Code != 200 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	if err := pollOpenAIBatch(ctx, batchTestTask(t)); err != nil {
		t.Fatal(err)
	}
	task := batchTestTask(t)
	data, err := batchData(task)
	if err != nil || len(data.PendingEvidence) != 3 || !data.PendingEvidence["conflict"].Conflict {
		t.Fatalf("checkpoint=%+v err=%v", data.PendingEvidence, err)
	}
	if err := model.DB.Model(task).Update("acceptance_recorded_at", time.Now().Add(-model.BatchTrackingWindow-time.Second).Unix()).Error; err != nil {
		t.Fatal(err)
	}
	if err := pollOpenAIBatch(ctx, batchTestTask(t)); err != nil {
		t.Fatal(err)
	}
	task = batchTestTask(t)
	data, err = batchData(task)
	if err != nil || data.PricedItems != 1 || task.ChargedQuota == nil || *task.ChargedQuota != 10000 {
		t.Fatalf("priced=%d charge=%v err=%v", data.PricedItems, task.ChargedQuota, err)
	}
}
