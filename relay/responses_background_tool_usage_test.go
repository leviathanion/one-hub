package relay

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"one-api/common/providerresponse"
	commonresponses "one-api/common/responses"
	"one-api/model"
	"one-api/relay/relay_util"
	"one-api/types"
)

func TestBackgroundToolSnapshotsSettleOnce(t *testing.T) {
	r, _ := backgroundFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_tools_bg","status":"queued"}`)
	}, `{"model":"gpt-5","background":true,"input":"hello"}`)
	model.PricingInstance.Prices["gpt-5"] = &model.Price{Model: "gpt-5", Type: model.TokensPriceType, Input: 1, Output: 1}
	if apiErr, done := RelayHandler(r); apiErr != nil || !done {
		t.Fatalf("create err=%v done=%v", apiErr, done)
	}
	waitBackgroundObserver(t, r.c)
	owner, err := model.GetResponseOwner(context.Background(), "resp_tools_bg", 1)
	if err != nil || owner.TaskOwnerID == nil {
		t.Fatalf("owner=%+v err=%v", owner, err)
	}
	task, err := model.GetBackgroundResponseTask(context.Background(), *owner.TaskOwnerID)
	if err != nil {
		t.Fatal(err)
	}
	var response types.OpenAIResponsesResponses
	if err := json.Unmarshal([]byte(`{"id":"resp_tools_bg","status":"in_progress","model":"gpt-5","tools":[{"type":"web_search","search_context_size":"high"}],"output":[{"id":"ws_1","type":"web_search_call","status":"completed","action":{"type":"search"}}],"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}`), &response); err != nil {
		t.Fatal(err)
	}
	key := types.BuildExtraBillingKey(types.APIToolTypeWebSearch, "high")
	for i := 0; i < 2; i++ {
		observeBackgroundTask(context.Background(), task, &response, nil)
		if got := backgroundTaskData(task).Evidence.restore().ExtraBilling[key].CallCount; got != 1 {
			t.Fatalf("snapshot %d tool count=%d", i, got)
		}
	}
	baseline := &types.Usage{}
	commonresponses.ApplyResponsesUsage(baseline, &response)
	quota, err := relay_util.NewPricedQuota(backgroundTaskContext(context.Background(), task, backgroundTaskData(task)), "gpt-5", 0)
	if err != nil {
		t.Fatal(err)
	}
	expected := quota.EvaluateProviderUsage(baseline)
	if !expected.Confirm || expected.FinalQuota <= 0 {
		t.Fatalf("invalid pricing fixture: %+v", expected)
	}
	response.Status = "completed"
	observeBackgroundTask(context.Background(), task, &response, nil)
	if task.ChargedQuota == nil || *task.ChargedQuota != expected.FinalQuota {
		t.Fatalf("charge=%v want=%d", task.ChargedQuota, expected.FinalQuota)
	}
	var before, after model.User
	if err := model.DB.First(&before, 1).Error; err != nil {
		t.Fatal(err)
	}
	observeBackgroundTask(context.Background(), task, &response, nil)
	if err := model.DB.First(&after, 1).Error; err != nil {
		t.Fatal(err)
	}
	if before.Quota != after.Quota || before.UsedQuota != after.UsedQuota {
		t.Fatalf("duplicate terminal changed balance: before=%+v after=%+v", before, after)
	}
}

func resumeStoredBackgroundTask(t *testing.T, owner *model.ResponseOwner, wire string) *model.Task {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses/"+owner.ResponseID+"?stream=true&starting_after=0", nil)
	enableResponsesTestDeadline(c)
	res := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire))}
	require.Nil(t, responseStoredLifecycleClient(c, res, owner, providerresponse.Policy{Operation: providerresponse.OperationResponsesRetrieve, DataPath: providerresponse.DataPathExactWire, BodyUnmodified: true}))
	waitBackgroundObserver(t, c)
	require.Equal(t, wire, rec.Body.String())
	task, err := model.GetBackgroundResponseTask(context.Background(), *owner.TaskOwnerID)
	require.NoError(t, err)
	return task
}

