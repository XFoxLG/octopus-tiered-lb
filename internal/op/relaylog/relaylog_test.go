package relaylog

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/lingyuins/octopus/internal/db"
	"github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/setting"
)

func TestRelayLogFlushToDBSkipsDuplicateIDsAndTruncatesCache(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "relaylog.db")
	if err := db.InitDB("sqlite", dsn, false); err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	existing := model.RelayLog{ID: 101, Time: 1, RequestModelName: "existing"}
	if err := db.GetDB().Create(&existing).Error; err != nil {
		t.Fatalf("seed relay log failed: %v", err)
	}

	relayLogCacheLock.Lock()
	relayLogCache = []model.RelayLog{
		{ID: 101, Time: 2, RequestModelName: "duplicate"},
		{ID: 102, Time: 3, RequestModelName: "new"},
	}
	relayLogCacheLock.Unlock()
	t.Cleanup(func() {
		relayLogCacheLock.Lock()
		relayLogCache = make([]model.RelayLog, 0, relayLogMaxSize)
		relayLogCacheLock.Unlock()
	})

	if err := relayLogFlushToDB(context.Background()); err != nil {
		t.Fatalf("relayLogFlushToDB returned error: %v", err)
	}

	var count int64
	if err := db.GetDB().Model(&model.RelayLog{}).Count(&count).Error; err != nil {
		t.Fatalf("count relay logs failed: %v", err)
	}
	if count != 2 {
		t.Fatalf("relay log count = %d, want 2", count)
	}

	var inserted model.RelayLog
	if err := db.GetDB().First(&inserted, "id = ?", 102).Error; err != nil {
		t.Fatalf("new relay log was not inserted: %v", err)
	}

	relayLogCacheLock.Lock()
	cacheLen := len(relayLogCache)
	relayLogCacheLock.Unlock()
	if cacheLen != 0 {
		t.Fatalf("relay log cache len = %d, want 0", cacheLen)
	}
}

func TestRelayLogCleanupAll(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "relaylog-cleanup.db")
	if err := db.InitDB("sqlite", dsn, false); err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// Seed DB with a mix of success and error logs
	seed := []model.RelayLog{
		{ID: 401, Time: 1, RequestModelName: "model-a", Error: ""},
		{ID: 402, Time: 2, RequestModelName: "model-b", Error: "timeout"},
		{ID: 403, Time: 3, RequestModelName: "model-c", Error: ""},
	}
	if err := db.GetDB().Create(&seed).Error; err != nil {
		t.Fatalf("seed relay logs failed: %v", err)
	}

	// Seed matching attempts so we can assert they are cleared together with
	// relay_logs (no orphaned rows left behind).
	seedAttempts := []model.RelayLogAttempt{
		{ID: 1, RelayLogID: 401, ChannelID: 10, Time: 1, Status: string(model.AttemptSuccess)},
		{ID: 2, RelayLogID: 402, ChannelID: 11, Time: 2, Status: string(model.AttemptFailed)},
	}
	if err := db.GetDB().Create(&seedAttempts).Error; err != nil {
		t.Fatalf("seed relay log attempts failed: %v", err)
	}

	var before int64
	db.GetDB().Model(&model.RelayLog{}).Count(&before)
	if before != 3 {
		t.Fatalf("expected 3 seeded logs, got %d", before)
	}

	if err := relayLogCleanupAll(context.Background()); err != nil {
		t.Fatalf("relayLogCleanupAll returned error: %v", err)
	}

	var after int64
	if err := db.GetDB().Model(&model.RelayLog{}).Count(&after).Error; err != nil {
		t.Fatalf("count after cleanup failed: %v", err)
	}
	if after != 0 {
		t.Fatalf("relay log count = %d, want 0 (all logs should be deleted)", after)
	}

	// attempts must be cleared too, otherwise they become orphans that the
	// analytics INNER JOIN silently drops.
	var attemptAfter int64
	if err := db.GetDB().Model(&model.RelayLogAttempt{}).Count(&attemptAfter).Error; err != nil {
		t.Fatalf("count attempts after cleanup failed: %v", err)
	}
	if attemptAfter != 0 {
		t.Fatalf("relay_log_attempts count = %d, want 0 (no orphaned attempts)", attemptAfter)
	}
}

