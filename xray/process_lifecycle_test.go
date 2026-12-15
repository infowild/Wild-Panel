package xray

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/op/go-logging"
)

func TestProcessStartReturnsMissingExecutable(t *testing.T) {
	logger.InitLogger(logging.ERROR)
	t.Setenv("WILDPANEL_BIN_FOLDER", t.TempDir())
	t.Setenv("WILDPANEL_LOG_FOLDER", t.TempDir())
	p := NewProcess(&Config{})
	err := p.Start()
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Start() = %v, want missing executable", err)
	}
	if p.IsRunning() || !errors.Is(p.GetErr(), os.ErrNotExist) || p.GetResult() == "" {
		t.Fatal("process state did not retain the start failure")
	}
}

func TestProcessConcurrentStatusAndStop(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("requires a Unix shell")
	}
	logger.InitLogger(logging.ERROR)
	bin := t.TempDir()
	t.Setenv("WILDPANEL_BIN_FOLDER", bin)
	t.Setenv("WILDPANEL_LOG_FOLDER", t.TempDir())
	script := "#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'Xray 1.2.3'; exit; fi\necho started\nexec sleep 30\n"
	if err := os.WriteFile(GetBinaryPath(), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(bin, "test.json")
	p := NewTestProcess(&Config{}, path)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if p.IsRunning() {
			_ = p.Stop()
		}
	})
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			for range 100 {
				p.IsRunning()
				p.GetErr()
				p.GetResult()
				p.GetVersion()
				p.SetOnlineClients([]string{"test"})
				p.GetOnlineClients()
			}
		})
	}
	err := p.Stop()
	workers.Wait()
	if err != nil || p.IsRunning() {
		t.Fatalf("Stop() = %v, running = %v", err, p.IsRunning())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("temporary config survived Stop: %v", err)
	}
}
