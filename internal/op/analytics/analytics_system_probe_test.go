package analytics

import (
	"context"
	"testing"
	"time"

	"github.com/lingyuins/octopus/internal/db"
	"github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/relaylog"
	"github.com/lingyuins/octopus/internal/op/setting"
)

func TestAnalyticsExcludesSystemProbeRelayLogsFromCacheFallbacks(t *testing.T) {
	now := time.Now().Unix()
	restoreLogs := relaylog.SetCacheForTest([]model.RelayLog{
		{
			ID:               1,
			Time:             now,
			ChannelId:        11,
			ChannelName:      "manual-test-channel",
			RequestModelName: "manual-test-model",
			ActualModelName:  "manual-test-model",
			RequestAPIKeyID:  0,
			EndpointType:     model.EndpointTypeChat,
			IsTest:           true,
			Error:            "",
			TotalAttempts:    2,
			InputTokens:      10,
			OutputTokens:     5,
			Cost:             0.1,
			UseTime:          100,
			Ftut:             20,
		},
		{
			ID:                2,
			Time:              now,
			ChannelId:         12,
			ChannelName:       "normal-channel",
			RequestModelName:  "normal-model",
			ActualModelName:   "normal-model",
			RequestAPIKeyID:   42,
			RequestAPIKeyName: "normal-key",
			EndpointType:      model.EndpointTypeChat,
			Error:             "",
			TotalAttempts:     1,
			InputTokens:       20,
			OutputTokens:      8,
			Cost:              0.2,
			UseTime:           200,
			Ftut:              30,
		},
		{
			ID:               3,
			Time:             now,
			ChannelId:        21,
			ChannelName:      "probe-model-sync",
			RequestModelName: "probe-model",
			ActualModelName:  "probe-model",
			EndpointType:     "system_probe_model_sync",
			IsTest:           true,
			Error:            "probe failed",
			TotalAttempts:    2,
			InputTokens:      100,
			OutputTokens:     50,
			Cost:             1,
			UseTime:          300,
			Ftut:             40,
			Attempts: []model.ChannelAttempt{
				{ChannelID: 21, ModelName: "probe-model", Status: model.AttemptFailed},
			},
		},
		{
			ID:               4,
			Time:             now,
			ChannelId:        22,
			ChannelName:      "probe-key-health",
			RequestModelName: "probe-key-model",
			ActualModelName:  "probe-key-model",
			EndpointType:     "system_probe_key_health_check",
			IsTest:           true,
			Error:            "",
			TotalAttempts:    1,
			InputTokens:      200,
			OutputTokens:     80,
			Cost:             2,
			UseTime:          400,
			Ftut:             50,
			Attempts: []model.ChannelAttempt{
				{ChannelID: 22, ModelName: "probe-key-model", Status: model.AttemptSuccess},
			},
		},
	})
	t.Cleanup(restoreLogs)

	settingCache := setting.GetCache()
	oldSettings := settingCache.GetAll()
	settingCache.Set(model.SettingKeyRelayLogKeepEnabled, "false")
	t.Cleanup(func() {
		settingCache.Clear()
		for key, value := range oldSettings {
			settingCache.Set(key, value)
		}
	})

	ctx := context.Background()
	summary, err := loadAnalyticsSummary(ctx, model.AnalyticsRange1D)
	if err != nil {
		t.Fatalf("loadAnalyticsSummary error: %v", err)
	}
	if summary.RequestCount != 2 || summary.FallbackCount != 1 {
		t.Fatalf("summary = %+v, want request_count=2 fallback_count=1", summary)
	}

	channelCount, modelCount, apiKeyCount, err := loadAnalyticsActiveCounts(ctx, model.AnalyticsRange1D)
	if err != nil {
		t.Fatalf("loadAnalyticsActiveCounts error: %v", err)
	}
	if channelCount != 2 || modelCount != 2 || apiKeyCount != 1 {
		t.Fatalf("active counts = (%d, %d, %d), want (2, 2, 1)", channelCount, modelCount, apiKeyCount)
	}

	providerRows, err := loadAnalyticsProviderRowsFromRelayLogs(ctx, model.AnalyticsRange1D)
	if err != nil {
		t.Fatalf("loadAnalyticsProviderRowsFromRelayLogs error: %v", err)
	}
	if len(providerRows) != 2 {
		t.Fatalf("provider rows = %d, want 2: %+v", len(providerRows), providerRows)
	}

	modelRows, err := loadAnalyticsModelRowsFromRelayLogs(ctx, model.AnalyticsRange1D)
	if err != nil {
		t.Fatalf("loadAnalyticsModelRowsFromRelayLogs error: %v", err)
	}
	if len(modelRows) != 2 {
		t.Fatalf("model rows = %d, want 2: %+v", len(modelRows), modelRows)
	}

	apiKeyRows, err := loadAnalyticsAPIKeyRowsFromRelayLogs(ctx, model.AnalyticsRange1D)
	if err != nil {
		t.Fatalf("loadAnalyticsAPIKeyRowsFromRelayLogs error: %v", err)
	}
	if len(apiKeyRows) != 2 {
		t.Fatalf("api key rows = %d, want 2: %+v", len(apiKeyRows), apiKeyRows)
	}

	channelModelRows, err := loadAnalyticsChannelModelRowsFromRelayLogs(ctx, model.AnalyticsRange1D, channelModelScope{})
	if err != nil {
		t.Fatalf("loadAnalyticsChannelModelRowsFromRelayLogs error: %v", err)
	}
	if len(channelModelRows) != 2 {
		t.Fatalf("channel-model rows = %d, want 2: %+v", len(channelModelRows), channelModelRows)
	}

	failures, err := loadAnalyticsFailureRows(ctx, time.Unix(now-60, 0))
	if err != nil {
		t.Fatalf("loadAnalyticsFailureRows error: %v", err)
	}
	if len(failures) != 0 {
		t.Fatalf("failure rows = %+v, want no system-probe failures", failures)
	}

	latency, err := loadLatencyDistribution(ctx, model.AnalyticsRange1D)
	if err != nil {
		t.Fatalf("loadLatencyDistribution error: %v", err)
	}
	if latency.TotalRequests != 2 || latency.AvgMs != 150 || latency.FtutAvgMs != 25 {
		t.Fatalf("latency = %+v, want total=2 avg=150 ftut_avg=25", latency)
	}
}

