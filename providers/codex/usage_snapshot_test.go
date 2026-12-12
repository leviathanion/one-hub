package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"one-api/common/cache"
	"one-api/common/config"
	"one-api/common/logger"
	"one-api/common/requester"
	"one-api/model"

	"gorm.io/gorm"
)

func TestNormalizeUsageSnapshotClassifiesCanonicalWindowsAndKeepsUnknownCustom(t *testing.T) {
	credentials := &OAuth2Credentials{AccountID: "acct-from-creds"}
	body := []byte(`{
		"plan_type": "pro",
		"user_id": "user-123",
		"rate_limit": {
			"allowed": true,
			"limit_reached": false,
			"primary_window": {
				"used_percent": 25,
				"limit_window_seconds": 18000,
				"reset_after_seconds": 1800
			},
			"secondary_window": {
				"used": 9,
				"limit": 10,
				"limit_window_seconds": 43200,
				"reset_after_seconds": 7200
			}
		}
	}`)

	before := time.Now().Unix()
	snapshot, err := normalizeUsageSnapshot(42, credentials, http.StatusOK, body)
	after := time.Now().Unix()
	if err != nil {
		t.Fatalf("expected normalization to succeed, got %v", err)
	}

	if snapshot.ChannelID != 42 {
		t.Fatalf("expected channel id to be preserved, got %d", snapshot.ChannelID)
	}
	if snapshot.Account == nil || snapshot.Account.UserID != "user-123" {
		t.Fatalf("expected payload account data, got %+v", snapshot.Account)
	}
	if snapshot.Account.AccountID != "acct-from-creds" {
		t.Fatalf("expected credentials account id fallback, got %+v", snapshot.Account)
	}
	if len(snapshot.Windows) != 2 {
		t.Fatalf("expected two normalized windows, got %+v", snapshot.Windows)
	}

	fiveHourWindow := snapshot.Windows[0]
	if fiveHourWindow.WindowKey != "five_hour" || fiveHourWindow.Label != "5h" {
		t.Fatalf("expected primary window to classify as 5h, got %+v", fiveHourWindow)
	}
	if !optionalFloat64Equals(fiveHourWindow.UsedPercent, 25) || !optionalFloat64Equals(fiveHourWindow.UsageRatio, 0.25) {
		t.Fatalf("expected percentage-based usage normalization, got %+v", fiveHourWindow)
	}
	if fiveHourWindow.ResetsInSeconds != 1800 {
		t.Fatalf("expected reset_after_seconds fallback, got %+v", fiveHourWindow)
	}
	if fiveHourWindow.ResetsAt < before+1795 || fiveHourWindow.ResetsAt > after+1805 {
		t.Fatalf("expected computed reset timestamp near now+1800, got %d", fiveHourWindow.ResetsAt)
	}

	customWindow := snapshot.Windows[1]
	if customWindow.WindowKey != "custom" || customWindow.Label != "Secondary" {
		t.Fatalf("expected unknown duration to stay custom, got %+v", customWindow)
	}
	if customWindow.Used == nil || *customWindow.Used != 9 {
		t.Fatalf("expected used value to be preserved, got %+v", customWindow)
	}
	if customWindow.Limit == nil || *customWindow.Limit != 10 {
		t.Fatalf("expected limit value to be preserved, got %+v", customWindow)
	}
	if customWindow.Remaining == nil || *customWindow.Remaining != 1 {
		t.Fatalf("expected remaining to be derived from used/limit, got %+v", customWindow)
	}
	if !optionalFloat64Equals(customWindow.UsageRatio, 0.9) {
		t.Fatalf("expected ratio from absolute used/limit, got %+v", customWindow)
	}
}

func TestNormalizeUsageSnapshotPreservesUnknownWindowMetrics(t *testing.T) {
	body := []byte(`{
		"plan_type": "pro",
		"rate_limit": {
			"primary_window": {
				"limit_window_seconds": 18000,
				"reset_after_seconds": 1800
			}
		}
	}`)

	snapshot, err := normalizeUsageSnapshot(42, nil, http.StatusOK, body)
	if err != nil {
		t.Fatalf("expected normalization to succeed, got %v", err)
	}

	fiveHourWindow := getCodexUsageWindowFromSlice(snapshot.Windows, "five_hour")
	if fiveHourWindow == nil {
		t.Fatalf("expected canonical 5h window, got %+v", snapshot.Windows)
	}
	if fiveHourWindow.UsedPercent != nil || fiveHourWindow.UsageRatio != nil {
		t.Fatalf("expected unknown metrics to stay absent instead of 0, got %+v", fiveHourWindow)
	}
}

func TestNormalizeUsageSnapshotKeepsExplicitZeroUsage(t *testing.T) {
	body := []byte(`{
		"plan_type": "pro",
		"rate_limit": {
			"primary_window": {
				"used_percent": 0,
				"limit_window_seconds": 18000
			},
			"secondary_window": {
				"used": 0,
				"limit": 10,
				"limit_window_seconds": 604800
			}
		}
	}`)

	snapshot, err := normalizeUsageSnapshot(42, nil, http.StatusOK, body)
	if err != nil {
		t.Fatalf("expected normalization to succeed, got %v", err)
	}

	fiveHourWindow := getCodexUsageWindowFromSlice(snapshot.Windows, "five_hour")
	if fiveHourWindow == nil || !optionalFloat64Equals(fiveHourWindow.UsedPercent, 0) || !optionalFloat64Equals(fiveHourWindow.UsageRatio, 0) {
		t.Fatalf("expected explicit 0%% usage to remain known, got %+v", fiveHourWindow)
	}

	weeklyWindow := getCodexUsageWindowFromSlice(snapshot.Windows, "weekly")
	if weeklyWindow == nil || !optionalFloat64Equals(weeklyWindow.UsedPercent, 0) || !optionalFloat64Equals(weeklyWindow.UsageRatio, 0) {
		t.Fatalf("expected derived 0%% usage to remain known, got %+v", weeklyWindow)
	}
}

func TestNormalizeUsageSnapshotHandlesPrimaryOnlyWeeklyLimit(t *testing.T) {
	body := []byte(`{
		"plan_type": "pro",
		"rate_limit": {
			"primary_window": {
				"used": 10,
				"limit": 10,
				"resets_in_seconds": 300
			}
		}
	}`)

	snapshot, err := normalizeUsageSnapshot(42, nil, http.StatusOK, body)
	if err != nil {
		t.Fatalf("expected normalization to succeed, got %v", err)
	}

	weeklyWindow := getCodexUsageWindowFromSlice(snapshot.Windows, "weekly")
	if weeklyWindow == nil || weeklyWindow.WindowSeconds != 0 || weeklyWindow.Label != "7d" {
		t.Fatalf("expected primary-only window without duration to stay usable as weekly, got %+v", snapshot.Windows)
	}
	if snapshot.LimitReached == nil || !*snapshot.LimitReached || snapshot.Allowed == nil || *snapshot.Allowed {
		t.Fatalf("expected exhausted weekly-only window to mark snapshot limited, got allowed=%v limit=%v", snapshot.Allowed, snapshot.LimitReached)
	}
}

