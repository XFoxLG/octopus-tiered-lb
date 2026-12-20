package migrate

import (
	"fmt"

	"github.com/lingyuins/octopus/internal/model"
	"gorm.io/gorm"
)

func init() {
	RegisterAfterAutoMigration(Migration{Version: 90, Up: addChannelErrorPresentationMode})
}

func addChannelErrorPresentationMode(database *gorm.DB) error {
	if database == nil {
		return fmt.Errorf("db is nil")
	}
	if !database.Migrator().HasTable(&model.Channel{}) ||
		database.Migrator().HasColumn(&model.Channel{}, "ErrorPresentationMode") {
		return nil
	}
	if err := database.Migrator().AddColumn(&model.Channel{}, "ErrorPresentationMode"); err != nil {
		return fmt.Errorf("add channels.error_presentation_mode: %w", err)
	}
	return nil
}
