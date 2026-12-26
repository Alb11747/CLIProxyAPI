//go:build linux && cgo

package pluginhost

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Set QUOTA_ROUTER_TEST_SO to a locally built router shared library.
func TestUsageReadingRealRouter(t *testing.T) {
	path := os.Getenv("QUOTA_ROUTER_TEST_SO")
	if path == "" {
		t.Skip("requires quota router shared library")
	}
	host := New()
	client, err := dynamicLibraryLoader{}.Open(pluginFile{ID: "router", Path: path, Version: "1"}, host)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown()
	dir := t.TempDir()
	plugin, err := registerRPCPlugin(t.Context(), host, "router", client, pluginabi.MethodPluginRegister, []byte("state_dir: "+dir+"\nqueue_capacity: 2048\npending_capacity: 128\n"))
	if err != nil {
		t.Fatal(err)
	}
	if plugin.Capabilities.UsageReadingObserver == nil {
		t.Fatal("missing observer")
	}
	now := time.Now().UTC()
	err = plugin.Capabilities.UsageReadingObserver.ObserveUsageReading(t.Context(), pluginapi.UsageReading{AuthID: "fixture", Provider: "claude", Address: "https://api.anthropic.com/api/oauth/usage", TakenAt: now, CompletedAt: now, Body: `{"five_hour":{"utilization":17,"resets_at":"2027-01-01T00:00:00Z"}}`})
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(dir, "quota-history", now.Format("2006-01-02")+".jsonl")); err != nil || info.Size() == 0 {
		t.Fatalf("missing history: %v", err)
	}
}