func TestNormalizeUsageSnapshotHandlesSecondaryOnlyFiveHourLimit(t *testing.T) {
	body := []byte(`{
		"plan_type": "pro",
		"rate_limit": {
			"secondary_window": {
				"used_percent": 52,
				"resets_in_seconds": 600
			}
		}
	}`)

	snapshot, err := normalizeUsageSnapshot(42, nil, http.StatusOK, body)
	if err != nil {
		t.Fatalf("expected normalization to succeed, got %v", err)
	}

	fiveHourWindow := getCodexUsageWindowFromSlice(snapshot.Windows, "five_hour")
	if fiveHourWindow == nil || fiveHourWindow.WindowSeconds != 0 || fiveHourWindow.Label != "5h" {
		t.Fatalf("expected secondary-only window without duration to stay usable as 5h, got %+v", snapshot.Windows)
	}
	if snapshot.LimitReached == nil || *snapshot.LimitReached || snapshot.Allowed == nil || !*snapshot.Allowed {
		t.Fatalf("expected non-exhausted 5h-only window to mark snapshot allowed, got allowed=%v limit=%v", snapshot.Allowed, snapshot.LimitReached)
	}
}

func TestNormalizeUsageSnapshotPreservesUnknownLimitState(t *testing.T) {
	body := []byte(`{
		"plan_type": "pro",
		"rate_limit": {
			"primary_window": {
				"resets_in_seconds": 300
			}
		}
	}`)

	snapshot, err := normalizeUsageSnapshot(42, nil, http.StatusOK, body)
	if err != nil {
		t.Fatalf("expected normalization to succeed, got %v", err)
	}
	if snapshot.Allowed != nil || snapshot.LimitReached != nil {
		t.Fatalf("expected missing usage metrics to keep global state unknown, got allowed=%v limit=%v", snapshot.Allowed, snapshot.LimitReached)
	}
}

