package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/database"
)

func TestPanelUpdateRequiresDatabaseBackupBeforeSwap(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WILDPANEL_DB_FOLDER", dir)
	resetUpdateStateForTest()
	t.Cleanup(resetUpdateStateForTest)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	backupDir := filepath.Join(dir, "backups")
	exe := filepath.Join(dir, "panel")
	staged := exe + ".new"
	for path, contents := range map[string]string{backupDir: "blocks backup directory", exe: "running", staged: "update"} {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := installPanelBinary(staged, exe); err == nil || !strings.Contains(err.Error(), "creating database backup directory") {
		t.Fatalf("update should fail on backup directory error: %v", err)
	}
	if data, err := os.ReadFile(exe); err != nil || string(data) != "running" {
		t.Fatalf("installed binary changed after failed backup: %q, %v", data, err)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("failed update left its staged file: %v", err)
	}
}

func TestPanelUpdateBackupsKeepDistinctValidSnapshots(t *testing.T) {
	t.Setenv("WILDPANEL_DB_FOLDER", t.TempDir())
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	upsertSetting(t, database.GetDB(), "subTitle", "first")
	first, err := backupPanelDB()
	if err != nil {
		t.Fatal(err)
	}
	upsertSetting(t, database.GetDB(), "subTitle", "second")
	second, err := backupPanelDB()
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("second backup replaced the first")
	}
	for path, want := range map[string]string{first: "first", second: "second"} {
		if got, err := database.GetSettingValue(path, "subTitle"); err != nil || got != want {
			t.Errorf("snapshot setting = %q, %v, want %q", got, err, want)
		}
	}
}

// resetUpdateStateForTest clears the package-level update state between cases.
func resetUpdateStateForTest() {
	panelUpdateInFlight.Store(false)
	resetUpdateCounters()
	setUpdateProgress("", 0)
	setPanelUpdateCancel(nil)
}

// The progress bar reads these counters, so a short read must publish bytes even
// when the server sends no Content-Length (chunked), where percent is meaningless.
func TestProgressReaderPublishesCounters(t *testing.T) {
	resetUpdateStateForTest()

	body := bytes.Repeat([]byte("x"), 1000)
	pr := newProgressReader(bytes.NewReader(body), int64(len(body)))
	if _, err := io.Copy(io.Discard, pr); err != nil {
		t.Fatalf("copy: %v", err)
	}
	if got := panelUpdateBytes.Load(); got != 1000 {
		t.Errorf("bytes = %d; want 1000", got)
	}
	if got := panelUpdateTotal.Load(); got != 1000 {
		t.Errorf("total = %d; want 1000", got)
	}
	// Percent tops out at 99: the last 1% is the install phase.
	if got := panelUpdatePercent.Load(); got != 99 {
		t.Errorf("percent = %d; want 99", got)
	}

	// Unknown length: bytes still count, total/percent stay 0.
	resetUpdateStateForTest()
	pr = newProgressReader(bytes.NewReader(body), -1)
	if _, err := io.Copy(io.Discard, pr); err != nil {
		t.Fatalf("copy: %v", err)
	}
	if got := panelUpdateBytes.Load(); got != 1000 {
		t.Errorf("chunked bytes = %d; want 1000", got)
	}
	if got := panelUpdateTotal.Load(); got != 0 {
		t.Errorf("chunked total = %d; want 0 (unknown)", got)
	}
	if got := panelUpdatePercent.Load(); got != 0 {
		t.Errorf("chunked percent = %d; want 0 (no total to divide by)", got)
	}
}

