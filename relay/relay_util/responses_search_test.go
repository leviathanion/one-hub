package relay_util

import (
	"testing"

	"one-api/model"
	"one-api/providers/openai"
	"one-api/types"
)

func TestResponsesSearchStreamCountsDistinctCallsAcrossDeclarations(t *testing.T) {
	const first = `{"id":"s1","type":"web_search_call","status":"completed","action":{"type":"search"}}`
	const second = `{"id":"s2","type":"web_search_call","status":"completed","action":{"type":"search"}}`
	const anonymous = `{"type":"web_search_call","status":"completed","action":{"type":"search"}}`
	const ga = `{"type":"response.in_progress","response":{"id":"resp_a","tools":[{"type":"web_search"}],"tool_usage":{"web_search":{"num_requests":9}}}}`
	const preview = `{"type":"response.queued","response":{"id":"resp_a","tools":[{"type":"web_search_preview"}]}}`
	const done = `{"type":"response.output_item.done","response_id":"resp_a","item":` + first + `}`
	const repeatGA = `{"type":"response.completed","response":{"id":"resp_a","tools":[{"type":"web_search"}],"output":[` + first + `]}}`
	const repeatMixed = `{"type":"response.completed","response":{"id":"resp_a","tools":[{"type":"web_search"},{"type":"web_search_preview"}],"output":[` + first + `]}}`
	const distinct = `{"type":"response.completed","response":{"id":"resp_a","tools":[{"type":"web_search_preview"}],"output":[` + second + `]}}`
	const summary = `{"type":"response.completed","response":{"id":"resp_a","tool_usage":{"web_search":{"num_requests":1}}}}`
	for _, test := range []struct {
		name   string
		frames []string
		want   int64
	}{
		{"处理中的声明用于断流结算", []string{ga, done}, 5000},
		{"处理中的声明用于终态汇总", []string{ga, done, summary}, 5000},
		{"终态补充 preview 并重述同一项", []string{ga, done, repeatMixed}, 12500},
		{"排队声明 preview 后终态改为 GA", []string{preview, done, repeatGA}, 12500},
		{"终态只给出另一项", []string{ga, done, distinct}, 25000},
		{"无身份的完成项和终态按累计数合并", []string{
			`{"type":"response.output_item.done","item":` + anonymous + `}`,
			`{"type":"response.completed","response":{"output":[` + anonymous + `]}}`,
		}, 12500},
	} {
		t.Run(test.name, func(t *testing.T) {
			q := componentTestQuota(t)
			q.modelName = "gpt-4o"
			model.PricingInstance.Prices[q.modelName] = &model.Price{Model: q.modelName, Type: model.TokensPriceType}
			handler := &openai.OpenAIResponsesStreamHandler{Usage: &types.Usage{}}
			for _, frame := range test.frames {
				if err := handler.ObserveResponsesEvent("data: " + frame); err != nil {
					t.Fatal(err)
				}
			}
			if got := q.EvaluateProviderUsage(handler.Usage); got.FinalQuota != test.want || len(q.extraBillingData) != 1 {
				t.Fatalf("搜索扣费 %d，预期 %d，明细 %+v", got.FinalQuota, test.want, q.extraBillingData)
			}
		})
	}
}

func TestResponsesSearchSummaryPricesOnlyProvenRequests(t *testing.T) {
	const ga = `[{"type":"web_search"}]`
	const preview = `[{"type":"web_search_preview_2025_03_11"}]`
	const mixed = `[{"type":"web_search"},{"type":"web_search_preview"}]`
	for _, test := range []struct {
		name, model, tools, count string
		want                      int64
	}{
		{"GA lower than inferred", "gpt-4o", ga, "1", 5000},
		{"preview higher than inferred", "gpt-4o", preview, "4", 50000},
		{"same rates without declaration", "gpt-5", `[]`, "2", 10000},
		{"same rates with mixed tools", "gpt-5", mixed, "2", 10000},
		{"different rates without declaration", "gpt-4o", `[]`, "2", 0},
		{"different rates with mixed tools", "gpt-4o", mixed, "2", 0},
		{"explicit zero", "gpt-4o", ga, "0", 0},
		{"negative", "gpt-5", ga, "-1", 0},
		{"string", "gpt-5", ga, `"2"`, 0},
		{"null", "gpt-5", ga, `null`, 0},
		{"fractional", "gpt-5", ga, `1.5`, 0},
		{"overflow", "gpt-5", ga, `999999999999999999999`, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			q := componentTestQuota(t)
			q.modelName = test.model
			model.PricingInstance.Prices[test.model] = &model.Price{Model: test.model, Type: model.TokensPriceType}
			var response types.OpenAIResponsesResponses
			if err := response.DecodeCapturedProviderJSON([]byte(`{"tools":` + test.tools + `,"tool_usage":{"web_search":{"num_requests":` + test.count + `}}}`)); err != nil {
				t.Fatal(err)
			}
			u := &types.Usage{}
			types.ApplyResponsesExtraBilling(&response, u)
			types.ApplyResponsesExtraBilling(&response, u)
			u.SetProviderExtraBilling(types.APIToolTypeWebSearch, "medium", 2)
			u.IncProviderExtraBilling(types.APIToolTypeWebSearchPreview, "high")
			decision := q.EvaluateProviderUsage(u)
			if decision.FinalQuota != test.want || decision.Confirm != (test.want > 0) || len(q.extraBillingData) > 1 {
				t.Fatalf("decision=%+v billed=%+v want=%d", decision, q.extraBillingData, test.want)
			}
			if test.want == 0 && test.count != "0" && !q.billingDiagnostics["responses_web_search_conflict"] && !q.billingDiagnostics["responses_web_search_price_ambiguous"] {
				t.Fatalf("missing search diagnostic: %+v", q.billingDiagnostics)
			}
		})
	}
}