func TestUsageDetailSeparatesAdditionalRateLimitsFromPreview(t *testing.T) {
	snapshot, err := normalizeUsageSnapshot(42, nil, http.StatusOK, []byte(`{
		"rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":18000}},
		"rate_limit_reached_type":{"type":"workspace_member_usage_limit_reached","other":"private"},
		"additional_rate_limits":[
			{"limit_name":"Spark","metered_feature":"codex_spark","rate_limit":{
				"allowed":true,"limit_reached":false,
				"primary_window":{"used_percent":0,"limit_window_seconds":900,"reset_at":12345},
				"secondary_window":{"used":3,"limit":4,"limit_window_seconds":604800}
			}},
			{"limit_name":"broken","rate_limit":{"primary_window":"invalid"}},
			{"limit_name":"Review","rate_limit":{"secondary_window":{"used_percent":100}}},
			{"metered_feature":"other","rate_limit":{"primary_window":{"used_percent":"NaN"}}}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.RateLimitReachedType != "workspace_member_usage_limit_reached" || len(snapshot.AdditionalRateLimits) != 3 {
		t.Fatalf("unexpected detail: %+v", snapshot)
	}
	spark, review, other := snapshot.AdditionalRateLimits[0], snapshot.AdditionalRateLimits[1], snapshot.AdditionalRateLimits[2]
	if spark.LimitName != "Spark" || spark.MeteredFeature != "codex_spark" || spark.Allowed == nil || !*spark.Allowed || spark.LimitReached == nil || *spark.LimitReached || len(spark.Windows) != 2 {
		t.Fatalf("unexpected feature state: %+v", spark)
	}
	if spark.Windows[0].WindowSeconds != 900 || spark.Windows[0].ResetsAt != 12345 || !optionalFloat64Equals(spark.Windows[0].UsageRatio, 0) ||
		spark.Windows[1].WindowKey != "weekly" || !optionalFloat64Equals(spark.Windows[1].UsageRatio, 0.75) {
		t.Fatalf("lost custom or weekly window: %+v", spark.Windows)
	}
	if review.LimitReached == nil || !*review.LimitReached || other.Allowed != nil || other.LimitReached != nil {
		t.Fatalf("independent usage states were lost: %+v, %+v", review, other)
	}
	if _, err := json.Marshal(snapshot); err != nil {
		t.Fatalf("invalid optional metric broke the detail response: %v", err)
	}
	preview := BuildUsagePreview(snapshot)
	if preview.Allowed == nil || *preview.Allowed || len(preview.Windows) != 1 || !optionalFloat64Equals(preview.Windows[0].UsedPercent, 100) {
		t.Fatalf("additional limits changed the main preview: %+v", preview)
	}
	encoded, err := json.Marshal(preview)
	if err != nil || strings.Contains(string(encoded), "additional_rate_limits") || strings.Contains(string(encoded), "rate_limit_reached_type") {
		t.Fatalf("preview exposed detail-only fields: %s, %v", encoded, err)
	}
}

func TestUsageDetailKeepsInvalidMetricsAndMissingFeatureDurationsUnknown(t *testing.T) {
	snapshot, err := normalizeUsageSnapshot(42, nil, http.StatusOK, []byte(`{
		"rate_limit":{"primary_window":{"used_percent":25},"secondary_window":{"used_percent":10}},
		"additional_rate_limits":[
			{"limit_name":"Spark","rate_limit":{
				"primary_window":{"used_percent":"unknown","used":-1,"limit":50},"secondary_window":{"used_percent":{},"used":-3,"limit":1}
			}},
			{"limit_name":"Review","rate_limit":{"primary_window":{"used_percent":"0","limit_window_seconds":18000}}}
		]
	}`))
	if err != nil || len(snapshot.AdditionalRateLimits) != 2 || len(snapshot.Windows) != 2 {
		t.Fatalf("unexpected detail: %+v, %v", snapshot, err)
	}
	if snapshot.Windows[0].WindowKey != "weekly" || snapshot.Windows[1].WindowKey != "five_hour" {
		t.Fatalf("main limit lost its legacy roles: %+v", snapshot.Windows)
	}
	spark, review := snapshot.AdditionalRateLimits[0], snapshot.AdditionalRateLimits[1]
	if spark.Allowed != nil || spark.LimitReached != nil || len(spark.Windows) != 2 {
		t.Fatalf("invalid metrics inferred a feature status: %+v", spark)
	}
	for i, label := range []string{"Primary", "Secondary"} {
		window := spark.Windows[i]
		if window.WindowKey != "custom" || window.Label != label || window.UsedPercent != nil || window.UsageRatio != nil {
			t.Fatalf("invented a duration or metric for %s: %+v", label, window)
		}
	}
	if len(review.Windows) != 1 || review.Windows[0].WindowKey != "five_hour" || !optionalFloat64Equals(review.Windows[0].UsageRatio, 0) || review.Allowed == nil || !*review.Allowed {
		t.Fatalf("explicit duration and zero must remain known: %+v", review)
	}
}

func TestUsageDetailRejectsUnrepresentableFeaturePercentages(t *testing.T) {
	snapshot, err := normalizeUsageSnapshot(42, nil, http.StatusOK, []byte(`{
		"rate_limit":{"primary_window":{"used_percent":25}},
		"additional_rate_limits":[
			{"limit_name":"overflow","rate_limit":{"primary_window":{"used_percent":1e999}}},
			{"limit_name":"derived","rate_limit":{"primary_window":{"used":1e308,"limit":1}}},
			{"limit_name":"negative","rate_limit":{"primary_window":{"used_percent":-1}}}
		]
	}`))
	if err != nil || len(snapshot.Windows) != 1 || !optionalFloat64Equals(snapshot.Windows[0].UsedPercent, 25) {
		t.Fatalf("lost main usage: %+v, %v", snapshot, err)
	}
	if len(snapshot.AdditionalRateLimits) != 3 || snapshot.AdditionalRateLimits[0].LimitName != "overflow" {
		t.Fatalf("无效百分比导致限额项丢失，得到 %+v", snapshot.AdditionalRateLimits)
	}
	for _, limit := range snapshot.AdditionalRateLimits {
		if len(limit.Windows) != 1 || limit.Windows[0].UsedPercent != nil || limit.Windows[0].UsageRatio != nil {
			t.Fatalf("invalid percentage retained: %+v", limit)
		}
	}
	if _, err := json.Marshal(snapshot); err != nil {
		t.Fatal(err)
	}
}

func TestUsageWindowMetricsFailIndependently(t *testing.T) {
	for _, value := range []string{"1e999", `"1e999"`} {
		limit := `{"allowed":true,
			"primary_window":{"used_percent":` + value + `,"limit_window_seconds":18000.0,"reset_at":"12345.9"},
			"secondary_window":{"used_percent":31,"limit_window_seconds":"604800","reset_at":12345.9}
		}`
		body := `{"rate_limit":` + limit + `,"additional_rate_limits":[{"limit_name":"Review","rate_limit":` + limit + `}]}`
		snapshot, err := normalizeUsageSnapshot(42, nil, http.StatusOK, []byte(body))
		if err != nil || len(snapshot.AdditionalRateLimits) != 1 {
			t.Fatalf("百分比 %s 导致限额丢失，得到 %+v，错误 %v", value, snapshot, err)
		}
		review := snapshot.AdditionalRateLimits[0]
		if review.LimitName != "Review" || review.Allowed == nil || !*review.Allowed || snapshot.Allowed == nil || !*snapshot.Allowed {
			t.Fatalf("百分比 %s 影响了独立限额状态，得到 %+v", value, snapshot)
		}
		for _, windows := range [][]CodexUsageWindow{snapshot.Windows, review.Windows} {
			if len(windows) != 2 || windows[0].UsedPercent != nil || windows[0].UsageRatio != nil || !optionalFloat64Equals(windows[1].UsedPercent, 31) ||
				windows[0].WindowKey != "five_hour" || windows[1].WindowKey != "weekly" || windows[0].ResetsAt != 12345 || windows[1].ResetsAt != 12345 {
				t.Fatalf("百分比 %s 影响了其他用量或窗口时间，得到 %+v", value, windows)
			}
		}
	}
}

func TestUsageWindowTimeOverflowDoesNotWrap(t *testing.T) {
	snapshot, err := normalizeUsageSnapshot(42, nil, http.StatusOK, []byte(`{"rate_limit":{
		"primary_window":{"limit_window_minutes":9223372036854775807,"reset_after_seconds":9223372036854775807},
		"secondary_window":{"limit_window_seconds":1e999,"limit_window_minutes":"300","reset_at":9223372036854775808,"resets_at":1.5e4}
	}}`))
	if err != nil || len(snapshot.Windows) != 2 {
		t.Fatalf("窗口丢失，得到 %+v，错误 %v", snapshot, err)
	}
	if snapshot.Windows[0].WindowSeconds != 0 || snapshot.Windows[0].ResetsAt != 0 ||
		snapshot.Windows[1].WindowSeconds != 18000 || snapshot.Windows[1].ResetsAt != 15000 {
		t.Fatalf("窗口时间计算溢出或丢失备用值，得到 %+v", snapshot.Windows)
	}
}

func TestUsageDetailIgnoresMalformedOptionalLimits(t *testing.T) {
	for _, extra := range []string{
		`"additional_rate_limits":{},"rate_limit_reached_type":"unexpected"`,
		`"additional_rate_limits":[null,42,{}, {"limit_name":{"nested":"private"}}],"rate_limit_reached_type":{"type":[]}`,
		`"additional_rate_limits":null,"rate_limit_reached_type":null`,
	} {
		body := `{"rate_limit":{"primary_window":{"used_percent":10}},` + extra + `}`
		snapshot, err := normalizeUsageSnapshot(42, nil, http.StatusOK, []byte(body))
		if err != nil || len(snapshot.Windows) != 1 || !optionalFloat64Equals(snapshot.Windows[0].UsedPercent, 10) ||
			len(snapshot.AdditionalRateLimits) != 0 || snapshot.RateLimitReachedType != "" {
			t.Fatalf("malformed optional fields affected detail: %+v, %v", snapshot, err)
		}
	}
}

func TestUsageDetailBoundsAndRedactsLimitText(t *testing.T) {
	credentials := &OAuth2Credentials{AccessToken: "access-secret", RefreshToken: "refresh-secret"}
	entry := `{"limit_name":"access-secret ` + strings.Repeat("界", 140) + `","metered_feature":"token=private","unexpected":"private"}`
	body := `{"rate_limit_reached_type":{"type":"future_refresh-secret"},"additional_rate_limits":[` +
		`{"limit_name":"bad\nline"},` + strings.Repeat(entry+`,`, 20) + `null]}`
	snapshot, err := normalizeUsageSnapshot(42, credentials, http.StatusOK, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	detail := cloneCodexUsageSnapshot(snapshot, false)
	if len(detail.AdditionalRateLimits) != 16 || len([]rune(detail.AdditionalRateLimits[0].LimitName)) != 128 || detail.RateLimitReachedType != "future_[redacted]" {
		t.Fatalf("unexpected bounded detail: %+v", detail)
	}
	encoded, err := json.Marshal(detail)
	if err != nil || strings.Contains(string(encoded), "secret") || strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), "bad") {
		t.Fatalf("unsafe detail: %s, %v", encoded, err)
	}
}

func TestNormalizeUsageSnapshotIncludesResetCreditCount(t *testing.T) {
	body := []byte(`{
		"plan_type": "pro",
		"rate_limit_reset_credits": {
			"available_count": 2
		},
		"rate_limit": {
			"primary_window": {
				"used_percent": 25,
				"limit_window_seconds": 18000
			}
		}
	}`)

	snapshot, err := normalizeUsageSnapshot(42, nil, http.StatusOK, body)
	if err != nil {
		t.Fatalf("expected normalization to succeed, got %v", err)
	}
	if snapshot.RateLimitResetCredits == nil || snapshot.RateLimitResetCredits.AvailableCount != 2 {
		t.Fatalf("expected reset credit count to be preserved, got %+v", snapshot.RateLimitResetCredits)
	}
}

func TestConsumeResetCreditSendsOfficialRequest(t *testing.T) {
	requestCount := atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		if r.Method != http.MethodPost {
			t.Fatalf("expected POST, got %s", r.Method)
		}
		if r.URL.Path != "/backend-api/wham/rate-limit-reset-credits/consume" {
			t.Fatalf("unexpected reset credit path %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer access-token" {
			t.Fatalf("expected authorization header, got %q", got)
		}
		if got := r.Header.Get("chatgpt-account-id"); got != "acct-123" {
			t.Fatalf("expected account id header, got %q", got)
		}
		if got := r.Header.Get("User-Agent"); got != DefaultUserAgent() {
			t.Fatalf("expected default user agent %q, got %q", DefaultUserAgent(), got)
		}
		if got := r.Header.Get("originator"); got != "pi" {
			t.Fatalf("expected official originator, got %q", got)
		}

		var payload codexResetCreditConsumeRequest
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("failed to decode reset request body: %v", err)
		}
		if payload.RedeemRequestID == "" {
			t.Fatal("expected redeem_request_id to be set")
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"code": "ok",
			"windows_reset": 1,
			"rate_limit_reset_credit": {
				"id": "credit-1",
				"status": "redeemed",
				"redeemed_at": "2026-06-26T00:00:00Z"
			}
		}`))
	}))
	defer server.Close()

	originalHTTPClient := requester.HTTPClient
	requester.HTTPClient = server.Client()
	t.Cleanup(func() {
		requester.HTTPClient = originalHTTPClient
	})

	provider := newTestCodexProviderWithContext(t, `{"access_token":"access-token","account_id":"acct-123"}`, "", nil)
	provider.Channel.BaseURL = stringPtr(server.URL)

	result, err := provider.ConsumeResetCredit(context.Background())
	if err != nil {
		t.Fatalf("expected reset credit consume to succeed, got %v", err)
	}
	if requestCount.Load() != 1 {
		t.Fatalf("expected one upstream request, got %d", requestCount.Load())
	}
	if result == nil || result.ChannelID != provider.Channel.Id || result.Code != "ok" || result.WindowsReset != 1 {
		t.Fatalf("unexpected reset result: %+v", result)
	}
	if result.Credit == nil || result.Credit.ID != "credit-1" || result.Credit.Status != "redeemed" {
		t.Fatalf("expected redeemed credit payload, got %+v", result.Credit)
	}
}

