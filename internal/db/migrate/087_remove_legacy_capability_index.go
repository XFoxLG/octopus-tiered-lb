package migrate

import (
	"fmt"

	"github.com/lingyuins/octopus/internal/model"
	"gorm.io/gorm"
)

func init() {
	RegisterAfterAutoMigration(Migration{
		Version: 87,
		Up:      removeLegacyChannelCapabilityIndex,
	})
}

// Some published databases recorded 086 as successful while retaining the
// coarse unique index. A new migration repairs that state without rewriting
// migration records, capability evidence, or the current scoped index.
func removeLegacyChannelCapabilityIndex(database *gorm.DB) error {
	migrator := database.Migrator()
	if !migrator.HasIndex(&model.ChannelModelCapability{}, channelCapabilityLegacyIndex) {
		return nil
	}
	if err := migrator.DropIndex(&model.ChannelModelCapability{}, channelCapabilityLegacyIndex); err != nil {
		return fmt.Errorf("drop legacy channel capability index %s: %w", channelCapabilityLegacyIndex, err)
	}
	return nil
}