func TestResponsesSearchSummaryPreservesContextSize(t *testing.T) {
	q := componentTestQuota(t)
	q.modelName = "gpt-4o"
	model.PricingInstance.Prices[q.modelName] = &model.Price{Model: q.modelName, Type: model.TokensPriceType}
	var response types.OpenAIResponsesResponses
	if err := response.DecodeCapturedProviderJSON([]byte(`{
		"status":"completed","tools":[{"type":"web_search","search_context_size":"high"}],
		"output":[{"id":"s1","type":"web_search_call","status":"completed","action":{"type":"search"}}],
		"tool_usage":{"web_search":{"num_requests":2}}
	}`)); err != nil {
		t.Fatal(err)
	}
	usage := &types.Usage{}
	types.ApplyResponsesExtraBilling(&response, usage)
	got := q.EvaluateProviderUsage(usage)
	wanted := ExtraBillingData{ServiceType: types.APIToolTypeWebSearch, Type: "high", CallCount: 2, Price: 0.01}
	billed, _ := q.GetLogMeta(usage)["extra_billing"].(map[string]ExtraBillingData)
	if got.FinalQuota != 10000 || len(billed) != 1 || billed[wanted.ServiceType] != wanted {
		t.Fatalf("搜索汇总只应覆盖次数，扣费 %d，明细 %+v", got.FinalQuota, billed)
	}

	q.EvaluateProviderUsage(&types.Usage{})
	if _, ok := q.GetLogMeta(nil)["extra_billing"]; ok {
		t.Fatal("无额外用量时保留了上一次的搜索明细")
	}
}

func TestResponsesSearchLateDeclarationKeepsOnlyTrustedCounts(t *testing.T) {
	for _, tc := range []struct {
		name              string
		preview, ga, want int
	}{
		{"terminal only declaration", 2, 0, 2},
		{"terminal reports more items", 1, 3, 3},
		{"stream reports more items", 3, 1, 3},
		{"untrusted preview", 0, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := componentTestQuota(t)
			// 选择 GA 与 preview 单价不同的模型，同时核对归类与次数。
			q.modelName = "gpt-4o"
			model.PricingInstance.Prices[q.modelName] = &model.Price{Model: q.modelName, Type: model.TokensPriceType}
			u := &types.Usage{ResponsesSearch: types.ResponsesSearchEvidence{GA: true}}
			if tc.preview > 0 {
				u.SetProviderExtraBilling(types.APIToolTypeWebSearchPreview, "medium", tc.preview)
			} else {
				u.IncExtraBilling(types.APIToolTypeWebSearchPreview, "medium")
			}
			if tc.ga > 0 {
				u.SetProviderExtraBilling(types.APIToolTypeWebSearch, "high", tc.ga)
			}
			for range 2 {
				got := q.EvaluateProviderUsage(u)
				if got.FinalQuota != int64(5000*tc.want) || u.ExtraBilling[types.APIToolTypeWebSearch].CallCount != tc.want || u.ResponsesSearch.NumRequests != nil {
					t.Fatalf("搜索推断被重复计算或变成上游汇总 %+v %+v", got, u)
				}
			}
		})
	}
}

func TestResponsesSearchLateDeclarationRetainsItemConflict(t *testing.T) {
	q := componentTestQuota(t)
	u := &types.Usage{ResponsesSearch: types.ResponsesSearchEvidence{GA: true}}
	u.IncProviderExtraBilling(types.APIToolTypeWebSearchPreview, "medium")
	u.MarkExtraBillingConflict(types.APIToolTypeWebSearch)
	if got := q.EvaluateProviderUsage(u); got.Confirm || got.FinalQuota != 0 || !q.billingDiagnostics["responses_web_search_conflict"] {
		t.Fatalf("终态的搜索身份冲突未阻止临时计数结算 %+v", got)
	}
}

func TestResponsesSearchConflictKeepsTokensAndImages(t *testing.T) {
	for _, conflict := range []string{"invalid", "contradictory", "identity"} {
		t.Run(conflict, func(t *testing.T) {
			q := componentTestQuota(t)
			u := &types.Usage{PromptTokens: 2, TotalTokens: 2}
			u.MarkProviderReported()
			u.SetProviderExtraBilling(types.APIToolTypeImageGeneration, "gpt-image-1-mini|low|1024x1024|0", 1)
			want := q.EvaluateProviderUsage(u)
			u.IncProviderExtraBilling(types.APIToolTypeWebSearch, "medium")
			observe := func(count string) {
				var r types.OpenAIResponsesResponses
				if err := r.DecodeCapturedProviderJSON([]byte(`{"tools":[{"type":"web_search"}],"tool_usage":{"web_search":{"num_requests":` + count + `}}}`)); err != nil {
					t.Fatal(err)
				}
				types.ApplyResponsesExtraBilling(&r, u)
			}
			observe("2")
			switch conflict {
			case "invalid":
				observe("false")
			case "contradictory":
				observe("0")
			case "identity":
				u.MarkExtraBillingConflict(types.APIToolTypeWebSearchPreview)
			}
			got := q.EvaluateProviderUsage(u)
			if !got.Confirm || got.FinalQuota != want.FinalQuota || !q.billingDiagnostics["responses_web_search_conflict"] {
				t.Fatalf("conflict affected independent charges: %+v want %+v", got, want)
			}
		})
	}
}