func TestNormalizeResetCreditResultAcceptsDirectCreditPayload(t *testing.T) {
	result, err := normalizeResetCreditResult(42, http.StatusOK, []byte(`{
		"id": "credit-direct",
		"status": "redeemed",
		"redeemed_at": "2026-06-26T00:00:00Z"
	}`))
	if err != nil {
		t.Fatalf("expected direct credit payload to normalize, got %v", err)
	}
	if result.WindowsReset != 1 {
		t.Fatalf("expected successful reset to default windows_reset=1, got %+v", result)
	}
	if result.Credit == nil || result.Credit.ID != "credit-direct" || result.Credit.Status != "redeemed" {
		t.Fatalf("expected direct credit fields to be preserved, got %+v", result.Credit)
	}
}

func TestConsumeResetCreditRedactsEchoedCredentialSecrets(t *testing.T) {
	const accessToken = "reset-access-secret"
	const refreshToken = "reset-refresh-secret"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"Authorization: Bearer ` + accessToken + ` refresh=` + refreshToken + `"}}`))
	}))
	defer server.Close()

	originalClient := requester.HTTPClient
	requester.HTTPClient = server.Client()
	t.Cleanup(func() { requester.HTTPClient = originalClient })
	cache.InitCacheManager()
	provider := newTestCodexProviderWithContext(t,
		`{"access_token":"`+accessToken+`","refresh_token":"`+refreshToken+`"}`, "", nil)
	provider.Channel.BaseURL = stringPtr(server.URL)
	primeCachedTokenForKey(t, provider.Channel.Id, provider.Channel.Key, accessToken, time.Now().Add(time.Hour), time.Hour)

	result, err := provider.ConsumeResetCredit(context.Background())
	if err == nil || result == nil || result.upstreamStatus != http.StatusBadRequest {
		t.Fatalf("expected sanitized upstream 400, result=%+v err=%v", result, err)
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("expected reset error to retain redaction marker, got %q", err.Error())
	}
	for _, secret := range []string{accessToken, refreshToken} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("reset error leaked %q: %q", secret, err.Error())
		}
	}
}

func TestConsumeResetCreditReturnsUpstreamMessage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"no reset credits available"}}`))
	}))
	defer server.Close()

	originalHTTPClient := requester.HTTPClient
	requester.HTTPClient = server.Client()
	t.Cleanup(func() {
		requester.HTTPClient = originalHTTPClient
	})

	provider := newTestCodexProviderWithContext(t, `{"access_token":"access-token","account_id":"acct-123"}`, "", nil)
	provider.Channel.BaseURL = stringPtr(server.URL)

	result, err := provider.ConsumeResetCredit(context.Background())
	if err == nil {
		t.Fatal("expected upstream failure to return an error")
	}
	if !strings.Contains(err.Error(), "no reset credits available") {
		t.Fatalf("expected upstream message to surface, got %v", err)
	}
	if result == nil || result.ChannelID != provider.Channel.Id {
		t.Fatalf("expected partial result on upstream failure, got %+v", result)
	}
}

func TestGetUsageSnapshotReturnsSnapshotOnUpstreamFailure(t *testing.T) {
	cache.InitCacheManager()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"rate limit reached"}`))
	}))
	defer server.Close()

	originalHTTPClient := requester.HTTPClient
	requester.HTTPClient = server.Client()
	t.Cleanup(func() {
		requester.HTTPClient = originalHTTPClient
	})

	provider := newTestCodexProviderWithContext(t, `{"access_token":"access-token","account_id":"acct-123"}`, "", nil)
	provider.Channel.BaseURL = stringPtr(server.URL)

	snapshot, err := provider.GetUsageSnapshot(context.Background(), true)
	if err == nil {
		t.Fatal("expected upstream failure to return an error")
	}
	if !strings.Contains(err.Error(), "rate limit reached") {
		t.Fatalf("expected upstream message to surface, got %v", err)
	}
	if snapshot == nil {
		t.Fatal("expected partial snapshot even when upstream request fails")
	}
	if snapshot.UpstreamStatus != http.StatusTooManyRequests {
		t.Fatalf("expected upstream status to be preserved, got %+v", snapshot)
	}

	if snapshot.Raw != nil {
		t.Fatalf("expected default usage snapshot to omit raw payload, got %#v", snapshot.Raw)
	}

	rawSnapshot, rawErr := provider.GetUsageSnapshot(context.Background(), true, true)
	if rawErr == nil {
		t.Fatal("expected debug raw snapshot fetch to keep returning upstream failure")
	}
	rawMap, ok := rawSnapshot.Raw.(map[string]any)
	if !ok {
		t.Fatalf("expected raw payload map when raw is requested, got %#v", rawSnapshot.Raw)
	}
	if rawMap["message"] != "rate limit reached" {
		t.Fatalf("expected raw payload message, got %+v", rawMap)
	}
}

func TestFetchUsageSnapshotEnforcesResponseBodyLimit(t *testing.T) {
	tests := []struct {
		name      string
		bodySize  int
		wantError bool
	}{
		{name: "exact limit accepted", bodySize: usageResponseBodyMaxBytes},
		{name: "limit plus one rejected", bodySize: usageResponseBodyMaxBytes + 1, wantError: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			body := make([]byte, test.bodySize)
			copy(body, `{"plan_type":"pro"}`)
			for index := len(`{"plan_type":"pro"}`); index < len(body); index++ {
				body[index] = ' '
			}

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(body)
			}))
			defer server.Close()

			originalHTTPClient := requester.HTTPClient
			requester.HTTPClient = server.Client()
			t.Cleanup(func() {
				requester.HTTPClient = originalHTTPClient
			})

			provider := newTestCodexProviderWithContext(t, `{"access_token":"access-token"}`, "", nil)
			provider.Channel.BaseURL = stringPtr(server.URL)
			snapshot, err := provider.fetchUsageSnapshotOnce(context.Background())

			if test.wantError {
				if !errors.Is(err, errCodexUsageResponseTooLarge) {
					t.Fatalf("expected explicit payload-too-large error, got snapshot=%+v err=%v", snapshot, err)
				}
				if !strings.Contains(err.Error(), fmt.Sprintf("limit %d bytes", usageResponseBodyMaxBytes)) {
					t.Fatalf("expected body limit in error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected exactly-at-limit body to succeed, got %v", err)
			}
			if snapshot == nil || snapshot.PlanType != "pro" {
				t.Fatalf("unexpected exactly-at-limit snapshot: %+v", snapshot)
			}
		})
	}
}

func TestConsumeResetCreditEnforcesResponseBodyLimit(t *testing.T) {
	tests := []struct {
		name      string
		bodySize  int
		wantError bool
	}{
		{name: "exact limit accepted", bodySize: usageResponseBodyMaxBytes},
		{name: "limit plus one rejected", bodySize: usageResponseBodyMaxBytes + 1, wantError: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			body := make([]byte, test.bodySize)
			payload := `{"code":"ok","windows_reset":1}`
			copy(body, payload)
			for index := len(payload); index < len(body); index++ {
				body[index] = ' '
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(body)
			}))
			defer server.Close()

			originalHTTPClient := requester.HTTPClient
			requester.HTTPClient = server.Client()
			t.Cleanup(func() { requester.HTTPClient = originalHTTPClient })

			provider := newTestCodexProviderWithContext(t, `{"access_token":"access-token"}`, "", nil)
			provider.Channel.BaseURL = stringPtr(server.URL)
			result, err := provider.consumeResetCreditOnce(context.Background())
			if test.wantError {
				if !errors.Is(err, errCodexUsageResponseTooLarge) {
					t.Fatalf("expected explicit payload-too-large error, got result=%+v err=%v", result, err)
				}
				return
			}
			if err != nil || result == nil || result.WindowsReset != 1 {
				t.Fatalf("expected exactly-at-limit reset body to succeed, got result=%+v err=%v", result, err)
			}
		})
	}
}

func TestGetUsageSnapshotDoesNotCacheDebugRawPayload(t *testing.T) {
	cache.InitCacheManager()

	requestCount := atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"plan_type": "pro",
			"email": "user@example.com",
			"additional_rate_limits": [{"limit_name":"Spark","rate_limit":{"primary_window":{"used_percent":12}}}],
			"rate_limit_reached_type": {"type":"future_limit"},
			"rate_limit": {
				"allowed": true,
				"limit_reached": false,
				"primary_window": {
					"used_percent": 25,
					"limit_window_seconds": 18000
				}
			}
		}`))
	}))
	defer server.Close()

	originalHTTPClient := requester.HTTPClient
	requester.HTTPClient = server.Client()
	t.Cleanup(func() {
		requester.HTTPClient = originalHTTPClient
	})

	provider := newTestCodexProviderWithContext(t, `{"access_token":"access-token","account_id":"acct-123"}`, "", nil)
	provider.Channel.BaseURL = stringPtr(server.URL)

	rawSnapshot, err := provider.GetUsageSnapshot(context.Background(), true, true)
	if err != nil {
		t.Fatalf("expected debug raw snapshot to succeed, got %v", err)
	}
	if rawSnapshot.Raw == nil {
		t.Fatal("expected debug raw snapshot to include raw payload")
	}

	defaultSnapshot, err := provider.GetUsageSnapshot(context.Background(), false)
	if err != nil {
		t.Fatalf("expected default cached snapshot to succeed, got %v", err)
	}
	if defaultSnapshot.Raw != nil {
		t.Fatalf("expected default cached snapshot to omit raw payload, got %#v", defaultSnapshot.Raw)
	}
	if defaultSnapshot.RateLimitReachedType != "future_limit" || len(defaultSnapshot.AdditionalRateLimits) != 1 ||
		len(defaultSnapshot.AdditionalRateLimits[0].Windows) != 1 || !optionalFloat64Equals(defaultSnapshot.AdditionalRateLimits[0].Windows[0].UsedPercent, 12) {
		t.Fatalf("detail cache lost optional limits: %+v", defaultSnapshot)
	}
	cached, cacheErr := getCachedUsageSnapshotForChannel(provider.Channel)
	if cacheErr != nil {
		t.Fatalf("expected sanitized snapshot cache to be populated, got %v", cacheErr)
	}
	if cached.Raw != nil {
		t.Fatalf("expected cached snapshot to omit raw payload, got %#v", cached.Raw)
	}
	if requestCount.Load() != 1 {
		t.Fatalf("expected default fetch to reuse sanitized cache, got %d upstream calls", requestCount.Load())
	}
}

