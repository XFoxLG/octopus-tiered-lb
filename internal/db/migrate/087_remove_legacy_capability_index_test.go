package migrate

import (
	"fmt"
	"net/url"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/lingyuins/octopus/internal/model"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func testRemoveLegacyCapabilityIndex(t *testing.T, database *gorm.DB) {
	t.Helper()
	if err := database.AutoMigrate(&MigrationRecord{}, &model.ChannelModelCapability{}, &model.StatsTotal{}); err != nil {
		t.Fatal(err)
	}
	if err := database.Create(&MigrationRecord{Version: 86, Status: MigrationRecordStatusSuccess}).Error; err != nil {
		t.Fatal(err)
	}
	evidence := model.ChannelModelCapability{
		ChannelID: 7, ChannelUID: "fixture-channel-7", EndpointID: "endpoint-1",
		Protocol: "chat", ModelName: "fixture-model", Capability: model.CapabilityToolCalling,
		ProbeKeyID: 3, Supported: true, Source: "manual",
		ProbedAt:  time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC),
	}
	if err := database.Create(&evidence).Error; err != nil {
		t.Fatal(err)
	}
	var original model.ChannelModelCapability
	if err := database.First(&original, evidence.ID).Error; err != nil {
		t.Fatal(err)
	}
	stats := model.StatsTotal{ID: 1, StatsMetrics: model.StatsMetrics{
		InputToken: 10000, OutputToken: 2000, RequestSuccess: 12, RequestFailed: 3,
		InputCost: 1.5, OutputCost: 0.25,
	}}
	if err := database.Create(&stats).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Exec(`CREATE UNIQUE INDEX idx_channel_model_capability
		ON channel_model_capabilities(channel_id, model_name, capability)`).Error; err != nil {
		t.Fatal(err)
	}
	other := evidence
	other.ID = 0
	other.EndpointID = "endpoint-2"
	if err := database.Create(&other).Error; err == nil {
		t.Fatal("fixture did not reproduce the obsolete index blocking a different endpoint")
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := runMigrationsWithRecord(database, []Migration{{Version: 87, Up: removeLegacyChannelCapabilityIndex}}); err != nil {
			t.Fatal(err)
		}
	}
	if database.Migrator().HasIndex(&model.ChannelModelCapability{}, channelCapabilityLegacyIndex) {
		t.Fatal("obsolete index survived correction")
	}
	if !database.Migrator().HasIndex(&model.ChannelModelCapability{}, channelCapabilityScopeIndex) {
		t.Fatal("current scoped index was removed")
	}
	var preserved model.ChannelModelCapability
	if err := database.First(&preserved, evidence.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(preserved, original) {
		t.Fatal("correction changed existing capability evidence")
	}
	var preservedStats model.StatsTotal
	if err := database.First(&preservedStats, stats.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(preservedStats, stats) {
		t.Fatal("correction changed historical statistics")
	}
	for _, version := range []int{86, 87} {
		var record MigrationRecord
		if err := database.First(&record, "version = ?", version).Error; err != nil {
			t.Fatal(err)
		}
		if record.Status != MigrationRecordStatusSuccess {
			t.Fatalf("migration %d status changed to %d", version, record.Status)
		}
	}
	other.ID = 0
	if err := database.Create(&other).Error; err != nil {
		t.Fatalf("different endpoint remained blocked: %v", err)
	}
	other.ID = 0
	other.EndpointID = evidence.EndpointID
	other.ProbeKeyID = 4
	if err := database.Create(&other).Error; err != nil {
		t.Fatalf("different key remained blocked: %v", err)
	}
	duplicate := evidence
	duplicate.ID = 0
	if err := database.Create(&duplicate).Error; err == nil {
		t.Fatal("duplicate scope was accepted")
	}
	if err := removeLegacyChannelCapabilityIndex(database); err != nil {
		t.Fatalf("direct rerun failed: %v", err)
	}
}

func TestRemoveLegacyCapabilityIndexSQLite(t *testing.T) {
	database, err := gorm.Open(sqlite.Open(t.TempDir()+"/capability-087.db"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	connection, err := database.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	testRemoveLegacyCapabilityIndex(t, database)
}

func TestRemoveLegacyCapabilityIndexPostgres(t *testing.T) {
	dsn := os.Getenv("OCTOPUS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("dedicated PostgreSQL test database not configured")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" {
		t.Fatal("test PostgreSQL must be local")
	}
	admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	adminSQL, err := admin.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer adminSQL.Close()
	schema := fmt.Sprintf("capability087_%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	defer admin.Exec("DROP SCHEMA " + schema + " CASCADE")
	query := u.Query()
	query.Set("search_path", schema)
	u.RawQuery = query.Encode()
	database, err := gorm.Open(postgres.Open(u.String()), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	connection, err := database.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	testRemoveLegacyCapabilityIndex(t, database)
}
