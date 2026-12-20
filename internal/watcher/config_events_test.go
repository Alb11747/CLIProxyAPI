package watcher

import (
	"context"

	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestConfigSymlinkTargetWrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fsnotify watches the symlink directory rather than an external target on Windows")
	}
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "target.yaml")
	if err := os.WriteFile(target, []byte("port: 8317\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.Symlink(target, configPath); err != nil {
		t.Fatal(err)
	}
	reloads := make(chan int, 16)
	w, err := NewWatcher(configPath, dir, func(cfg *config.Config) { reloads <- cfg.Port })
	if err != nil {
		t.Fatal(err)
	}
	w.SetConfig(&config.Config{Port: 8317, AuthDir: dir})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		if errStop := w.Stop(); errStop != nil {
			t.Error(errStop)
		}
	})
	if errStart := w.Start(ctx); errStart != nil {
		t.Fatal(errStart)
	}
	<-reloads // Initial synchronous client reload.
	if errWrite := os.WriteFile(target, []byte("port: 8318\n"), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	select {
	case port := <-reloads:
		if port != 8318 {
			t.Fatalf("reloaded port = %d, want 8318", port)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for config symlink target write")
	}
}

func TestConfigDirectoryWatch(t *testing.T) {
	dir := t.TempDir()
	authDir := filepath.Join(dir, "auth")
	if err := os.Mkdir(authDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.yaml")
	writeConfig := func(t *testing.T, path string, port int) []byte {
		t.Helper()
		data := []byte(fmt.Sprintf("port: %d\nauth-dir: %q\nserver: {server-id: 8237fe4a-1419-4a20-8b39-77dbc44168cc}\n", port, authDir))
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return data
	}
	writeConfig(t, configPath, 8317)
	reloads := make(chan int, 16)
	w, err := NewWatcher(configPath, authDir, func(cfg *config.Config) { reloads <- cfg.Port })
	if err != nil {
		t.Fatal(err)
	}
	w.SetConfig(&config.Config{Port: 8317, AuthDir: authDir})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		if errStop := w.Stop(); errStop != nil {
			t.Error(errStop)
		}
	})
	if errStart := w.Start(ctx); errStart != nil {
		t.Fatal(errStart)
	}
	awaitReload := func(t *testing.T, port int, data []byte) {
		t.Helper()
		select {
		case got := <-reloads:
			if got != port {
				t.Fatalf("reloaded port = %d, want %d", got, port)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for config reload to port %d", port)
		}
		if data == nil {
			return
		}
		// The callback precedes hash publication. Wait for reload completion before
		// the next edit so it cannot be included in the previous reload's hash.
		wantHash := config.ComputeSourceHash(data)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		for {
			w.clientsMutex.RLock()
			gotHash := w.lastConfigHash
			w.clientsMutex.RUnlock()
			if gotHash == wantHash {
				return
			}
			select {
			case <-ticker.C:
			case <-deadline.C:
				t.Fatal("timed out waiting for config hash publication")
			}
		}
	}
	awaitReload(t, 8317, nil)

	t.Run("unrelated file", func(t *testing.T) {
		// The config hash is still unset, so an accidental reload cannot be
		// hidden by content deduplication.
		writeConfig(t, filepath.Join(dir, "other.yaml"), 9999)
		select {
		case port := <-reloads:
			t.Fatalf("unrelated file triggered config reload to port %d", port)
		case <-time.After(3 * configReloadDebounce):
		}
	})

	t.Run("in-place write", func(t *testing.T) {
		awaitReload(t, 8318, writeConfig(t, configPath, 8318))
	})
	t.Run("atomic replacement", func(t *testing.T) {
		tempPath := filepath.Join(dir, "config.yaml.tmp")
		data := writeConfig(t, tempPath, 8319)
		if errRename := os.Rename(tempPath, configPath); errRename != nil {
			t.Fatal(errRename)
		}
		awaitReload(t, 8319, data)
	})
	t.Run("write after replacement", func(t *testing.T) {
		awaitReload(t, 8320, writeConfig(t, configPath, 8320))
	})
	t.Run("delete and recreate", func(t *testing.T) {
		if errRemove := os.Remove(configPath); errRemove != nil {
			t.Fatal(errRemove)
		}
		// A missing config must leave the last working configuration intact.
		w.ReloadConfigIfChanged()
		w.clientsMutex.RLock()
		port := w.config.Port
		w.clientsMutex.RUnlock()
		if port != 8320 {
			t.Fatalf("missing config changed running port to %d", port)
		}
		awaitReload(t, 8321, writeConfig(t, configPath, 8321))
	})
}