func TestUsageCacheRejectsSnapshotFromOldChannelConfiguration(t *testing.T) {
	cache.InitCacheManager()

	baseURL := "https://old.example.com"
	oldChannel := &model.Channel{
		Id:      777,
		Type:    config.ChannelTypeCodex,
		Status:  config.ChannelStatusEnabled,
		Key:     `{"access_token":"old-token"}`,
		BaseURL: &baseURL,
	}
	oldPreview := &CodexUsagePreview{ChannelID: oldChannel.Id, PlanType: "old-plan"}
	if err := cacheUsagePreview(oldChannel, oldPreview); err != nil {
		t.Fatalf("expected old preview cache write to succeed, got %v", err)
	}

	newChannel := *oldChannel
	newChannel.Key = `{"access_token":"new-token"}`
	if _, err := getCachedUsagePreviewForChannel(&newChannel); !errors.Is(err, cache.CacheNotFound) {
		t.Fatalf("expected changed credentials to reject stale preview, got %v", err)
	}

	// The old physical key remains independently readable until expiry; deleting it
	// here could race with another old-configuration request still in flight.
	oldCached, err := getCachedUsagePreviewForChannel(oldChannel)
	if err != nil || oldCached.PlanType != "old-plan" {
		t.Fatalf("expected stale preview to remain isolated until expiry, got %+v, %v", oldCached, err)
	}

	newPreview := &CodexUsagePreview{ChannelID: newChannel.Id, PlanType: "new-plan"}
	if err := cacheUsagePreview(&newChannel, newPreview); err != nil {
		t.Fatalf("expected new preview cache write to succeed, got %v", err)
	}

	// Simulate an old-config request completing after the new value. Its write must
	// stay on the old fingerprint key rather than overwrite the current cache entry.
	oldPreview.PlanType = "late-old-plan"
	if err := cacheUsagePreview(oldChannel, oldPreview); err != nil {
		t.Fatalf("expected late old-config write to succeed in isolation, got %v", err)
	}
	cached, err := getCachedUsagePreviewForChannel(&newChannel)
	if err != nil || cached.PlanType != "new-plan" {
		t.Fatalf("expected current channel preview to survive late old write, got %+v, %v", cached, err)
	}
}

func TestUsageCacheFingerprintSeparatesRecreatedChannelIdentity(t *testing.T) {
	first := &model.Channel{Id: 84201, CreatedTime: 100, Type: config.ChannelTypeCodex, Key: `{"access_token":"same"}`}
	recreated := *first
	recreated.CreatedTime = 200
	if codexUsageChannelFingerprint(first) == codexUsageChannelFingerprint(&recreated) {
		t.Fatal("recreated channel could inherit a prior row's usage projection")
	}
}

func TestClearUsageCacheForChannelInvalidatesCurrentFingerprint(t *testing.T) {
	cache.InitCacheManager()
	channel := &model.Channel{
		Id:     779,
		Type:   config.ChannelTypeCodex,
		Status: config.ChannelStatusEnabled,
		Key:    `{"access_token":"token"}`,
	}
	preview := &CodexUsagePreview{ChannelID: channel.Id, PlanType: "pro"}
	snapshot := &CodexUsageSnapshot{ChannelID: channel.Id, PlanType: "pro"}
	if err := cacheUsagePreview(channel, preview); err != nil {
		t.Fatalf("failed to prime preview: %v", err)
	}
	if err := cacheUsageSnapshotWithTTL(channel, snapshot, time.Minute); err != nil {
		t.Fatalf("failed to prime detail: %v", err)
	}

	if err := ClearUsageCacheForChannel(channel); err != nil {
		t.Fatalf("failed to clear current usage cache: %v", err)
	}
	if _, err := getCachedUsagePreviewForChannel(channel); !errors.Is(err, cache.CacheNotFound) {
		t.Fatalf("expected preview invalidation, got %v", err)
	}
	if _, err := getCachedUsageSnapshotForChannel(channel); !errors.Is(err, cache.CacheNotFound) {
		t.Fatalf("expected detail invalidation, got %v", err)
	}
}

