package service

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/xray"

	"gorm.io/gorm"
)

// Importing a stock 3x-ui database is a wholesale swap, not a row-by-row merge:
// vpn-ui's schema is a strict superset of stock 3x-ui, and InitDB already carries
// the adopt migrations (promote the lone admin to super admin, adopt ownerless
// inbounds, move global 2FA onto the user) that turn a single-admin stock DB into
// this fork's model. So the whole file replaces the current one and InitDB does
// the translation, exactly the way the backup/restore path (ImportDB) already
// works. See database/db.go InitDB.
//
// The one thing a stock backup must NOT bring with it is how THIS panel is reached
// and how it authenticates: its port, path, listen address, TLS certs, session
// secret, systemd unit name, RADIUS secret and provisioning state describe the
// running install, not the operator's data. Importing a backup's copies of those
// would move the panel out from under the admin doing the import (new port, dead
// TLS, logged-out sessions, broken VPN auth). So they are snapshotted before the
// swap and written back after it; everything else (inbounds, clients, traffic,
// admins, subscription content, Telegram/LDAP config, the xray template with the
// operator's own outbounds and routing) comes across from the backup.
var preservedSettingKeys = []string{
	// How the panel is reached.
	"webListen", "webDomain", "webPort", "webCertFile", "webKeyFile", "webBasePath",
	"subListen", "subDomain", "subPort", "subCertFile", "subKeyFile",
	"subPath", "subJsonPath", "subClashPath",
	// How it authenticates / identifies itself.
	"secret", "sessionMaxAge", "systemdServiceName", "radiusSecret",
	// What has been provisioned on THIS host.
	"vpnProvisioned", "provisionedProtocols",
}

// vpnRangeProtocols are the tunnelled protocols that own per-inbound /24 ranges.
// After importing a vpn-ui backup that carries them, the ranges are re-normalized
// so ownership is non-overlapping on this host. A no-op for a stock 3x-ui backup,
// which has none of these inbounds.
var vpnRangeProtocols = []string{"l2tp", "pptp", "openvpn", "openconnect", "sstp", "ikev2", "wg-c", "awg", "gre"}

// dbFile is what both callers of ImportForeignDB provide: an uploaded multipart
// file (panel) or an *os.File (CLI). Both can be read, seeked, and read-at, which
// is all the signature check and the copy-to-temp need.
type dbFile interface {
	io.Reader
	io.ReaderAt
	io.Seeker
}

// ImportReport says what an import landed, for the operator and the dry-run preview.
type ImportReport struct {
	Inbounds          int      `json:"inbounds"`
	Clients           int      `json:"clients"`
	Admins            int      `json:"admins"`
	PreservedSettings []string `json:"preservedSettings"`
}

// ImportForeignDB replaces the current database with an uploaded 3x-ui (or vpn-ui)
// backup, preserving this panel's reachability/identity settings (see
// preservedSettingKeys). activate regenerates daemon configs and restarts Xray; a
// fresh CLI install passes false because the panel is not running yet and its own
// startup will bring services up against the imported data.
func (s *ServerService) ImportForeignDB(src dbFile, activate bool) (*ImportReport, error) {
	databaseImportMu.Lock()
	defer databaseImportMu.Unlock()

	dbPath := config.GetDBPath()
	tempPath, err := stageDatabaseImport(src, dbPath)
	if err != nil {
		return nil, err
	}
	defer os.Remove(tempPath)

	preserved, err := s.snapshotPreservedSettings()
	if err != nil {
		return nil, err
	}
	fallbackPath, err := replaceDatabase(tempPath, dbPath, func(db *gorm.DB) error {
		return s.restorePreservedSettings(db, preserved)
	})
	if err != nil {
		return nil, err
	}

	s.inboundService.MigrateDB()

	report := s.buildImportReport(preserved)

	if activate {
		// Re-normalize tunnelled-protocol ranges for this host and bring the data
		// plane up against the imported inbounds.
		for _, proto := range vpnRangeProtocols {
			AutoExpandVpnRanges(proto)
		}
		s.l2tpService.InitL2tp()
		s.pptpService.InitPptp()
		if err = s.RestartXrayService(); err != nil {
			return report, fmt.Errorf("imported database but failed to start Xray (previous database kept at %s): %w", fallbackPath, err)
		}
	}

	removeImportBackup(fallbackPath)
	return report, nil
}

var databaseImportMu sync.Mutex

func stageDatabaseImport(src dbFile, dbPath string) (string, error) {
	valid, err := database.IsSQLiteDB(src)
	if err != nil {
		return "", fmt.Errorf("checking database format: %w", err)
	}
	if !valid {
		return "", errors.New("invalid database file format")
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("resetting database reader: %w", err)
	}

	file, err := os.CreateTemp(filepath.Dir(dbPath), ".db-import-*")
	if err != nil {
		return "", fmt.Errorf("staging database: %w", err)
	}
	path := file.Name()
	_, copyErr := io.Copy(file, src)
	if err := errors.Join(copyErr, file.Close()); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("staging database: %w", err)
	}
	if err := database.ValidateSQLiteDB(path); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("invalid or corrupt database: %w", err)
	}
	return path, nil
}