// TestRelayLogCleanupDeletesAttemptsWithDaysPeriod 验证按天清理（keepPeriod）删除
// 过期 relay_logs 时同步删除对应的 relay_log_attempts，避免留下孤儿行被 analytics
// 的 INNER JOIN 排除（issue #93：渠道×模型/利用率卡片数据随旧日志清理逐渐消失）。
func TestRelayLogCleanupDeletesAttemptsWithDaysPeriod(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "relaylog-cleanup-days.db")
	if err := db.InitDB("sqlite", dsn, false); err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := setting.RefreshCache(context.Background()); err != nil {
		t.Fatalf("RefreshCache failed: %v", err)
	}

	// keepCount=0 走按天分支；keepPeriod=1 仅保留最近 1 天。
	if err := setting.SetString(model.SettingKeyRelayLogKeepCount, "0"); err != nil {
		t.Fatalf("set keep count failed: %v", err)
	}
	if err := setting.SetString(model.SettingKeyRelayLogKeepPeriod, "1"); err != nil {
		t.Fatalf("set keep period failed: %v", err)
	}

	// 旧日志（早于 1 天阈值）会被清理，新日志保留。
	cutoff := time.Now().Add(-1 * 24 * time.Hour).Unix()
	oldTime := cutoff - 3600
	newTime := time.Now().Unix()

	oldLogs := []model.RelayLog{
		{ID: 501, Time: oldTime, RequestModelName: "old-model-a", ChannelId: 10},
		{ID: 502, Time: oldTime, RequestModelName: "old-model-b", ChannelId: 11},
	}
	newLog := model.RelayLog{ID: 503, Time: newTime, RequestModelName: "new-model", ChannelId: 12}
	if err := db.GetDB().Create(&oldLogs).Error; err != nil {
		t.Fatalf("seed old relay logs failed: %v", err)
	}
	if err := db.GetDB().Create(&newLog).Error; err != nil {
		t.Fatalf("seed new relay log failed: %v", err)
	}

	// 旧日志各带一条 attempt，新日志带一条 attempt。
	seedAttempts := []model.RelayLogAttempt{
		{ID: 1, RelayLogID: 501, ChannelID: 10, ModelName: "old-model-a", Time: oldTime, Status: string(model.AttemptFailed)},
		{ID: 2, RelayLogID: 502, ChannelID: 11, ModelName: "old-model-b", Time: oldTime, Status: string(model.AttemptSuccess)},
		{ID: 3, RelayLogID: 503, ChannelID: 12, ModelName: "new-model", Time: newTime, Status: string(model.AttemptSuccess)},
	}
	if err := db.GetDB().Create(&seedAttempts).Error; err != nil {
		t.Fatalf("seed attempts failed: %v", err)
	}

	if err := relayLogCleanup(context.Background()); err != nil {
		t.Fatalf("relayLogCleanup returned error: %v", err)
	}

	// relay_logs：旧的两条删除，新的保留。
	var logCount int64
	if err := db.GetDB().Model(&model.RelayLog{}).Count(&logCount).Error; err != nil {
		t.Fatalf("count relay logs failed: %v", err)
	}
	if logCount != 1 {
		t.Fatalf("relay log count = %d, want 1 (only the new log survives)", logCount)
	}

	// relay_log_attempts：旧的两条同步删除，无孤儿，新的保留。
	var attemptCount int64
	if err := db.GetDB().Model(&model.RelayLogAttempt{}).Count(&attemptCount).Error; err != nil {
		t.Fatalf("count attempts failed: %v", err)
	}
	if attemptCount != 1 {
		t.Fatalf("relay_log_attempts count = %d, want 1 (old attempts deleted with their logs)", attemptCount)
	}

	// 关键断言：无孤儿——每条剩余 attempt 都能 JOIN 到 relay_logs。
	var orphanCount int64
	if err := db.GetDB().Raw(`SELECT COUNT(*) FROM relay_log_attempts a
		LEFT JOIN relay_logs l ON l.id = a.relay_log_id
		WHERE l.id IS NULL`).Scan(&orphanCount).Error; err != nil {
		t.Fatalf("count orphan attempts failed: %v", err)
	}
	if orphanCount != 0 {
		t.Fatalf("orphan attempt count = %d, want 0 (no attempts without a matching relay_log)", orphanCount)
	}
}