func TestUsageCacheGenerationStrandsInflightWritesAcrossCredentialChanges(t *testing.T) {
	cache.InitCacheManager()
	channel := &model.Channel{Id: 780, Type: config.ChannelTypeCodex, Status: config.ChannelStatusEnabled, Key: `{"access_token":"old"}`}
	oldGeneration, err := usageCacheGeneration(context.Background(), channel.Id)
	if err != nil {
		t.Fatalf("failed to capture initial generation: %v", err)
	}

	// Start a fetch that has captured the old generation, then hold it at the
	// upstream boundary until reset publishes the new namespace.
	oldPreview := &CodexUsagePreview{ChannelID: channel.Id, PlanType: "stale-old-credential"}
	allowLateWrite := make(chan struct{})
	lateWriteDone := make(chan error, 1)
	go func(capturedGeneration string) {
		<-allowLateWrite
		lateWriteDone <- cacheUsagePreviewForGeneration(context.Background(), channel, oldPreview, capturedGeneration, time.Minute)
	}(oldGeneration)

	if err := RotateUsageCacheGeneration(channel.Id); err != nil {
		t.Fatalf("failed to rotate generation: %v", err)
	}
	newGeneration, err := usageCacheGeneration(context.Background(), channel.Id)
	if err != nil || newGeneration == oldGeneration {
		t.Fatalf("expected a fresh generation, old=%q new=%q err=%v", oldGeneration, newGeneration, err)
	}
	close(allowLateWrite)
	if err := <-lateWriteDone; err != nil {
		t.Fatalf("late old-credential write failed: %v", err)
	}
	refreshedChannel := *channel
	refreshedChannel.Key = `{"access_token":"new","refresh_token":"rotated"}`
	refreshedPreview := &CodexUsagePreview{ChannelID: channel.Id, PlanType: "stale-new-credential"}
	if err := cacheUsagePreviewForGeneration(context.Background(), &refreshedChannel, refreshedPreview, oldGeneration, time.Minute); err != nil {
		t.Fatalf("late refreshed-credential write failed: %v", err)
	}
	if _, err := getCachedUsagePreviewForChannel(channel); !errors.Is(err, cache.CacheNotFound) {
		t.Fatalf("old credentials unexpectedly read pre-reset write: %v", err)
	}
	if _, err := getCachedUsagePreviewForChannel(&refreshedChannel); !errors.Is(err, cache.CacheNotFound) {
		t.Fatalf("refreshed credentials unexpectedly read pre-reset write: %v", err)
	}

	fresh := &CodexUsagePreview{ChannelID: channel.Id, PlanType: "fresh"}
	if err := cacheUsagePreviewForGeneration(context.Background(), &refreshedChannel, fresh, newGeneration, time.Minute); err != nil {
		t.Fatalf("fresh generation write failed: %v", err)
	}
	got, err := getCachedUsagePreviewForChannel(&refreshedChannel)
	if err != nil || got.PlanType != "fresh" {
		t.Fatalf("expected current generation value, got %+v err=%v", got, err)
	}
}

func TestUsageCacheGenerationRandomizesOnEveryMarkerMiss(t *testing.T) {
	cache.InitCacheManager()
	channelID := 782
	first, err := usageCacheGeneration(context.Background(), channelID)
	if err != nil || first == "" || first == "0" {
		t.Fatalf("expected random initialized generation, got %q err=%v", first, err)
	}
	if err := cache.DeleteCache(usageGenerationKey(channelID)); err != nil {
		t.Fatalf("failed to evict marker: %v", err)
	}
	second, err := usageCacheGeneration(context.Background(), channelID)
	if err != nil || second == first {
		t.Fatalf("marker miss must create a new namespace: first=%q second=%q err=%v", first, second, err)
	}
}

func TestUsageCacheGenerationTTLExceedsEveryUsageEntryTTL(t *testing.T) {
	if usageGenerationMarkerTTL <= usagePreviewCacheTTL || usageGenerationMarkerTTL <= usageDetailCacheTTL {
		t.Fatalf("generation marker TTL %s must exceed preview %s and detail %s", usageGenerationMarkerTTL, usagePreviewCacheTTL, usageDetailCacheTTL)
	}
	if cache.CodexUsageRotationPendingTTL <= usagePreviewCacheTTL || cache.CodexUsageRotationPendingTTL <= usageDetailCacheTTL {
		t.Fatalf("pending rotation TTL %s must outlive preview %s and detail %s", cache.CodexUsageRotationPendingTTL, usagePreviewCacheTTL, usageDetailCacheTTL)
	}
}

func TestConsumeResetCreditRejectsNilHTTPClient(t *testing.T) {
	originalHTTPClient := requester.HTTPClient
	requester.HTTPClient = nil
	t.Cleanup(func() { requester.HTTPClient = originalHTTPClient })

	provider := CodexProviderFactory{}.Create(&model.Channel{
		Id: 784, Type: config.ChannelTypeCodex, Key: `{"access_token":"token"}`,
	}).(*CodexProvider)
	if _, err := provider.ConsumeResetCredit(context.Background()); err == nil || !strings.Contains(err.Error(), "HTTP client is not configured") {
		t.Fatalf("expected explicit nil HTTP client error, got %v", err)
	}
}

func TestUsageFetchContextCancelsTokenRefresh(t *testing.T) {
	useCodexFenceDB(t)
	cache.InitCacheManager()
	if logger.Logger == nil {
		logger.SetupLogger()
	}

	originalRedisEnabled := config.RedisEnabled
	config.RedisEnabled = false
	t.Cleanup(func() {
		config.RedisEnabled = originalRedisEnabled
	})

	credentials := &OAuth2Credentials{
		AccessToken:  "expired-access-token",
		RefreshToken: "refresh-token",
		ExpiresAt:    time.Now().Add(-time.Minute),
	}
	key, err := credentials.ToJSON()
	if err != nil {
		t.Fatalf("failed to encode credentials: %v", err)
	}
	channel := &model.Channel{Id: 778, Type: config.ChannelTypeCodex, Status: config.ChannelStatusEnabled, Key: key}
	if err := model.DB.Create(channel).Error; err != nil {
		t.Fatal(err)
	}
	provider, ok := CodexProviderFactory{}.Create(channel).(*CodexProvider)
	if !ok || provider == nil {
		t.Fatal("expected Codex provider")
	}

	originalLoadLatest := loadLatestChannelByID
	loadLatestChannelByID = func(ctx context.Context, channelID int) (*model.Channel, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if channelID != channel.Id {
			t.Fatalf("unexpected channel id: got %d want %d", channelID, channel.Id)
		}
		channelCopy := *channel
		return &channelCopy, nil
	}
	t.Cleanup(func() {
		loadLatestChannelByID = originalLoadLatest
	})

	originalRefresh := refreshOAuthCredentials
	refreshOAuthCredentials = func(_ *OAuth2Credentials, ctx context.Context, _ string) error {
		<-ctx.Done()
		return ctx.Err()
	}
	t.Cleanup(func() {
		refreshOAuthCredentials = originalRefresh
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	startedAt := time.Now()
	_, err = provider.fetchUsageSnapshot(ctx)
	if err == nil || !strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
		t.Fatalf("expected usage fetch deadline to cancel token refresh, got %v", err)
	}
	if elapsed := time.Since(startedAt); elapsed > time.Second {
		t.Fatalf("expected token refresh cancellation to return promptly, took %v", elapsed)
	}
}

func TestGetUsagePreviewDoesNotCacheFailedSnapshot(t *testing.T) {
	cache.InitCacheManager()

	requestCount := atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch requestCount.Add(1) {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"rate limit reached"}`))
		case 2:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"plan_type": "pro",
				"rate_limit": {
					"allowed": true,
					"limit_reached": false,
					"primary_window": {
						"used_percent": 25,
						"limit_window_seconds": 18000,
						"resets_in_seconds": 900
					}
				}
			}`))
		default:
			t.Fatalf("unexpected extra usage preview fetch #%d", requestCount.Load())
		}
	}))
	defer server.Close()

	originalHTTPClient := requester.HTTPClient
	requester.HTTPClient = server.Client()
	t.Cleanup(func() {
		requester.HTTPClient = originalHTTPClient
	})

	provider := newTestCodexProviderWithContext(t, `{"access_token":"access-token","account_id":"acct-123"}`, "", nil)
	provider.Channel.BaseURL = stringPtr(server.URL)

	preview, err := provider.GetUsagePreview(context.Background(), false)
	if err == nil {
		t.Fatal("expected first preview fetch to surface upstream failure")
	}
	if preview == nil {
		t.Fatal("expected partial preview to be returned for diagnostics")
	}
	if _, cacheErr := getCachedUsagePreviewForChannel(provider.Channel); cacheErr == nil {
		t.Fatal("expected failed preview fetch not to populate preview cache")
	}

	preview, err = provider.GetUsagePreview(context.Background(), false)
	if err != nil {
		t.Fatalf("expected second preview fetch to refetch successfully, got %v", err)
	}
	if preview == nil || preview.ChannelID != provider.Channel.Id {
		t.Fatalf("expected successful preview after upstream recovery, got %+v", preview)
	}
	if requestCount.Load() != 2 {
		t.Fatalf("expected upstream to be called twice because the failed preview was not cached, got %d", requestCount.Load())
	}
	if got := getCodexUsageWindowFromSlice(preview.Windows, "five_hour"); got == nil || !optionalFloat64Equals(got.UsedPercent, 25) {
		t.Fatalf("expected recovered preview windows, got %+v", preview.Windows)
	}
	if _, cacheErr := getCachedUsagePreviewForChannel(provider.Channel); cacheErr != nil {
		t.Fatalf("expected successful preview fetch to populate cache, got %v", cacheErr)
	}
}