func TestBackgroundResumedImageReplacesPolledPrice(t *testing.T) {
	const tool = `{"type":"image_generation","model":"gpt-image-1-mini","quality":"auto","size":"auto","partial_images":2}`
	const output = `{"type":"image_generation_call","id":"img_1","status":"completed","quality":"low","size":"1024x1024"}`
	const head = `{"id":"resp_test","model":"gpt-5","tools":[` + tool + `]`
	const created = `data: {"type":"response.created","response":` + head + `,"status":"in_progress"}}` + "\n\n"
	const inprogress = head + `,"status":"in_progress","output":[` + output + `]}`
	const resumed = `data: {"type":"response.image_generation_call.partial_image","response_id":"resp_test","item_id":"img_1","output_index":0,"partial_image_index":0,"extension":{"unknown":1e999}}` + "\n\n" +
		`data: {"type":"response.output_item.done","response_id":"resp_test","output_index":0,"item":` + output + `}` + "\n\n" +
		`data: {"type":"response.completed","response":` + head + `,"status":"completed","output":[` + output + `]}}` + "\n\n"
	charge := func(poll bool, wire string) int64 {
		t.Helper()
		ctx := context.Background()
		r, _ := backgroundFixture(t, func(w http.ResponseWriter, req *http.Request) {
			if req.Method == "POST" {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, created)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, inprogress)
		}, `{"model":"gpt-5","stream":true,"background":true,"input":"hello","tools":[`+tool+`]}`)
		apiErr, _ := RelayHandler(r)
		require.Nil(t, apiErr)
		waitBackgroundObserver(t, r.c)
		owner, err := model.GetResponseOwner(ctx, "resp_test", 1)
		require.NoError(t, err)
		require.NotNil(t, owner.TaskOwnerID)
		if poll {
			task, err := model.GetBackgroundResponseTask(ctx, *owner.TaskOwnerID)
			require.NoError(t, err)
			require.NoError(t, pollBackgroundResponse(ctx, task))
			require.Equal(t, 1, backgroundTaskData(task).Evidence.ExtraBilling["image_generation|gpt-image-1-mini|low|1024x1024|0"].CallCount)
			require.NotContains(t, string(task.Data), "img_1")
		}
		task := resumeStoredBackgroundTask(t, owner, wire)
		require.NotNil(t, task.ChargedQuota)
		evidence := backgroundTaskData(task).Evidence
		if task.Status == model.TaskStatusFailure {
			require.Empty(t, evidence.ExtraBilling)
			return *task.ChargedQuota
		}
		require.Len(t, evidence.ExtraBilling, 1)
		const key = "image_generation|gpt-image-1-mini|low|1024x1024|1"
		require.Equal(t, 1, evidence.ExtraBilling[key].CallCount)
		require.True(t, evidence.ProviderExtra[key])
		require.Positive(t, *task.ChargedQuota)
		return *task.ChargedQuota
	}
	want := charge(false, resumed)
	require.Equal(t, want, charge(true, resumed))
	// done 已确认图片，成功终态可以省略 output。
	omitted := strings.Replace(resumed, `,"output":[`+output+`]`, "", 1)
	require.Equal(t, want, charge(true, created+omitted))
	require.Zero(t, charge(true, `data: {"type":"response.failed","response":{"id":"resp_test","status":"failed"}}`+"\n\n"))
}

