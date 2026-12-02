package relaylog

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/setting"
	"gorm.io/gorm"
)

func testOrphanContentCleanup(t *testing.T, connection *gorm.DB, cleanup func() error) {
	t.Helper()
	ctx := context.Background()
	if err := connection.AutoMigrate(&model.Channel{}, &model.APIKey{}); err != nil {
		t.Fatal(err)
	}
	for _, parent := range []any{
		&model.Channel{ID: 7, Name: "fixture-channel"},
		&model.APIKey{ID: 3, Name: "fixture-key", APIKey: "fixture-only-not-a-credential"},
	} {
		if err := connection.Create(parent).Error; err != nil {
			t.Fatal(err)
		}
	}
	metrics := model.StatsMetrics{
		InputToken: 10000, OutputToken: 2000, InputCost: 1.5, OutputCost: 0.25,
		RequestSuccess: 12, RequestFailed: 3, WaitTime: 42000,
		NonChatMetrics: model.NonChatMetrics{
			UnattributedToken: 17, BilledToken: 19, EmbeddingInputItems: 3,
			EmbeddingVectors: 3, RerankDocuments: 5, RerankResults: 2,
		},
	}
	statistics := []any{
		&model.StatsTotal{ID: 1, StatsMetrics: metrics},
		&model.StatsHourly{Hour: 1, Date: "20261202", StatsMetrics: metrics},
		&model.StatsDaily{Date: "20261202", StatsMetrics: metrics},
		&model.StatsChannel{ChannelID: 7, StatsMetrics: metrics},
		&model.StatsAPIKey{APIKeyID: 3, StatsMetrics: metrics},
		&model.StatsModel{ID: 1, Name: "fixture-model", ChannelID: 7, StatsMetrics: metrics},
		&model.StatsDailyChannel{Date: "20261202", ChannelID: 7, ChannelName: "fixture-channel", StatsMetrics: metrics},
		&model.StatsDailyModel{Date: "20261202", ModelName: "fixture-model", StatsMetrics: metrics},
		&model.StatsDailyAPIKey{Date: "20261202", APIKeyID: 3, Name: "fixture-key", StatsMetrics: metrics},
		&model.StatsDailyChannelModel{Date: "20261202", ChannelID: 7, ModelName: "fixture-model", StatsMetrics: metrics},
	}
	statisticsTables := make([]string, 0, len(statistics))
	for _, row := range statistics {
		if err := connection.AutoMigrate(row); err != nil {
			t.Fatal(err)
		}
		if err := connection.Create(row).Error; err != nil {
			t.Fatal(err)
		}
		statement := &gorm.Statement{DB: connection}
		if err := statement.Parse(row); err != nil {
			t.Fatal(err)
		}
		statisticsTables = append(statisticsTables, statement.Table)
	}
	parents := []model.RelayLog{
		{ID: 101, Time: time.Now().Unix(), RequestModelName: "fixture-model", InputTokens: 123, OutputTokens: 45, RequestContent: "preserve-request", ResponseContent: "preserve-response"},
		{ID: 102, Time: time.Now().Unix(), RequestModelName: "second-model", InputTokens: 67, OutputTokens: 89},
	}
	if err := connection.Create(&parents).Error; err != nil {
		t.Fatal(err)
	}
	attempt := model.RelayLogAttempt{RelayLogID: 101, AttemptNum: 1, ChannelID: 7, ModelName: "fixture-model", Status: "success"}
	if err := connection.Create(&attempt).Error; err != nil {
		t.Fatal(err)
	}
	shared, err := buildRelayLogContentBlob(bytes.Repeat([]byte("shared-body\x00\xff"), 300), 100)
	if err != nil {
		t.Fatal(err)
	}
	owned, err := buildRelayLogContentBlob([]byte("surviving-private-body"), 100)
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := buildRelayLogContentBlob([]byte("orphan-only-body"), 100)
	if err != nil {
		t.Fatal(err)
	}
	unreferenced, err := buildRelayLogContentBlob([]byte("unreferenced-body"), 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, blob := range []*model.RelayLogContentBlob{shared, owned, orphan, unreferenced} {
		if err := connection.Create(blob).Error; err != nil {
			t.Fatal(err)
		}
	}
	refs := []model.RelayLogContentRef{
		{ID: 11, RelayLogID: 101, Kind: "body", State: "ready", BlobDigest: shared.Digest},
		{ID: 12, RelayLogID: 102, Kind: "body", State: "ready", BlobDigest: owned.Digest},
		{ID: 13, RelayLogID: 102, Kind: "disabled-slot", State: "disabled"},
		{ID: 21, RelayLogID: 991, Kind: "body", State: "ready", BlobDigest: shared.Digest},
		{ID: 22, RelayLogID: 992, Kind: "body", State: "ready", BlobDigest: orphan.Digest},
		{ID: 23, RelayLogID: 993, Kind: "unavailable-slot", State: "unavailable"},
	}
	if err := connection.Create(&refs).Error; err != nil {
		t.Fatal(err)
	}
	readRows := func(query *gorm.DB) []map[string]any {
		t.Helper()
		var rows []map[string]any
		if err := query.Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		return rows
	}
	snapshot := func() map[string][]map[string]any {
		result := map[string][]map[string]any{
			"channels": readRows(connection.Table("channels").Order("id")),
			"api_keys": readRows(connection.Table("api_keys").Order("id")),
			"logs":     readRows(connection.Table("relay_logs").Order("id")),
			"attempts": readRows(connection.Table("relay_log_attempts").Order("id")),
			"refs":     readRows(connection.Table("relay_log_content_refs").Where("relay_log_id IN ?", []int64{101, 102}).Order("id")),
			"blobs":    readRows(connection.Table("relay_log_content_blobs").Where("digest IN ?", []string{shared.Digest, owned.Digest}).Order("digest")),
		}
		for _, table := range statisticsTables {
			result[table] = readRows(connection.Table(table))
		}
		return result
	}
	before := snapshot()
	for run := 0; run < 2; run++ {
		if err := cleanup(); err != nil {
			t.Fatalf("cleanup run %d: %v", run, err)
		}
		if !reflect.DeepEqual(snapshot(), before) {
			t.Fatal("cleanup changed surviving logs, attempts, references, blob bytes, or historical statistics")
		}
		var refCount, blobCount int64
		if err := connection.Model(&model.RelayLogContentRef{}).Count(&refCount).Error; err != nil {
			t.Fatal(err)
		}
		if err := connection.Model(&model.RelayLogContentBlob{}).Count(&blobCount).Error; err != nil {
			t.Fatal(err)
		}
		if refCount != 3 || blobCount != 2 {
			t.Fatalf("orphan content remains: refs=%d blobs=%d", refCount, blobCount)
		}
	}

	// A blob-delete failure must roll back reference deletion as well.
	if err := connection.Create(orphan).Error; err != nil {
		t.Fatal(err)
	}
	failedRef := model.RelayLogContentRef{ID: 31, RelayLogID: 994, Kind: "body", State: "ready", BlobDigest: orphan.Digest}
	if err := connection.Create(&failedRef).Error; err != nil {
		t.Fatal(err)
	}
	injected := errors.New("fixture blob deletion failure")
	callback := "test:orphan_blob_delete_failure"
	if err := connection.Callback().Delete().Before("gorm:delete").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "relay_log_content_blobs" {
			tx.AddError(injected)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Callback().Delete().Remove(callback) })
	if err := deleteOrphanedRelayLogContents(ctx, connection); !errors.Is(err, injected) {
		t.Fatalf("blob failure was hidden: %v", err)
	}
	if err := connection.First(&model.RelayLogContentRef{}, failedRef.ID).Error; err != nil {
		t.Fatalf("reference deletion was not rolled back: %v", err)
	}
	if err := connection.First(&model.RelayLogContentBlob{}, "digest = ?", orphan.Digest).Error; err != nil {
		t.Fatalf("failed blob deletion lost data: %v", err)
	}
	if err := connection.Callback().Delete().Remove(callback); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(); err != nil {
		t.Fatalf("cleanup could not recover after a rolled-back failure: %v", err)
	}
	if !reflect.DeepEqual(snapshot(), before) {
		t.Fatal("retry changed preserved data")
	}
}

func TestOrphanContentMaintenanceSQLite(t *testing.T) {
	connection := initializeRelayLogContentTestDatabase(t)
	// Retention disabled must still remove references to logs already deleted.
	for _, key := range []model.SettingKey{model.SettingKeyRelayLogContentKeepPeriod, model.SettingKeyRelayLogContentKeepSizeMB} {
		if err := setting.SetString(key, "0"); err != nil {
			t.Fatal(err)
		}
	}
	testOrphanContentCleanup(t, connection, func() error {
		return maintainRelayLogContent(context.Background(), connection)
	})
}

func TestOrphanContentCleanupPostgres(t *testing.T) {
	connection, _ := relayLogPostgresFixture(t)
	testOrphanContentCleanup(t, connection, func() error {
		return deleteOrphanedRelayLogContents(context.Background(), connection)
	})
}
