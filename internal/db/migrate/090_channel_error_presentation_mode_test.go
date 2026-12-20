package migrate

import (
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/lingyuins/octopus/internal/model"
	"gorm.io/gorm"
)

func TestChannelErrorPresentationModeMigrationDefaultsLegacyRows(t *testing.T) {
	database, err := gorm.Open(sqlite.Open(t.TempDir()+"/channel-error-presentation-090.db"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := database.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	if err := database.Exec("CREATE TABLE channels (id INTEGER PRIMARY KEY, name TEXT NOT NULL)").Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Exec("INSERT INTO channels (id, name) VALUES (1, 'legacy')").Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := addChannelErrorPresentationMode(database); err != nil {
			t.Fatal(err)
		}
	}

	if !database.Migrator().HasColumn(&model.Channel{}, "ErrorPresentationMode") {
		t.Fatal("channels.error_presentation_mode column was not added")
	}
	var stored struct {
		Name                  string
		ErrorPresentationMode string
	}
	if err := database.Table("channels").Select("name", "error_presentation_mode").Where("id = ?", 1).First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Name != "legacy" || stored.ErrorPresentationMode != string(model.ChannelErrorPresentationGateway) {
		t.Fatalf("legacy channel was not preserved with gateway default: %+v", stored)
	}
	if err := database.Exec("UPDATE channels SET error_presentation_mode = ? WHERE id = ?", model.ChannelErrorPresentationPassthrough, 1).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Table("channels").Select("error_presentation_mode").Where("id = ?", 1).First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.ErrorPresentationMode != string(model.ChannelErrorPresentationPassthrough) {
		t.Fatalf("roundtrip mode = %q, want %q", stored.ErrorPresentationMode, model.ChannelErrorPresentationPassthrough)
	}
}

func TestChannelErrorPresentationModeMigrationSkipsMissingTable(t *testing.T) {
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := addChannelErrorPresentationMode(database); err != nil {
		t.Fatal(err)
	}
}
