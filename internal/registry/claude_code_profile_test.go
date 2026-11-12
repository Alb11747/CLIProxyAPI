package registry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestClaudeAndCodexRefreshIndependently(t *testing.T) {
	oldCodex := GetCodexClientModelsJSON()
	oldClaude := GetClaudeCodeProfile()
	t.Cleanup(func() {
		if _, err := loadCodexClientModelsFromBytes(oldCodex, "restore"); err != nil {
			t.Errorf("restore Codex catalog: %v", err)
		}
		claudeCodeProfileStore.Lock()
		claudeCodeProfileStore.profile = oldClaude
		claudeCodeProfileStore.Unlock()
	})
	codexJSON := testCodexClientCatalog(t, testCodexClientModel("gpt-5.5", 1))
	profile := oldClaude
	profile.UserAgent = "claude-cli/2.1.321 (external, cli)"
	claudeJSON, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	var claudeValid atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/codex" && !claudeValid.Load() {
			_, _ = w.Write(codexJSON)
		} else if r.URL.Path == "/claude" && claudeValid.Load() {
			_, _ = w.Write(claudeJSON)
		} else {
			http.Error(w, "source unavailable", http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	// Use the actual provider readers and publishers, with isolated lifetimes.
	codex := &catalogUpdater{fetchWithSource: codexCatalogUpdater.fetchWithSource, publish: codexCatalogUpdater.publish}
	claude := &catalogUpdater{fetchWithSource: claudeProfileUpdater.fetchWithSource, publish: claudeProfileUpdater.publish}
	refreshBoth := func() (error, error) {
		var errCodex, errClaude error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, errCodex = codex.refreshOnDemand(context.Background(), server.URL+"/codex", nil)
		}()
		go func() {
			defer wg.Done()
			_, errClaude = claude.refreshOnDemand(context.Background(), server.URL+"/claude", nil)
		}()
		wg.Wait()
		return errCodex, errClaude
	}
	if errCodex, errClaude := refreshBoth(); errCodex != nil || errClaude == nil {
		t.Fatalf("expected only Claude failure: Codex=%v Claude=%v", errCodex, errClaude)
	}
	if string(GetCodexClientModelsJSON()) != string(codexJSON) || GetClaudeCodeProfile() != oldClaude {
		t.Fatal("Claude failure blocked Codex or replaced the last valid profile")
	}
	claudeValid.Store(true)
	if errCodex, errClaude := refreshBoth(); errCodex == nil || errClaude != nil {
		t.Fatalf("expected only Codex failure: Codex=%v Claude=%v", errCodex, errClaude)
	}
	if string(GetCodexClientModelsJSON()) != string(codexJSON) || GetClaudeCodeProfile() != profile {
		t.Fatal("Codex failure blocked Claude or replaced the last valid catalog")
	}
}

func TestClaudeCodeProfileValidation(t *testing.T) {
	base, err := parseClaudeCodeProfile(embeddedClaudeCodeProfileJSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*ClaudeCodeProfile)
	}{
		{"schema", func(p *ClaudeCodeProfile) { p.SchemaVersion = 2 }},
		{"desktop", func(p *ClaudeCodeProfile) { p.UserAgent = "claude-cli/2.1.280 (external, claude-desktop)" }},
		{"package", func(p *ClaudeCodeProfile) { p.PackageVersion = "latest" }},
		{"runtime", func(p *ClaudeCodeProfile) { p.RuntimeVersion = "26.3.0" }},
		{"os", func(p *ClaudeCodeProfile) { p.OS = "" }},
		{"arch", func(p *ClaudeCodeProfile) { p.Arch = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := base
			tc.change(&profile)
			data, errMarshal := json.Marshal(profile)
			if errMarshal != nil {
				t.Fatal(errMarshal)
			}
			if errValidate := validateClaudeCodeProfile(data); errValidate == nil {
				t.Fatal("accepted invalid profile")
			}
		})
	}
	for _, data := range [][]byte{[]byte(`null`), append(append([]byte(nil), embeddedClaudeCodeProfileJSON...), []byte(`{}`)...), []byte(`{"schema_version":1,"unknown":true}`)} {
		if errValidate := validateClaudeCodeProfile(data); errValidate == nil {
			t.Fatal("accepted malformed profile")
		}
	}
}

func TestClaudeCodeProfileRefreshKeepsLastValid(t *testing.T) {
	old := GetClaudeCodeProfile()
	t.Cleanup(func() {
		claudeCodeProfileStore.Lock()
		claudeCodeProfileStore.profile = old
		claudeCodeProfileStore.Unlock()
	})
	profile := old
	profile.UserAgent = "claude-cli/2.1.321 (external, cli)"
	data, errMarshal := json.Marshal(profile)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	path := filepath.Join(t.TempDir(), "profile.json")
	if errWrite := os.WriteFile(path, data, 0600); errWrite != nil {
		t.Fatal(errWrite)
	}
	u := &catalogUpdater{
		fetchWithSource: catalogFetcherWithSource(embeddedClaudeCodeProfileJSON, nil, validateClaudeCodeProfile),
		publish:         publishClaudeCodeProfile,
	}
	status, errRefresh := u.refreshOnDemand(context.Background(), path, nil)
	if errRefresh != nil || !status.Refreshed {
		t.Fatalf("refresh: %v (%+v)", errRefresh, status)
	}
	if got := GetClaudeCodeProfile(); got != profile {
		t.Fatalf("got %+v, want %+v", got, profile)
	}
	if errWrite := os.WriteFile(path, []byte(`{"schema_version":2}`), 0600); errWrite != nil {
		t.Fatal(errWrite)
	}
	if _, errRefresh = u.refreshOnDemand(context.Background(), path, nil); errRefresh == nil {
		t.Fatal("accepted invalid replacement")
	}
	if got := GetClaudeCodeProfile(); got != profile {
		t.Fatalf("invalid source changed last valid profile: %+v", got)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(embeddedClaudeCodeProfileJSON)
	}))
	defer server.Close()
	if _, errRefresh = u.refreshOnDemand(context.Background(), server.URL, nil); errRefresh != nil {
		t.Fatal(errRefresh)
	}
	if got := GetClaudeCodeProfile(); got != old {
		t.Fatalf("HTTP source was not applied: %+v", got)
	}
}

func TestClaudeCodeProfileSourcePolicy(t *testing.T) {
	for _, home := range []bool{false, true} {
		if got := effectiveCatalogSources(CatalogSources{}, false, home).ClaudeProfile; got != embeddedCatalogSource {
			t.Fatalf("default source %q, home=%v", got, home)
		}
		for _, source := range []string{"https://example.com/profile.json", filepath.Join(t.TempDir(), "profile.json")} {
			sources := CatalogSources{ClaudeProfile: source}
			if errValidate := sources.Validate(); errValidate != nil {
				t.Fatal(errValidate)
			}
			if got := effectiveCatalogSources(sources, true, home).ClaudeProfile; got != source {
				t.Fatalf("explicit source overridden: %q", got)
			}
		}
	}
	for _, source := range []string{"profile.json", "ftp://example.com/profile.json", "https:///profile.json"} {
		if errValidate := (CatalogSources{ClaudeProfile: source}).Validate(); errValidate == nil {
			t.Fatalf("accepted source %q", source)
		}
	}
}
