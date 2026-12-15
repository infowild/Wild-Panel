package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestUninstallReadsOutboundSettingsFromExistingDatabase(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "panel.db")
	report := &UninstallReport{}
	removeUninstallVpnOutbounds(report, dbPath)
	if len(report.Errors) != 0 || len(report.Removed) != 0 {
		t.Fatalf("missing database produced a teardown result: %+v", report)
	}
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Fatalf("uninstall created a database: %v", err)
	}

	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	if err := db.Exec("CREATE TABLE settings (key TEXT, value TEXT)").Error; err != nil {
		t.Fatal(err)
	}
	raw := `[{"tag":"first","kind":"unknown1"},{"tag":"second","kind":"unknown2"}]`
	if err := db.Exec("INSERT INTO settings (key, value) VALUES (?, ?)", vpnOutboundsSettingKey, raw).Error; err != nil {
		t.Fatal(err)
	}
	removeUninstallVpnOutbounds(report, dbPath)
	if len(report.Removed) != 0 || len(report.Errors) != 2 ||
		!strings.Contains(report.Errors[0], "first") || !strings.Contains(report.Errors[1], "second") {
		t.Fatalf("teardown should attempt and report each saved tunnel: %+v", report)
	}
}