func getCodexUsageWindowFromSlice(windows []CodexUsageWindow, windowKey string) *CodexUsageWindow {
	for index := range windows {
		if windows[index].WindowKey == windowKey {
			return &windows[index]
		}
	}
	return nil
}

func TestBuildUsagePreviewClonesWindowSlice(t *testing.T) {
	snapshot := &CodexUsageSnapshot{
		ChannelID: 7,
		Windows: []CodexUsageWindow{
			{WindowKey: "five_hour", Label: "5h"},
		},
	}

	preview := BuildUsagePreview(snapshot)
	if preview == nil {
		t.Fatal("expected preview to be created")
	}

	preview.Windows[0].Label = "mutated"
	if snapshot.Windows[0].Label != "5h" {
		t.Fatalf("expected preview build to clone windows slice, got %+v", snapshot.Windows)
	}
}

func TestNormalizeUsageSnapshotOmitsRawBodyWhenJSONIsInvalid(t *testing.T) {
	for _, body := range []string{"not-json", `{"rate_limit":{}} {}`} {
		snapshot, err := normalizeUsageSnapshot(9, nil, http.StatusBadGateway, []byte(body))
		if err == nil || snapshot == nil || snapshot.Raw != invalidCodexRawPlaceholder {
			t.Fatalf("无效 JSON 不能作为用量详情，得到 %+v，错误 %v", snapshot, err)
		}
	}
}

func TestExtractUsageErrorMessagePrefersNestedError(t *testing.T) {
	raw := map[string]any{
		"error": map[string]any{
			"message": "nested-message",
		},
		"message": "outer-message",
	}
	if got := extractUsageErrorMessage(raw, http.StatusForbidden); got != "nested-message" {
		t.Fatalf("expected nested error message to win, got %q", got)
	}
}

func TestNormalizeUsageSnapshotPreservesRawJSONPayload(t *testing.T) {
	body := []byte(`{"message":"hello"}`)
	snapshot, err := normalizeUsageSnapshot(3, nil, http.StatusOK, body)
	if err != nil {
		t.Fatalf("expected payload to normalize, got %v", err)
	}
	encodedRaw, marshalErr := json.Marshal(snapshot.Raw)
	if marshalErr != nil {
		t.Fatalf("failed to re-encode raw payload: %v", marshalErr)
	}
	if string(encodedRaw) != string(body) {
		t.Fatalf("expected raw payload to stay intact, got %s", string(encodedRaw))
	}
}

func TestCloneCodexUsageSnapshotBoundaries(t *testing.T) {
	if cloneCodexUsageSnapshot(nil, false) != nil {
		t.Fatal("expected nil snapshot clone to stay nil")
	}

	empty := cloneCodexUsageSnapshot(&CodexUsageSnapshot{ChannelID: 1}, false)
	if empty == nil || empty.Account != nil || len(empty.Windows) != 0 || empty.Raw != nil {
		t.Fatalf("expected empty snapshot to clone without optional fields, got %+v", empty)
	}

	used := 3.0
	source := &CodexUsageSnapshot{
		ChannelID: 2,
		Account:   &CodexUsageAccount{UserID: "user-1", AccountID: "acct-1"},
		Windows: []CodexUsageWindow{{
			WindowKey: "five_hour",
			Label:     "5h",
			Used:      &used,
		}},
		Raw: map[string]any{"hello": "world"},
	}

	withoutRaw := cloneCodexUsageSnapshot(source, false)
	if withoutRaw == nil || withoutRaw.Raw != nil {
		t.Fatalf("expected raw payload to be omitted, got %+v", withoutRaw)
	}
	withRaw := cloneCodexUsageSnapshot(source, true)
	if withRaw == nil || withRaw.Raw == nil {
		t.Fatalf("expected raw payload to be retained, got %+v", withRaw)
	}

	withoutRaw.Account.UserID = "mutated"
	withoutRaw.Windows[0].WindowKey = "mutated"
	if source.Account.UserID != "user-1" || source.Windows[0].WindowKey != "five_hour" {
		t.Fatalf("expected account and windows slices to be isolated, source=%+v clone=%+v", source, withoutRaw)
	}
}

func TestClassifyUsageWindowBoundaries(t *testing.T) {
	tests := []struct {
		name          string
		source        string
		windowSeconds int64
		want          string
	}{
		{name: "empty source", want: ""},
		{name: "unknown source", source: "custom", want: ""},
		{name: "mixed case primary fallback", source: " PrImArY ", want: "weekly"},
		{name: "mixed case secondary fallback", source: " SeCoNdArY ", want: "five_hour"},
		{name: "duration beats source", source: "custom", windowSeconds: fiveHourWindowSeconds, want: "five_hour"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyUsageWindow(tt.source, tt.windowSeconds); got != tt.want {
				t.Fatalf("classifyUsageWindow(%q, %d)=%q, want %q", tt.source, tt.windowSeconds, got, tt.want)
			}
		})
	}
}

func optionalFloat64Equals(value *float64, want float64) bool {
	if value == nil {
		return false
	}
	return *value == want
}