// Keep Xray running on its current config until the new DB has been opened and
// prepared. A failed swap reopens the original connection before returning.
func replaceDatabase(staged, dbPath string, prepare func(*gorm.DB) error) (string, error) {
	if err := database.Checkpoint(); err != nil {
		return "", fmt.Errorf("checkpointing current database: %w", err)
	}
	if err := database.CloseDB(); err != nil {
		return "", reopenDatabase(dbPath, fmt.Errorf("closing current database: %w", err))
	}

	// SQLite normally removes the WAL on final close. Preserve it and reopen
	// the original DB if another connection left frames behind.
	if wal, err := os.Stat(dbPath + "-wal"); err == nil && wal.Size() > 0 {
		return "", reopenDatabase(dbPath, errors.New("current database still has an active WAL"))
	} else if err != nil && !os.IsNotExist(err) {
		return "", reopenDatabase(dbPath, fmt.Errorf("checking current database WAL: %w", err))
	}
	if err := database.RemoveSidecars(dbPath); err != nil {
		return "", reopenDatabase(dbPath, fmt.Errorf("clearing current database sidecars: %w", err))
	}

	backup, err := os.CreateTemp(filepath.Dir(dbPath), filepath.Base(dbPath)+".backup-*")
	if err != nil {
		return "", reopenDatabase(dbPath, fmt.Errorf("creating database fallback: %w", err))
	}
	fallback := backup.Name()
	if err := backup.Close(); err != nil {
		removeImportBackup(fallback)
		return "", reopenDatabase(dbPath, fmt.Errorf("closing database fallback: %w", err))
	}
	if err := CopyFile(dbPath, fallback); err != nil {
		removeImportBackup(fallback)
		return "", reopenDatabase(dbPath, fmt.Errorf("saving database fallback: %w", err))
	}

	if err := os.Rename(staged, dbPath); err != nil {
		removeImportBackup(fallback)
		return "", reopenDatabase(dbPath, fmt.Errorf("replacing database: %w", err))
	}
	if err := database.InitDBWith(dbPath, prepare); err != nil {
		importErr := fmt.Errorf("opening imported database: %w", err)
		if err := database.RemoveSidecars(dbPath); err != nil {
			return "", errors.Join(importErr, fmt.Errorf("clearing imported database sidecars (previous database at %s): %w", fallback, err))
		}
		if err := os.Rename(fallback, dbPath); err != nil {
			return "", errors.Join(importErr, fmt.Errorf("restoring previous database from %s: %w", fallback, err))
		}
		return "", reopenDatabase(dbPath, importErr)
	}
	return fallback, nil
}

func reopenDatabase(dbPath string, cause error) error {
	if err := database.InitDB(dbPath); err != nil {
		return errors.Join(cause, fmt.Errorf("reopening previous database: %w", err))
	}
	return cause
}

func removeImportBackup(path string) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		logger.Warningf("import: could not remove database fallback %s: %v", path, err)
	}
}

// snapshotPreservedSettings reads the effective value of each preserved key: the
// stored row if present, else the built-in default. A key with neither (e.g.
// radiusSecret on a never-provisioned box) is simply absent from the snapshot and
// is left as the backup has it.
func (s *ServerService) snapshotPreservedSettings() (map[string]string, error) {
	db := database.GetDB()
	var rows []model.Setting
	if err := db.Where("key IN ?", preservedSettingKeys).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("reading current settings to preserve: %w", err)
	}
	stored := make(map[string]string, len(rows))
	for _, r := range rows {
		stored[r.Key] = r.Value
	}
	out := make(map[string]string, len(preservedSettingKeys))
	for _, key := range preservedSettingKeys {
		if v, ok := stored[key]; ok {
			out[key] = v
		} else if v, ok := defaultValueMap[key]; ok {
			out[key] = v
		}
	}
	return out, nil
}

// restorePreservedSettings upserts the snapshot into the freshly imported DB.
func (s *ServerService) restorePreservedSettings(db *gorm.DB, preserved map[string]string) error {
	return db.Transaction(func(tx *gorm.DB) error {
		for key, value := range preserved {
			setting := &model.Setting{}
			err := tx.Where("key = ?", key).First(setting).Error
			switch {
			case err == nil:
				setting.Value = value
				if err := tx.Save(setting).Error; err != nil {
					return err
				}
			case database.IsNotFound(err):
				if err := tx.Create(&model.Setting{Key: key, Value: value}).Error; err != nil {
					return err
				}
			default:
				return err
			}
		}
		return nil
	})
}

func (s *ServerService) buildImportReport(preserved map[string]string) *ImportReport {
	db := database.GetDB()
	report := &ImportReport{PreservedSettings: make([]string, 0, len(preserved))}
	// Report in the stable declared order rather than map order.
	for _, key := range preservedSettingKeys {
		if _, ok := preserved[key]; ok {
			report.PreservedSettings = append(report.PreservedSettings, key)
		}
	}
	var n int64
	if err := db.Model(&model.Inbound{}).Count(&n).Error; err == nil {
		report.Inbounds = int(n)
	}
	if err := db.Model(&xray.ClientTraffic{}).Count(&n).Error; err == nil {
		report.Clients = int(n)
	}
	if err := db.Model(&model.User{}).Count(&n).Error; err == nil {
		report.Admins = int(n)
	}
	return report
}
