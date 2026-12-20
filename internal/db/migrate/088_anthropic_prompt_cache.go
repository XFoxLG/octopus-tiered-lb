package migrate

import (
	"github.com/lingyuins/octopus/internal/model"
	"gorm.io/gorm"
)

func init() {
	RegisterAfterAutoMigration(Migration{Version: 88, Up: addAnthropicPromptCache})
}

// New columns retain their zero defaults for existing rows and old writers.
func addAnthropicPromptCache(database *gorm.DB) error {
	for _, column := range []struct {
		model any
		field string
	}{
		{&model.Channel{}, "AnthropicAutoCachingEnabled"},
		{&model.RelayLog{}, "CacheWriteTokens"},
	} {
		if database.Migrator().HasTable(column.model) && !database.Migrator().HasColumn(column.model, column.field) {
			if err := database.Migrator().AddColumn(column.model, column.field); err != nil {
				return err
			}
		}
	}
	return nil
}