// sampleSpeed must publish a rate only once per interval, and must not divide by a
// near-zero elapsed time (which would report an absurd speed).
func TestProgressReaderSampleSpeed(t *testing.T) {
	resetUpdateStateForTest()

	start := time.Now()
	pr := &progressReader{r: strings.NewReader(""), lastSampleAt: start}

	// Too soon: no sample published.
	pr.read = 1 << 20
	pr.sampleSpeed(start.Add(10 * time.Millisecond))
	if got := panelUpdateSpeed.Load(); got != 0 {
		t.Errorf("speed published before the sample interval elapsed: %d", got)
	}

	// 1 MiB over 1s => 1 MiB/s. First sample has no previous value to smooth against.
	pr.sampleSpeed(start.Add(time.Second))
	if got := panelUpdateSpeed.Load(); got != 1<<20 {
		t.Errorf("speed = %d; want %d (1 MiB/s)", got, 1<<20)
	}

	// Second sample at the same rate must stay at the same rate: an EMA of a constant
	// signal is that constant, whatever alpha is.
	pr.read += 1 << 20
	pr.sampleSpeed(start.Add(2 * time.Second))
	if got := panelUpdateSpeed.Load(); got != 1<<20 {
		t.Errorf("steady-rate speed = %d; want %d", got, 1<<20)
	}

	// A drop to zero throughput must decay toward 0, not snap to it.
	pr.sampleSpeed(start.Add(3 * time.Second))
	got := panelUpdateSpeed.Load()
	if got == 0 {
		t.Error("speed snapped straight to 0; want a smoothed decay")
	}
	if got >= 1<<20 {
		t.Errorf("speed = %d; want a decay below the previous 1 MiB/s", got)
	}
}

func TestVerifyPanelBinaryChecksum(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "wild-panel-amd64")
	data := []byte("release-bytes")
	if err := os.WriteFile(bin, data, 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)

	t.Run("accepts sha256sum format", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "%x  wild-panel-amd64\n", sum)
		}))
		defer srv.Close()

		if err := VerifyPanelBinaryChecksum(context.Background(), bin, srv.URL); err != nil {
			t.Fatalf("verify: %v", err)
		}
	})

	t.Run("rejects mismatch", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintln(w, strings.Repeat("0", sha256.Size*2))
		}))
		defer srv.Close()

		if err := VerifyPanelBinaryChecksum(context.Background(), bin, srv.URL); err == nil {
			t.Fatal("mismatched checksum was accepted")
		}
	})
}

// Cancel is only legal during the download. Once installing starts, the DB snapshot
// and binary swap must run to completion.
func TestCancelPanelUpdateGating(t *testing.T) {
	s := &ServerService{}

	t.Run("no update in flight", func(t *testing.T) {
		resetUpdateStateForTest()
		if err := s.CancelPanelUpdate(); err == nil {
			t.Error("cancelling with no update in flight should fail")
		}
	})

	t.Run("cancels while downloading", func(t *testing.T) {
		resetUpdateStateForTest()
		panelUpdateInFlight.Store(true)
		defer resetUpdateStateForTest()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		setPanelUpdateCancel(cancel)
		setUpdateProgress(updatePhaseDownloading, 10)

		if err := s.CancelPanelUpdate(); err != nil {
			t.Fatalf("cancel during download: %v", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Error("cancel did not abort the download context")
		}
	})

	t.Run("refuses once installing", func(t *testing.T) {
		resetUpdateStateForTest()
		panelUpdateInFlight.Store(true)
		defer resetUpdateStateForTest()

		// UpdatePanel drops the cancel hook when it enters the install phase.
		setPanelUpdateCancel(nil)
		setUpdateProgress(updatePhaseInstalling, 99)

		if err := s.CancelPanelUpdate(); err == nil {
			t.Error("cancelling during install should be refused")
		}
	})
}

func TestVerifyPanelBinaryRunnable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command string
		wantErr string
	}{
		{name: "valid version", command: "printf '2.0.30\\n'"},
		{name: "loader error", command: "echo 'CPU ISA level is lower than required' >&2; exit 127", wantErr: "CPU ISA level is lower than required"},
		{name: "missing version", command: "echo 'unexpected output'", wantErr: "did not report a version number"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if os.PathSeparator == '\\' {
				t.Skip("version probe fixture uses a POSIX shell")
			}
			path := filepath.Join(t.TempDir(), "panel.new")
			if err := os.WriteFile(path, []byte("#!/bin/sh\n"+tc.command+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			err := VerifyPanelBinaryRunnable(path)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("probe returned %v, want %q", err, tc.wantErr)
			}
		})
	}
}
