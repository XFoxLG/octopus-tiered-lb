package migrate

import (
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestAnthropicPromptCacheMigrationDefaultsAndIdempotency(t *testing.T) {
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := addAnthropicPromptCache(database); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`CREATE TABLE channels (id INTEGER PRIMARY KEY, name TEXT)`,
		`INSERT INTO channels (id, name) VALUES (1, 'fixture')`,
		`CREATE TABLE relay_logs (id INTEGER PRIMARY KEY, input_tokens INTEGER)`,
		`INSERT INTO relay_logs (id, input_tokens) VALUES (1, 1200)`,
	} {
		if err := database.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := addAnthropicPromptCache(database); err != nil {
		t.Fatal(err)
	}
	var channel struct{ AnthropicAutoCachingEnabled bool }
	var log struct{ InputTokens, CacheWriteTokens int }
	if err := database.Table("channels").First(&channel).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Table("relay_logs").First(&log).Error; err != nil {
		t.Fatal(err)
	}
	if channel.AnthropicAutoCachingEnabled || log.CacheWriteTokens != 0 || log.InputTokens != 1200 {
		t.Fatal("legacy defaults or values changed")
	}
	if err := database.Exec(`UPDATE channels SET anthropic_auto_caching_enabled = true`).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Exec(`UPDATE relay_logs SET cache_write_tokens = 320`).Error; err != nil {
		t.Fatal(err)
	}
	if err := addAnthropicPromptCache(database); err != nil {
		t.Fatal(err)
	}
	if err := database.Table("channels").First(&channel).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Table("relay_logs").First(&log).Error; err != nil {
		t.Fatal(err)
	}
	if !channel.AnthropicAutoCachingEnabled || log.CacheWriteTokens != 320 {
		t.Fatal("migration rerun overwrote data")
	}
}
