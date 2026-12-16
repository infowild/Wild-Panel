package database

import (
	"os"
	"path/filepath"
	"testing"
)

// The whole point of the DSN change: a freshly opened DB must be in WAL.
func TestInitDBEnablesWAL(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "vpn-ui.db")
	if err := InitDB(p); err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := GetDB().Raw("PRAGMA journal_mode;").Scan(&mode).Error; err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal (readers stall behind every writer without it)", mode)
	}
	var busy int
	if err := GetDB().Raw("PRAGMA busy_timeout;").Scan(&busy).Error; err != nil {
		t.Fatal(err)
	}
	if busy != 10000 {
		t.Fatalf("busy_timeout = %d, want 10000", busy)
	}
	// TRUNCATE checkpoint must leave a zero-length WAL, which is what makes the
	// panel's DB-download a complete snapshot of the .db file alone.
	if err := GetDB().Exec("CREATE TABLE t(x); INSERT INTO t VALUES (1);").Error; err != nil {
		t.Fatal(err)
	}
	if err := Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(p + "-wal"); err == nil && fi.Size() != 0 {
		t.Fatalf("WAL still %d bytes after TRUNCATE checkpoint; a DB export would miss recent writes", fi.Size())
	}
}

func TestRemoveSidecars(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "vpn-ui.db")
	for _, s := range []string{"", "-wal", "-shm"} {
		if err := os.WriteFile(p+s, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	RemoveSidecars(p)
	for _, s := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(p + s); !os.IsNotExist(err) {
			t.Fatalf("%s survived; an imported DB would inherit a foreign WAL", p+s)
		}
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal("the database itself must not be removed")
	}
	RemoveSidecars(p) // idempotent
}

func TestExportSnapshot(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "wild-panel.db")
	if err := InitDB(p); err != nil {
		t.Fatal(err)
	}
	if err := GetDB().Exec("CREATE TABLE snap(x INTEGER); INSERT INTO snap VALUES (42);").Error; err != nil {
		t.Fatal(err)
	}
	raw, err := ExportSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 100 || string(raw[:15]) != "SQLite format 3" {
		t.Fatalf("snapshot is not a SQLite file: len=%d prefix=%q", len(raw), raw[:min(16, len(raw))])
	}
}

func TestResellerLifetimeUsageMigrationUsesExistingMeterOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vpn-ui.db")
	if err := InitDB(path); err != nil {
		t.Fatal(err)
	}
	db := GetDB()
	if err := db.Exec("ALTER TABLE reseller_profiles DROP COLUMN lifetime_usage_bytes").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO reseller_profiles (user_id, usage_bytes) VALUES (19, 700)").Error; err != nil {
		t.Fatal(err)
	}
	if err := InitDB(path); err != nil {
		t.Fatal(err)
	}
	db = GetDB()
	check := func() {
		t.Helper()
		var total int64
		if err := db.Raw("SELECT lifetime_usage_bytes FROM reseller_profiles WHERE user_id = ?", 19).Scan(&total).Error; err != nil {
			t.Fatal(err)
		}
		if total != 700 {
			t.Fatalf("migrated lifetime usage = %d, want 700", total)
		}
	}
	check()
	if err := db.Exec("UPDATE reseller_profiles SET usage_bytes = 0 WHERE user_id = ?", 19).Error; err != nil {
		t.Fatal(err)
	}
	if err := initModels(db); err != nil {
		t.Fatal(err)
	}
	check()
}
