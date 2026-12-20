package migrate

import (
	"github.com/lingyuins/octopus/internal/model"
	"gorm.io/gorm"
)

func init() {
	RegisterAfterAutoMigration(Migration{Version: 89, Up: addGroupFirstVisibleRecoveryTimeout})
}

func addGroupFirstVisibleRecoveryTimeout(database *gorm.DB) error {
	if database == nil || !database.Migrator().HasTable(&model.Group{}) ||
		database.Migrator().HasColumn(&model.Group{}, "FirstVisibleRecoveryTimeoutSeconds") {
		return nil
	}
	return database.Migrator().AddColumn(&model.Group{}, "FirstVisibleRecoveryTimeoutSeconds")
}