func TestAnalyticsSystemProbeFilterRequiresAllMarkers(t *testing.T) {
	tests := []struct {
		name string
		log  model.RelayLog
		want bool
	}{
		{
			name: "system probe model sync",
			log:  model.RelayLog{EndpointType: "system_probe_model_sync", IsTest: true},
			want: true,
		},
		{
			name: "system probe key health",
			log:  model.RelayLog{EndpointType: "system_probe_key_health_check", IsTest: true},
			want: true,
		},
		{
			name: "ordinary test log retained",
			log:  model.RelayLog{EndpointType: model.EndpointTypeChat, IsTest: true},
			want: false,
		},
		{
			name: "probe endpoint with api key retained",
			log:  model.RelayLog{EndpointType: "system_probe_model_sync", IsTest: true, RequestAPIKeyID: 7},
			want: false,
		},
		{
			name: "probe endpoint without test marker retained",
			log:  model.RelayLog{EndpointType: "system_probe_key_health_check", RequestAPIKeyID: 0},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isSystemProbeRelayLog(&tt.log); got != tt.want {
				t.Fatalf("isSystemProbeRelayLog(%+v) = %v, want %v", tt.log, got, tt.want)
			}
		})
	}
}

func TestAnalyticsExcludesSystemProbeRelayLogsFromDBFallbacks(t *testing.T) {
	setupSeparateLogDB(t)
	if err := db.GetLogDB().AutoMigrate(&model.RelayLogAttempt{}); err != nil {
		t.Fatalf("AutoMigrate relay log attempts: %v", err)
	}

	now := time.Now().Unix()
	logs := []model.RelayLog{
		{
			ID:                11,
			Time:              now,
			ChannelId:         31,
			ChannelName:       "db-normal-channel",
			RequestModelName:  "db-normal-model",
			ActualModelName:   "db-normal-model",
			RequestAPIKeyID:   51,
			RequestAPIKeyName: "db-normal-key",
			EndpointType:      model.EndpointTypeChat,
			Error:             "",
			TotalAttempts:     1,
			InputTokens:       30,
			OutputTokens:      10,
			Cost:              0.3,
			UseTime:           150,
			Ftut:              25,
			Attempts: []model.ChannelAttempt{
				{ChannelID: 31, ModelName: "db-normal-model", Status: model.AttemptSuccess},
			},
		},
		{
			ID:               12,
			Time:             now,
			ChannelId:        32,
			ChannelName:      "db-probe-channel",
			RequestModelName: "db-probe-model",
			ActualModelName:  "db-probe-model",
			RequestAPIKeyID:  0,
			EndpointType:     "system_probe_key_health_check",
			IsTest:           true,
			Error:            "probe failed",
			TotalAttempts:    2,
			InputTokens:      300,
			OutputTokens:     100,
			Cost:             3,
			UseTime:          450,
			Ftut:             50,
			Attempts: []model.ChannelAttempt{
				{ChannelID: 32, ModelName: "db-probe-model", Status: model.AttemptFailed},
			},
		},
		{
			ID:               16,
			Time:             now,
			ChannelId:        36,
			ChannelName:      "db-probe-model-sync-channel",
			RequestModelName: "db-probe-model-sync-model",
			ActualModelName:  "db-probe-model-sync-model",
			RequestAPIKeyID:  0,
			EndpointType:     "system_probe_model_sync",
			IsTest:           true,
			Error:            "probe failed",
			TotalAttempts:    1,
			InputTokens:      70,
			OutputTokens:     0,
			UseTime:          550,
			Ftut:             65,
			Attempts: []model.ChannelAttempt{
				{ChannelID: 36, ModelName: "db-probe-model-sync-model", Status: model.AttemptFailed},
			},
		},
		{
			ID:                13,
			Time:              now,
			ChannelId:         33,
			ChannelName:       "db-null-test-channel",
			RequestModelName:  "db-null-test-model",
			ActualModelName:   "db-null-test-model",
			RequestAPIKeyID:   61,
			RequestAPIKeyName: "db-null-test-key",
			EndpointType:      model.EndpointTypeChat,
			Error:             "",
			TotalAttempts:     1,
			InputTokens:       40,
			OutputTokens:      12,
			Cost:              0.4,
			UseTime:           250,
			Ftut:              35,
		},
		{
			ID:                14,
			Time:              now,
			ChannelId:         34,
			ChannelName:       "db-null-key-channel",
			RequestModelName:  "db-null-key-model",
			ActualModelName:   "db-null-key-model",
			RequestAPIKeyName: "",
			EndpointType:      model.EndpointTypeChat,
			Error:             "upstream failed",
			TotalAttempts:     1,
			InputTokens:       50,
			OutputTokens:      0,
			Cost:              0,
			UseTime:           350,
			Ftut:              45,
			Attempts: []model.ChannelAttempt{
				{ChannelID: 34, ModelName: "db-null-key-model", Status: model.AttemptFailed},
			},
		},
		{
			ID:                15,
			Time:              now,
			ChannelId:         35,
			ChannelName:       "db-null-endpoint-channel",
			RequestModelName:  "db-null-endpoint-model",
			ActualModelName:   "db-null-endpoint-model",
			RequestAPIKeyID:   63,
			RequestAPIKeyName: "db-null-endpoint-key",
			Error:             "",
			TotalAttempts:     1,
			InputTokens:       60,
			OutputTokens:      20,
			Cost:              0.6,
			UseTime:           450,
			Ftut:              55,
		},
	}
	if err := db.GetLogDB().Create(&logs).Error; err != nil {
		t.Fatalf("seed relay logs: %v", err)
	}
	for _, update := range []struct {
		id     int64
		column string
	}{
		{id: 13, column: "is_test"},
		{id: 14, column: "request_api_key_id"},
		{id: 15, column: "endpoint_type"},
	} {
		if err := db.GetLogDB().Table("relay_logs").Where("id = ?", update.id).
			UpdateColumn(update.column, nil).Error; err != nil {
			t.Fatalf("set relay log %d %s to NULL: %v", update.id, update.column, err)
		}
	}
	for _, entry := range logs {
		if err := relaylog.RelayLogAttemptsAdd(context.Background(), entry.ID, entry.Attempts, entry.Time); err != nil {
			t.Fatalf("seed attempts for relay log %d: %v", entry.ID, err)
		}
	}

	ctx := context.Background()
	summary, err := loadAnalyticsSummary(ctx, model.AnalyticsRange1D)
	if err != nil {
		t.Fatalf("loadAnalyticsSummary error: %v", err)
	}
	if summary.RequestCount != 4 || summary.FallbackCount != 0 {
		t.Fatalf("summary = %+v, want request_count=4 fallback_count=0", summary)
	}

	channelCount, modelCount, apiKeyCount, err := loadAnalyticsActiveCounts(ctx, model.AnalyticsRange1D)
	if err != nil {
		t.Fatalf("loadAnalyticsActiveCounts error: %v", err)
	}
	if channelCount != 4 || modelCount != 4 || apiKeyCount != 3 {
		t.Fatalf("active counts = (%d, %d, %d), want (4, 4, 3)", channelCount, modelCount, apiKeyCount)
	}

	providerRows, err := loadAnalyticsProviderRowsFromRelayLogs(ctx, model.AnalyticsRange1D)
	if err != nil {
		t.Fatalf("loadAnalyticsProviderRowsFromRelayLogs error: %v", err)
	}
	if len(providerRows) != 4 || providerRows[31].RequestSuccess != 1 ||
		providerRows[33].RequestSuccess != 1 || providerRows[34].RequestFailed != 1 ||
		providerRows[35].RequestSuccess != 1 {
		t.Fatalf("provider rows = %+v, want normal and NULL-marker channels", providerRows)
	}

	modelRows, err := loadAnalyticsModelRowsFromRelayLogs(ctx, model.AnalyticsRange1D)
	if err != nil {
		t.Fatalf("loadAnalyticsModelRowsFromRelayLogs error: %v", err)
	}
	if len(modelRows) != 4 || modelRows["db-normal-model"].RequestSuccess != 1 ||
		modelRows["db-null-test-model"].RequestSuccess != 1 ||
		modelRows["db-null-key-model"].RequestFailed != 1 ||
		modelRows["db-null-endpoint-model"].RequestSuccess != 1 {
		t.Fatalf("model rows = %+v, want normal and NULL-marker models", modelRows)
	}

	apiKeyRows, err := loadAnalyticsAPIKeyRowsFromRelayLogs(ctx, model.AnalyticsRange1D)
	if err != nil {
		t.Fatalf("loadAnalyticsAPIKeyRowsFromRelayLogs error: %v", err)
	}
	if len(apiKeyRows) != 4 || apiKeyRows["id:51"].RequestSuccess != 1 ||
		apiKeyRows["id:61"].RequestSuccess != 1 ||
		apiKeyRows["name:"].RequestFailed != 1 ||
		apiKeyRows["id:63"].RequestSuccess != 1 {
		t.Fatalf("api key rows = %+v, want normal and NULL-marker keys", apiKeyRows)
	}

	channelModelRows, err := loadAnalyticsChannelModelRowsFromRelayLogs(ctx, model.AnalyticsRange1D, channelModelScope{})
	if err != nil {
		t.Fatalf("loadAnalyticsChannelModelRowsFromRelayLogs error: %v", err)
	}
	if len(channelModelRows) != 4 ||
		channelModelRows["31\x00db-normal-model"].RequestSuccess != 1 ||
		channelModelRows["33\x00db-null-test-model"].RequestSuccess != 1 ||
		channelModelRows["34\x00db-null-key-model"].RequestFailed != 1 ||
		channelModelRows["35\x00db-null-endpoint-model"].RequestSuccess != 1 {
		t.Fatalf("channel-model rows = %+v, want normal and NULL-marker rows", channelModelRows)
	}

	failures, err := loadAnalyticsFailureRows(ctx, time.Unix(now-60, 0))
	if err != nil {
		t.Fatalf("loadAnalyticsFailureRows error: %v", err)
	}
	if len(failures) != 1 || failures["34\x00db-null-key-model\x00db-null-key-model"] == nil ||
		failures["34\x00db-null-key-model\x00db-null-key-model"].FailureCount != 1 {
		t.Fatalf("failure rows = %+v, want only the retained NULL-key failure", failures)
	}

	latency, err := loadLatencyDistribution(ctx, model.AnalyticsRange1D)
	if err != nil {
		t.Fatalf("loadLatencyDistribution error: %v", err)
	}
	if latency.TotalRequests != 4 || latency.AvgMs != 300 || latency.FtutAvgMs != 40 {
		t.Fatalf("latency = %+v, want total=4 avg=300 ftut_avg=40", latency)
	}
}