func TestRelayLogListExcludesConfiguredGroups(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "relaylog-exclude.db")
	if err := db.InitDB("sqlite", dsn, false); err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := setting.RefreshCache(context.Background()); err != nil {
		t.Fatalf("RefreshCache failed: %v", err)
	}

	// 日志保存关闭：RelayLogList 只读内存缓存，便于断言过滤行为。
	if err := setting.SetString(model.SettingKeyRelayLogKeepEnabled, "false"); err != nil {
		t.Fatalf("disable relay log keep failed: %v", err)
	}
	if err := setting.SetString(model.SettingKeyLogExcludedGroups, `["stress-test"]`); err != nil {
		t.Fatalf("set excluded groups failed: %v", err)
	}

	restore := SetCacheForTest([]model.RelayLog{
		{ID: 1, Time: 1, RequestModelName: "gpt-4"},
		{ID: 2, Time: 2, RequestModelName: "stress-test"},
		{ID: 3, Time: 3, RequestModelName: "claude"},
		{ID: 4, Time: 4, RequestModelName: "stress-test"},
	})
	t.Cleanup(restore)

	logs, err := RelayLogList(context.Background(), LogFilter{}, 1, 50)
	if err != nil {
		t.Fatalf("RelayLogList returned error: %v", err)
	}
	if len(logs) != 2 {
		t.Fatalf("RelayLogList returned %d logs, want 2 (stress-test excluded)", len(logs))
	}
	for _, l := range logs {
		if l.RequestModelName == "stress-test" {
			t.Fatalf("excluded group log leaked into result: id=%d", l.ID)
		}
	}

	// 清空屏蔽配置后，全部日志都应返回。
	if err := setting.SetString(model.SettingKeyLogExcludedGroups, "[]"); err != nil {
		t.Fatalf("clear excluded groups failed: %v", err)
	}
	logs, err = RelayLogList(context.Background(), LogFilter{}, 1, 50)
	if err != nil {
		t.Fatalf("RelayLogList returned error: %v", err)
	}
	if len(logs) != 4 {
		t.Fatalf("RelayLogList returned %d logs, want 4 (no exclusion)", len(logs))
	}
}

func TestRelayLogStreamExcluded(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "relaylog-stream-exclude.db")
	if err := db.InitDB("sqlite", dsn, false); err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := setting.RefreshCache(context.Background()); err != nil {
		t.Fatalf("RefreshCache failed: %v", err)
	}
	if err := setting.SetString(model.SettingKeyLogExcludedGroups, `["stress-test"]`); err != nil {
		t.Fatalf("set excluded groups failed: %v", err)
	}

	if !RelayLogStreamExcluded("stress-test") {
		t.Fatalf("expected stress-test to be excluded from stream")
	}
	if RelayLogStreamExcluded("gpt-4") {
		t.Fatalf("expected gpt-4 to NOT be excluded from stream")
	}
}

func TestRelayLogCleanupAllFastClearAllowsReinsert(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "relaylog-fastclear.db")
	if err := db.InitDB("sqlite", dsn, false); err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	seed := []model.RelayLog{
		{ID: 1, Time: 1, RequestModelName: "a"},
		{ID: 2, Time: 2, RequestModelName: "b"},
		{ID: 3, Time: 3, RequestModelName: "c"},
	}
	if err := db.GetDB().Create(&seed).Error; err != nil {
		t.Fatalf("seed relay logs failed: %v", err)
	}

	// FastClearTable 走 DROP + AutoMigrate 重建（SQLite）。
	if err := relayLogCleanupAll(context.Background()); err != nil {
		t.Fatalf("relayLogCleanupAll returned error: %v", err)
	}

	var count int64
	if err := db.GetDB().Model(&model.RelayLog{}).Count(&count).Error; err != nil {
		t.Fatalf("count after fast clear failed: %v", err)
	}
	if count != 0 {
		t.Fatalf("relay log count = %d, want 0 after fast clear", count)
	}

	// 重建后表与索引应可正常工作：再次写入并按时间范围查询。
	if err := db.GetDB().Create(&model.RelayLog{ID: 10, Time: 100, RequestModelName: "reinsert"}).Error; err != nil {
		t.Fatalf("reinsert after fast clear failed: %v", err)
	}
	var got model.RelayLog
	if err := db.GetDB().Where("time >= ?", 50).First(&got).Error; err != nil {
		t.Fatalf("query by time index after rebuild failed: %v", err)
	}
	if got.ID != 10 {
		t.Fatalf("reinserted row id = %d, want 10", got.ID)
	}
}