func TestBackgroundResumeDefersSettlementUntilPoll(t *testing.T) {
	const imageResponse = `{"id":"resp_test","status":"completed","tools":[{"type":"image_generation","model":"gpt-image-1-mini"}],"output":[{"id":"img_1","type":"image_generation_call","status":"completed","quality":"low","size":"1024x1024"}]}`
	for _, tc := range []struct {
		name, wire, poll, key string
	}{
		{
			name: "image tracker limit",
			wire: `data: {"type":"response.image_generation_call.partial_image","item_id":"` + strings.Repeat("a", 257) + `","partial_image_index":0}` + "\n\n" +
				`data: {"type":"response.completed","response":` + imageResponse + `}` + "\n\n",
			poll: imageResponse, key: "image_generation|gpt-image-1-mini|low|1024x1024|0",
		},
		{
			name: "complete search before unterminated SSE",
			wire: `data: {"type":"response.in_progress","response":{"id":"resp_test","tools":[{"type":"web_search"}]}}` + "\n\n" +
				`data: {"type":"response.output_item.done","item":{"id":"s1","type":"web_search_call","status":"completed","action":{"type":"search"}}}` + "\n\n" +
				`data: {"type":"response.completed","response":{"id":"resp_test","status":"completed","tool_usage":{"web_search":{"num_requests":3}}}}` + "\n",
			poll: `{"id":"resp_test","status":"completed"}`, key: types.APIToolTypeWebSearch,
		},
		{
			name: "search done before EOF",
			wire: `data: {"type":"response.in_progress","response":{"id":"resp_test","tools":[{"type":"web_search"}]}}` + "\n\n" +
				`data: {"type":"response.output_item.done","item":{"id":"s1","type":"web_search_call","status":"completed","action":{"type":"search"}}}` + "\n\n",
			poll: `{"id":"resp_test","status":"completed"}`, key: types.APIToolTypeWebSearch,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, _ := backgroundFixture(t, func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if req.Method == http.MethodPost {
					_, _ = io.WriteString(w, `{"id":"resp_test","status":"queued"}`)
					return
				}
				_, _ = io.WriteString(w, tc.poll)
			}, `{"model":"gpt-5","background":true,"input":"hello"}`)
			apiErr, _ := RelayHandler(r)
			require.Nil(t, apiErr)
			waitBackgroundObserver(t, r.c)
			owner, err := model.GetResponseOwner(ctx, "resp_test", 1)
			require.NoError(t, err)
			task := resumeStoredBackgroundTask(t, owner, tc.wire)
			require.Equal(t, model.TaskProviderStateAccepted, task.ProviderState)
			require.Nil(t, task.ChargedQuota)
			require.NoError(t, pollBackgroundResponse(ctx, task))
			require.NotNil(t, task.ChargedQuota)
			require.Positive(t, *task.ChargedQuota)
			require.Equal(t, 1, backgroundTaskData(task).Evidence.ExtraBilling[tc.key].CallCount)
		})
	}
}

func TestBackgroundImageSnapshotReplacesPreviousVariants(t *testing.T) {
	const original = "gpt-image-1-mini|low|1024x1024|0"
	const refined = "gpt-image-1-mini|low|1024x1024|1"
	poll := &types.Usage{PromptTokens: 10}
	poll.MarkProviderReported()
	poll.IncProviderExtraBilling(types.APIToolTypeWebSearch, "medium")
	poll.SetProviderExtraBilling(types.APIToolTypeImageGeneration, original, 2)
	resumed := &types.Usage{}
	resumed.IncProviderExtraBilling(types.APIToolTypeImageGeneration, original)
	resumed.IncProviderExtraBilling(types.APIToolTypeImageGeneration, refined)

	usage := mergeBackgroundUsage(poll, resumed)
	usage = mergeBackgroundUsage(usage, resumed)
	require.Equal(t, 10, usage.PromptTokens)
	require.Equal(t, 1, usage.ExtraBilling[types.APIToolTypeWebSearch].CallCount)
	for key, billing := range resumed.ExtraBilling {
		require.Equal(t, billing, usage.ExtraBilling[key])
		require.True(t, usage.HasProviderExtraBilling(key))
	}
	require.Equal(t, 2, poll.ExtraBilling[types.BuildExtraBillingKey(types.APIToolTypeImageGeneration, original)].CallCount)
}