func TestConsumeResetCreditRetriesAfterUnauthorizedByForceRefreshing(t *testing.T) {
	useCodexFenceDB(t)
	logger.SetupLogger()

	serverToken := atomic.Value{}
	serverToken.Store("refreshed-token")
	requestCount := atomic.Int32{}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		if r.URL.Path != "/backend-api/wham/rate-limit-reset-credits/consume" {
			t.Fatalf("unexpected reset path %q", r.URL.Path)
		}

		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token != serverToken.Load().(string) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"expired"}}`))
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":"ok","windows_reset":1,"credit":{"id":"credit-2","status":"redeemed"}}`))
	}))
	defer server.Close()

	originalHTTPClient := requester.HTTPClient
	requester.HTTPClient = server.Client()
	t.Cleanup(func() {
		requester.HTTPClient = originalHTTPClient
	})

	originalRefreshCredentials := refreshOAuthCredentials
	refreshOAuthCredentials = func(creds *OAuth2Credentials, _ context.Context, _ string) error {
		creds.AccessToken = serverToken.Load().(string)
		creds.ExpiresAt = time.Now().Add(time.Hour)
		return nil
	}
	t.Cleanup(func() {
		refreshOAuthCredentials = originalRefreshCredentials
	})

	initialCreds := &OAuth2Credentials{
		AccessToken:  "expired-token",
		RefreshToken: "refresh-token",
		AccountID:    "acct-123",
		ExpiresAt:    time.Now().Add(time.Hour),
	}
	initialKey, err := initialCreds.ToJSON()
	if err != nil {
		t.Fatalf("failed to serialize initial credentials: %v", err)
	}
	channel := &model.Channel{Id: 424299, Type: config.ChannelTypeCodex, Key: initialKey, BaseURL: stringPtr(server.URL)}
	if err := model.DB.Create(channel).Error; err != nil {
		t.Fatal(err)
	}
	storedKey := func() string {
		row, err := model.GetChannelById(channel.Id)
		if err != nil {
			t.Fatal(err)
		}
		return row.Key
	}

	provider := newTestCodexProviderWithContext(t, initialKey, "", nil)
	provider.Channel.BaseURL = stringPtr(server.URL)

	result, err := provider.ConsumeResetCredit(context.Background())
	if err != nil {
		t.Fatalf("expected retry after forced refresh to succeed, got %v", err)
	}
	if requestCount.Load() != 2 {
		t.Fatalf("expected unauthorized request to be retried once, got %d attempts", requestCount.Load())
	}
	if result == nil || result.Credit == nil || result.Credit.ID != "credit-2" {
		t.Fatalf("expected successful reset result after retry, got %+v", result)
	}
	if !strings.Contains(storedKey(), "refreshed-token") {
		t.Fatalf("expected refreshed token to be persisted, got %s", storedKey())
	}
}

func TestGetUsageSnapshotRetriesAfterUnauthorizedByForceRefreshing(t *testing.T) {
	useCodexFenceDB(t)
	logger.SetupLogger()

	serverToken := atomic.Value{}
	serverToken.Store("refreshed-token")
	requestCount := atomic.Int32{}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		if r.URL.Path != "/backend-api/wham/usage" {
			t.Fatalf("unexpected usage path %q", r.URL.Path)
		}

		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token != serverToken.Load().(string) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"expired"}}`))
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"plan_type": "pro",
			"rate_limit": {
				"allowed": true,
				"limit_reached": false,
				"primary_window": {
					"used_percent": 33,
					"limit_window_seconds": 18000,
					"resets_in_seconds": 900
				},
				"secondary_window": {
					"used_percent": 67,
					"limit_window_seconds": 604800,
					"resets_in_seconds": 3600
				}
			}
		}`))
	}))
	defer server.Close()

	originalHTTPClient := requester.HTTPClient
	requester.HTTPClient = server.Client()
	t.Cleanup(func() {
		requester.HTTPClient = originalHTTPClient
	})

	originalRefreshCredentials := refreshOAuthCredentials
	refreshOAuthCredentials = func(creds *OAuth2Credentials, _ context.Context, _ string) error {
		creds.AccessToken = serverToken.Load().(string)
		creds.ExpiresAt = time.Now().Add(time.Hour)
		return nil
	}
	t.Cleanup(func() {
		refreshOAuthCredentials = originalRefreshCredentials
	})

	initialCreds := &OAuth2Credentials{
		AccessToken:  "expired-token",
		RefreshToken: "refresh-token",
		AccountID:    "acct-123",
		ExpiresAt:    time.Now().Add(time.Hour),
	}
	initialKey, err := initialCreds.ToJSON()
	if err != nil {
		t.Fatalf("failed to serialize initial credentials: %v", err)
	}
	channel := &model.Channel{Id: 424299, Type: config.ChannelTypeCodex, Key: initialKey, BaseURL: stringPtr(server.URL)}
	if err := model.DB.Create(channel).Error; err != nil {
		t.Fatal(err)
	}
	storedKey := func() string {
		row, err := model.GetChannelById(channel.Id)
		if err != nil {
			t.Fatal(err)
		}
		return row.Key
	}

	provider := newTestCodexProviderWithContext(t, initialKey, "", nil)
	provider.Channel.BaseURL = stringPtr(server.URL)

	snapshot, err := provider.GetUsageSnapshot(context.Background(), true)
	if err != nil {
		t.Fatalf("expected retry after forced refresh to succeed, got %v", err)
	}
	if requestCount.Load() != 2 {
		t.Fatalf("expected unauthorized request to be retried once, got %d attempts", requestCount.Load())
	}
	if snapshot == nil || snapshot.UpstreamStatus != http.StatusOK {
		t.Fatalf("expected successful usage snapshot after retry, got %+v", snapshot)
	}
	if got := getCodexUsageWindowFromSlice(snapshot.Windows, "five_hour"); got == nil || !optionalFloat64Equals(got.UsedPercent, 33) {
		t.Fatalf("expected 5h window after retry, got %+v", snapshot.Windows)
	}
	if !strings.Contains(storedKey(), "refreshed-token") {
		t.Fatalf("expected refreshed token to be persisted, got %s", storedKey())
	}

	// The fetch captured its generation before OAuth. CAS invalidation must not
	// rotate it: a provider built from the newly durable key must reach this entry.
	requestsAfterInteractive := requestCount.Load()
	newProvider := CodexProviderFactory{}.Create(&model.Channel{
		Id: 424299, Type: config.ChannelTypeCodex, Status: config.ChannelStatusEnabled, Key: storedKey(), BaseURL: stringPtr(server.URL),
	}).(*CodexProvider)
	cached, cacheErr := newProvider.GetUsageSnapshot(context.Background(), false)
	if cacheErr != nil || cached == nil || cached.UpstreamStatus != http.StatusOK || requestCount.Load() != requestsAfterInteractive {
		t.Fatalf("OAuth-refreshed interactive cache is unreachable: snapshot=%+v err=%v requests=%d", cached, cacheErr, requestCount.Load())
	}

	// Exercise the production background path from the old credential again. Its
	// success summary and the cache written under the refreshed fingerprint must
	// both remain real, not merely report an upstream success whose write was stranded.
	if err := model.DB.Model(&model.Channel{}).Where("id = ?", channel.Id).Updates(map[string]any{"key": initialKey, "version": gorm.Expr("version + 1")}).Error; err != nil {
		t.Fatal(err)
	}
	background := refreshUsageSnapshotForChannel(context.Background(), &model.Channel{
		Id: 424299, Type: config.ChannelTypeCodex, Status: config.ChannelStatusEnabled, Key: initialKey, BaseURL: stringPtr(server.URL),
	})
	if background.Refreshed != 1 || background.Failed != 0 {
		t.Fatalf("OAuth background refresh did not report a real success: %+v", background)
	}
	requestsAfterBackground := requestCount.Load()
	newProvider = CodexProviderFactory{}.Create(&model.Channel{
		Id: 424299, Type: config.ChannelTypeCodex, Status: config.ChannelStatusEnabled, Key: storedKey(), BaseURL: stringPtr(server.URL),
	}).(*CodexProvider)
	preview, previewErr := newProvider.GetUsagePreview(context.Background(), false)
	if previewErr != nil || preview == nil || preview.PlanType != "pro" || requestCount.Load() != requestsAfterBackground {
		t.Fatalf("OAuth-refreshed background cache is unreachable: preview=%+v err=%v requests=%d", preview, previewErr, requestCount.Load())
	}
}