func TestRelayLogSeparateLogDBRoutesWrites(t *testing.T) {
	mainPath := filepath.Join(t.TempDir(), "main.db")
	if err := db.InitDB("sqlite", mainPath, false); err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	logPath := filepath.Join(t.TempDir(), "logs.db")
	if err := db.InitLogDB("sqlite", logPath, false); err != nil {
		t.Fatalf("InitLogDB failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := setting.RefreshCache(context.Background()); err != nil {
		t.Fatalf("RefreshCache failed: %v", err)
	}

	// Seed the in-memory cache and flush; logs must land on the log DB.
	restore := SetCacheForTest([]model.RelayLog{
		{ID: 1, Time: 1, RequestModelName: "m1"},
		{ID: 2, Time: 2, RequestModelName: "m2"},
	})
	t.Cleanup(restore)

	if err := relayLogFlushToDB(context.Background()); err != nil {
		t.Fatalf("relayLogFlushToDB failed: %v", err)
	}

	// Log DB should hold the rows.
	var logCount int64
	if err := db.GetLogDB().Model(&model.RelayLog{}).Count(&logCount).Error; err != nil {
		t.Fatalf("count log DB failed: %v", err)
	}
	if logCount != 2 {
		t.Fatalf("log DB relay log count = %d, want 2", logCount)
	}

	// Main DB's relay_logs table must remain empty (writes did not leak there).
	var mainCount int64
	if err := db.GetDB().Model(&model.RelayLog{}).Count(&mainCount).Error; err != nil {
		t.Fatalf("count main DB failed: %v", err)
	}
	if mainCount != 0 {
		t.Fatalf("main DB relay log count = %d, want 0 (logs must not leak to main DB)", mainCount)
	}
}

func TestRelayLogApplyKeepEnabledClosesAndReopensLogDB(t *testing.T) {
	mainPath := filepath.Join(t.TempDir(), "main.db")
	if err := db.InitDB("sqlite", mainPath, false); err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	logPath := filepath.Join(t.TempDir(), "logs.db")
	if err := db.InitLogDB("sqlite", logPath, false); err != nil {
		t.Fatalf("InitLogDB failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// Disabling logs clears and disconnects the separate log DB.
	if err := ApplyKeepEnabledChange(context.Background(), false); err != nil {
		t.Fatalf("ApplyKeepEnabledChange(false) failed: %v", err)
	}
	if db.GetLogDB() != nil {
		t.Fatalf("GetLogDB() should be nil after disabling logs in separate mode")
	}

	// Re-enabling reconnects.
	if err := ApplyKeepEnabledChange(context.Background(), true); err != nil {
		t.Fatalf("ApplyKeepEnabledChange(true) failed: %v", err)
	}
	if db.GetLogDB() == nil {
		t.Fatalf("GetLogDB() should be non-nil after re-enabling logs")
	}
}

// TestRelayLogListReadsPersistedCacheColumns 验证列表查询直接返回落库的
// semantic_cache_hit / cache_read_tokens 列，而不再读取并解析 response_content
// 大字段——这是日志列表加载缓慢问题的核心修复点。
func TestRelayLogListReadsPersistedCacheColumns(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "relaylog-cachecols.db")
	if err := db.InitDB("sqlite", dsn, false); err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	// 显式声明共用主库模式，清除可能被前序「独立日志库」测试残留的全局
	// logDBType 状态（CloseLogDB 在关闭后仍保留 logDBType 供 Reopen 使用），
	// 否则 GetLogDB 会走独立库分支返回 nil，跳过本测试需要的 DB 查询。
	if err := db.InitLogDB("", "", false); err != nil {
		t.Fatalf("InitLogDB(shared) failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := setting.RefreshCache(context.Background()); err != nil {
		t.Fatalf("RefreshCache failed: %v", err)
	}
	// 启用日志保存，让列表查询走 DB 分支。
	if err := setting.SetString(model.SettingKeyRelayLogKeepEnabled, "true"); err != nil {
		t.Fatalf("enable relay log keep failed: %v", err)
	}

	// 落库时大字段是一个无法解析出缓存信号的占位串：若查询仍依赖解析
	// response_content，下面对 cache 列的断言就会失败。
	seed := []model.RelayLog{
		{ID: 1, Time: 1, RequestModelName: "gpt-4", SemanticCacheHit: true, CacheReadTokens: 0, ResponseContent: "not-json"},
		{ID: 2, Time: 2, RequestModelName: "claude", SemanticCacheHit: false, CacheReadTokens: 123, CacheWriteTokens: 456, ResponseContent: "not-json"},
	}
	if err := db.GetDB().Create(&seed).Error; err != nil {
		t.Fatalf("seed relay logs failed: %v", err)
	}

	logs, err := RelayLogList(context.Background(), LogFilter{}, 1, 50)
	if err != nil {
		t.Fatalf("RelayLogList returned error: %v", err)
	}
	if len(logs) != 2 {
		t.Fatalf("RelayLogList returned %d logs, want 2", len(logs))
	}

	byID := make(map[int64]model.RelayLogListItem, len(logs))
	for _, l := range logs {
		byID[l.ID] = l
	}
	if !byID[1].SemanticCacheHit {
		t.Fatalf("log 1 SemanticCacheHit = false, want true (should come from persisted column)")
	}
	if byID[2].CacheReadTokens != 123 {
		t.Fatalf("log 2 CacheReadTokens = %d, want 123 (should come from persisted column)", byID[2].CacheReadTokens)
	}
	if byID[2].CacheWriteTokens != 456 {
		t.Fatalf("list cache-write tokens = %d, want 456", byID[2].CacheWriteTokens)
	}
	detail, err := RelayLogGetByID(context.Background(), 2)
	if err != nil || detail == nil || detail.CacheWriteTokens != 456 {
		t.Fatalf("detail lost persisted cache-write tokens, err=%v", err)
	}
	preview, err := RelayLogPreviewByID(context.Background(), 2)
	if err != nil || preview == nil || preview.CacheWriteTokens != 456 {
		t.Fatalf("preview lost persisted cache-write tokens, err=%v", err)
	}
}

// TestRelayLogListFiltersByFields 覆盖 LogFilter 各筛选维度在内存缓存路径上的行为
// （关闭日志保存，RelayLogList 只读缓存）。DB 路径的筛选条件与缓存路径一一对应，
// 此处以缓存路径为代表做行为断言。
func TestRelayLogListFiltersByFields(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "relaylog-filter.db")
	if err := db.InitDB("sqlite", dsn, false); err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := setting.RefreshCache(context.Background()); err != nil {
		t.Fatalf("RefreshCache failed: %v", err)
	}
	// 关闭日志保存：RelayLogList 只读内存缓存，便于断言筛选行为。
	if err := setting.SetString(model.SettingKeyRelayLogKeepEnabled, "false"); err != nil {
		t.Fatalf("disable relay log keep failed: %v", err)
	}

	restore := SetCacheForTest([]model.RelayLog{
		{ID: 1, Time: 10, RequestModelName: "gpt-4o", ActualModelName: "gpt-4o-2024", ChannelId: 100, RequestAPIKeyID: 7, EndpointType: "chat", Error: ""},
		{ID: 2, Time: 20, RequestModelName: "claude-3", ActualModelName: "claude-3-opus", ChannelId: 200, RequestAPIKeyID: 8, EndpointType: "messages", Error: "timeout"},
		{ID: 3, Time: 30, RequestModelName: "gpt-4o-mini", ActualModelName: "gpt-4o-mini", ChannelId: 100, RequestAPIKeyID: 7, EndpointType: "chat", Error: ""},
		{ID: 4, Time: 40, RequestModelName: "gemini", ActualModelName: "gemini-pro", ChannelId: 300, RequestAPIKeyID: 9, EndpointType: "chat", Error: "rate_limit"},
	})
	t.Cleanup(restore)

	// 结果按「新 -> 旧」顺序返回，这里按 ID 断言。
	ids := func(logs []model.RelayLogListItem) []int64 {
		out := make([]int64, 0, len(logs))
		for _, l := range logs {
			out = append(out, l.ID)
		}
		return out
	}
	equal := func(got []int64, want ...int64) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}

	t.Run("model substring matches request or actual", func(t *testing.T) {
		// 大小写不敏感：命中 request(gpt-4o) 与 actual/mini
		logs, err := RelayLogList(context.Background(), LogFilter{Model: "GPT-4O"}, 1, 50)
		if err != nil {
			t.Fatalf("RelayLogList error: %v", err)
		}
		if got := ids(logs); !equal(got, 3, 1) {
			t.Fatalf("model filter got %v, want [3 1]", got)
		}
	})

	t.Run("model matches actual_model_name", func(t *testing.T) {
		logs, err := RelayLogList(context.Background(), LogFilter{Model: "opus"}, 1, 50)
		if err != nil {
			t.Fatalf("RelayLogList error: %v", err)
		}
		if got := ids(logs); !equal(got, 2) {
			t.Fatalf("actual model filter got %v, want [2]", got)
		}
	})

	t.Run("channel_id", func(t *testing.T) {
		logs, err := RelayLogList(context.Background(), LogFilter{ChannelID: intPtr(100)}, 1, 50)
		if err != nil {
			t.Fatalf("RelayLogList error: %v", err)
		}
		if got := ids(logs); !equal(got, 3, 1) {
			t.Fatalf("channel filter got %v, want [3 1]", got)
		}
	})

	t.Run("api_key_id", func(t *testing.T) {
		logs, err := RelayLogList(context.Background(), LogFilter{APIKeyID: intPtr(8)}, 1, 50)
		if err != nil {
			t.Fatalf("RelayLogList error: %v", err)
		}
		if got := ids(logs); !equal(got, 2) {
			t.Fatalf("api key filter got %v, want [2]", got)
		}
	})

	t.Run("endpoint_type", func(t *testing.T) {
		logs, err := RelayLogList(context.Background(), LogFilter{EndpointType: "chat"}, 1, 50)
		if err != nil {
			t.Fatalf("RelayLogList error: %v", err)
		}
		if got := ids(logs); !equal(got, 4, 3, 1) {
			t.Fatalf("endpoint type filter got %v, want [4 3 1]", got)
		}
	})

	t.Run("has_error true", func(t *testing.T) {
		tt := true
		logs, err := RelayLogList(context.Background(), LogFilter{HasError: &tt}, 1, 50)
		if err != nil {
			t.Fatalf("RelayLogList error: %v", err)
		}
		if got := ids(logs); !equal(got, 4, 2) {
			t.Fatalf("hasError=true filter got %v, want [4 2]", got)
		}
	})

	t.Run("has_error false", func(t *testing.T) {
		ff := false
		logs, err := RelayLogList(context.Background(), LogFilter{HasError: &ff}, 1, 50)
		if err != nil {
			t.Fatalf("RelayLogList error: %v", err)
		}
		if got := ids(logs); !equal(got, 3, 1) {
			t.Fatalf("hasError=false filter got %v, want [3 1]", got)
		}
	})

	t.Run("combined filters narrow results", func(t *testing.T) {
		// channel 100 的日志均成功，叠加 HasError=true 应为空
		tt := true
		logs, err := RelayLogList(context.Background(), LogFilter{ChannelID: intPtr(100), HasError: &tt}, 1, 50)
		if err != nil {
			t.Fatalf("RelayLogList error: %v", err)
		}
		if len(logs) != 0 {
			t.Fatalf("combined filter got %v, want empty", ids(logs))
		}
	})
}

// TestRelayLogListFiltersByModels 覆盖 issue #117 的 Models 多模型精确匹配。
// 验证：精确匹配 request_model_name / actual_model_name、大小写不敏感、
// 多模型 OR、与 Model 模糊匹配共存、DB 路径行为与缓存路径一致。
func TestRelayLogListFiltersByModels(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "relaylog-models.db")
	if err := db.InitDB("sqlite", dsn, false); err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := setting.RefreshCache(context.Background()); err != nil {
		t.Fatalf("RefreshCache failed: %v", err)
	}
	// 关闭日志保存：先测缓存路径。
	if err := setting.SetString(model.SettingKeyRelayLogKeepEnabled, "false"); err != nil {
		t.Fatalf("disable relay log keep failed: %v", err)
	}

	seed := []model.RelayLog{
		{ID: 1, Time: 10, RequestModelName: "gpt-4o", ActualModelName: "gpt-4o-2024"},
		{ID: 2, Time: 20, RequestModelName: "claude-3", ActualModelName: "claude-3-opus"},
		{ID: 3, Time: 30, RequestModelName: "gpt-4o-mini", ActualModelName: "gpt-4o-mini"},
		{ID: 4, Time: 40, RequestModelName: "gemini", ActualModelName: "gemini-pro"},
	}
	restore := SetCacheForTest(seed)
	t.Cleanup(restore)

	ids := func(logs []model.RelayLogListItem) []int64 {
		out := make([]int64, 0, len(logs))
		for _, l := range logs {
			out = append(out, l.ID)
		}
		return out
	}
	equal := func(got []int64, want ...int64) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}

	// 单个模型精确匹配 request_model_name（大小写不敏感）
	t.Run("single model matches request_model_name", func(t *testing.T) {
		logs, err := RelayLogList(context.Background(), LogFilter{Models: []string{"GPT-4o"}}, 1, 50)
		if err != nil {
			t.Fatalf("RelayLogList error: %v", err)
		}
		if got := ids(logs); !equal(got, 1) {
			t.Fatalf("models filter got %v, want [1]", got)
		}
	})

	// 单个模型精确匹配 actual_model_name
	t.Run("single model matches actual_model_name", func(t *testing.T) {
		logs, err := RelayLogList(context.Background(), LogFilter{Models: []string{"claude-3-opus"}}, 1, 50)
		if err != nil {
			t.Fatalf("RelayLogList error: %v", err)
		}
		if got := ids(logs); !equal(got, 2) {
			t.Fatalf("models filter got %v, want [2]", got)
		}
	})

	// 多模型 OR：命中多个日志，按「新 -> 旧」返回
	t.Run("multiple models OR", func(t *testing.T) {
		logs, err := RelayLogList(context.Background(), LogFilter{Models: []string{"gpt-4o", "gemini"}}, 1, 50)
		if err != nil {
			t.Fatalf("RelayLogList error: %v", err)
		}
		if got := ids(logs); !equal(got, 4, 1) {
			t.Fatalf("models filter got %v, want [4 1]", got)
		}
	})

	// 精确匹配不命中子串：gpt-4o 不应匹配 gpt-4o-mini
	t.Run("exact match does not match substring", func(t *testing.T) {
		logs, err := RelayLogList(context.Background(), LogFilter{Models: []string{"gpt-4o"}}, 1, 50)
		if err != nil {
			t.Fatalf("RelayLogList error: %v", err)
		}
		for _, l := range logs {
			if l.ID == 3 {
				t.Fatalf("models exact match should not hit gpt-4o-mini (id=3), got %v", ids(logs))
			}
		}
	})

	// Models 与 Model 模糊匹配共存（OR 关系）
	t.Run("models OR model fuzzy", func(t *testing.T) {
		// Models 精确 gpt-4o-mini（命中 id=3），Model 模糊 opus（命中 id=2）→ [3 2]
		logs, err := RelayLogList(context.Background(), LogFilter{Models: []string{"gpt-4o-mini"}, Model: "opus"}, 1, 50)
		if err != nil {
			t.Fatalf("RelayLogList error: %v", err)
		}
		if got := ids(logs); !equal(got, 3, 2) {
			t.Fatalf("models+model OR got %v, want [3 2]", got)
		}
	})

	// 空白条目被忽略，不报错
	t.Run("whitespace entries ignored", func(t *testing.T) {
		logs, err := RelayLogList(context.Background(), LogFilter{Models: []string{"  ", "gpt-4o", ""}}, 1, 50)
		if err != nil {
			t.Fatalf("RelayLogList error: %v", err)
		}
		if got := ids(logs); !equal(got, 1) {
			t.Fatalf("models filter with whitespace got %v, want [1]", got)
		}
	})

	// --- DB 路径验证：开启日志保存，清空缓存，让查询走数据库 ---
	t.Run("db path multiple models OR", func(t *testing.T) {
		if err := setting.SetString(model.SettingKeyRelayLogKeepEnabled, "true"); err != nil {
			t.Fatalf("enable relay log keep failed: %v", err)
		}
		// 写入 DB
		if err := db.GetDB().Create(&seed).Error; err != nil {
			t.Fatalf("seed relay logs to DB failed: %v", err)
		}
		// 清空缓存，强制走 DB 路径
		restoreCache := SetCacheForTest(nil)
		t.Cleanup(restoreCache)

		logs, err := RelayLogList(context.Background(), LogFilter{Models: []string{"gpt-4o", "gemini"}}, 1, 50)
		if err != nil {
			t.Fatalf("RelayLogList db path error: %v", err)
		}
		if got := ids(logs); !equal(got, 4, 1) {
			t.Fatalf("models filter db path got %v, want [4 1]", got)
		}
	})
}
func intPtr(v int) *int { return &v }
