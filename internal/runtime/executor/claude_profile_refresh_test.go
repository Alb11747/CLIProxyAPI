package executor

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

func TestClaudeProfileRefreshUpdatesHeadersAndBillingTogether(t *testing.T) {
	// Keep this serial: the catalog is process-wide, as it is in production.
	baseline := registry.GetClaudeCodeProfile()
	path := filepath.Join(t.TempDir(), "claude-profile.json")
	writeProfile := func(profile registry.ClaudeCodeProfile) {
		t.Helper()
		data, err := json.Marshal(profile)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	registry.SetLocalModelCatalogs(true)
	writeProfile(baseline)
	sources := registry.CatalogSources{ClaudeProfile: path}
	registry.StartModelCatalogUpdaters(ctx, sources, false)
	refresh := func() {
		t.Helper()
		if _, err := registry.RefreshModelCatalogs(ctx); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		writeProfile(baseline)
		refresh()
		cancel()
		registry.SetLocalModelCatalogs(false)
	})
	refresh()
	old := (&ClaudeExecutor{}).withProfileSnapshot()
	updated := baseline
	updated.UserAgent = "claude-cli/2.1.281 (external, cli)"
	updated.PackageVersion = "0.112.2"
	updated.RuntimeVersion = "v26.3.1"
	writeProfile(updated)
	refresh()
	current := (&ClaudeExecutor{}).withProfileSnapshot()
	for _, tc := range []struct {
		cfg  *config.Config
		want registry.ClaudeCodeProfile
	}{
		{old.cfg, baseline}, {current.cfg, updated},
	} {
		req, err := http.NewRequest(http.MethodPost, "https://example.com", nil)
		if err != nil {
			t.Fatal(err)
		}
		helps.ApplyClaudeDefaultDeviceProfileHeaders(req, tc.cfg)
		if req.Header.Get("User-Agent") != tc.want.UserAgent ||
			req.Header.Get("X-Stainless-Package-Version") != tc.want.PackageVersion ||
			req.Header.Get("X-Stainless-Runtime-Version") != tc.want.RuntimeVersion {
			t.Fatalf("inconsistent software headers: %v", req.Header)
		}
		version := helps.DefaultClaudeVersion(tc.cfg)
		if !strings.Contains(tc.want.UserAgent, "/"+version+" ") {
			t.Fatalf("billing version %q mismatches %q", version, tc.want.UserAgent)
		}
		billing := generateBillingHeader(false, version, "hello", "cli", "", false, "", "")
		if !strings.Contains(billing, "cc_version="+version+".") {
			t.Fatalf("billing header %q", billing)
		}
	}
	// Individual operator overrides still win, while the default billing version
	// remains the pinned profile when a custom User-Agent has no version.
	cfg := helps.SnapshotClaudeProfileConfig(&config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{UserAgent: "custom-client", PackageVersion: "9.0.0"}})
	req, _ := http.NewRequest(http.MethodPost, "https://example.com", nil)
	helps.ApplyClaudeDefaultDeviceProfileHeaders(req, cfg)
	if req.Header.Get("User-Agent") != "custom-client" || req.Header.Get("X-Stainless-Package-Version") != "9.0.0" || helps.DefaultClaudeVersion(cfg) != "2.1.281" {
		t.Fatalf("operator overrides or fallback lost: %v", req.Header)
	}
}
