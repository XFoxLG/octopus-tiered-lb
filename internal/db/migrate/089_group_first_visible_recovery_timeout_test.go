package migrate

import (
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestGroupFirstVisibleRecoveryTimeoutMigrationPreservesLegacyGroup(t *testing.T) {
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Exec(`CREATE TABLE groups (id integer primary key, name text not null, request_timeout_seconds integer not null default 0)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Exec(`INSERT INTO groups (id, name, request_timeout_seconds) VALUES (1, 'legacy', 900)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := addGroupFirstVisibleRecoveryTimeout(database); err != nil {
		t.Fatal(err)
	}
	if err := addGroupFirstVisibleRecoveryTimeout(database); err != nil {
		t.Fatal(err)
	}
	var row struct {
		Name                               string
		FirstVisibleRecoveryTimeoutSeconds *int
		RequestTimeoutSeconds              int
	}
	if err := database.Table("groups").Where("id = ?", 1).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Name != "legacy" || row.RequestTimeoutSeconds != 900 || row.FirstVisibleRecoveryTimeoutSeconds != nil {
		t.Fatalf("migration changed legacy group: %+v", row)
	}
}
