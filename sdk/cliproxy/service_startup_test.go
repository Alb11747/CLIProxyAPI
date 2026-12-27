package cliproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// A request that arrives while a restarted service is still registering models, including
// models that only the remote catalog defines, must wait for them; otherwise valid models
// are rejected with a non-retryable model_not_found.
func TestServiceRun_HoldsAPIRequestsUntilStartupModelsRegister(t *testing.T) {
	ln, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("failed to listen: %v", errListen)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if errClose := ln.Close(); errClose != nil {
		t.Fatalf("failed to close listener: %v", errClose)
	}

	authDir := t.TempDir()
	authJSON := []byte(`{"type":"codex","email":"startup@example.com","access_token":"test-token"}`)
	if errWrite := os.WriteFile(filepath.Join(authDir, "codex-startup.json"), authJSON, 0o600); errWrite != nil {
		t.Fatalf("failed to write auth file: %v", errWrite)
	}
	catalog := catalogWithExtraCodexModel(t, "startup-remote-only-model")
	catalogServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write(catalog)
	}))
	t.Cleanup(catalogServer.Close)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(cfgPath, []byte("{}"), 0o644); errWrite != nil {
		t.Fatalf("failed to write config: %v", errWrite)
	}
	cfg := &config.Config{Host: "127.0.0.1", Port: port, AuthDir: authDir}
	cfg.APIKeys = []string{"client-key"}
	cfg.Models = registry.CatalogSources{Catalog: catalogServer.URL}

	service, errBuild := NewBuilder().WithConfig(cfg).WithConfigPath(cfgPath).Build()
	if errBuild != nil {
		t.Fatalf("failed to build service: %v", errBuild)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- service.Run(runCtx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(10 * time.Second):
			t.Error("timed out waiting for service.Run to exit")
		}
	})

	request, errRequest := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/v1/models", port), nil)
	if errRequest != nil {
		t.Fatalf("failed to build request: %v", errRequest)
	}
	request.Header.Set("Authorization", "Bearer client-key")
	client := &http.Client{Timeout: 10 * time.Second}

	// Send the first request as soon as the listener accepts connections.
	var response *http.Response
	var errDo error
	for i := 0; i < 1000; i++ {
		if response, errDo = client.Do(request); errDo == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if errDo != nil {
		t.Fatalf("service never accepted requests: %v", errDo)
	}
	defer response.Body.Close()
	body, errRead := io.ReadAll(response.Body)
	if errRead != nil {
		t.Fatalf("failed to read response: %v", errRead)
	}
	for _, model := range []string{"gpt-6.1-sol", "startup-remote-only-model"} {
		if response.StatusCode != http.StatusOK || !strings.Contains(string(body), `"id":"`+model+`"`) {
			t.Fatalf("first /v1/models response = %d %s, want 200 listing %s", response.StatusCode, body, model)
		}
	}
}

// catalogWithExtraCodexModel returns the embedded model catalog plus one model in every
// Codex plan section, standing in for a remote catalog that is newer than the binary.
func catalogWithExtraCodexModel(t *testing.T, modelID string) []byte {
	t.Helper()
	embedded, errRead := os.ReadFile(filepath.Join("..", "..", "internal", "registry", "models", "models.json"))
	if errRead != nil {
		t.Fatalf("failed to read embedded catalog: %v", errRead)
	}
	var catalog map[string][]map[string]any
	if errUnmarshal := json.Unmarshal(embedded, &catalog); errUnmarshal != nil {
		t.Fatalf("failed to parse embedded catalog: %v", errUnmarshal)
	}
	for _, section := range []string{"codex-free", "codex-team", "codex-plus", "codex-pro"} {
		extra := map[string]any{}
		for key, value := range catalog[section][0] {
			extra[key] = value
		}
		extra["id"], extra["version"], extra["display_name"] = modelID, modelID, modelID
		catalog[section] = append(catalog[section], extra)
	}
	data, errMarshal := json.Marshal(catalog)
	if errMarshal != nil {
		t.Fatalf("failed to encode catalog: %v", errMarshal)
	}
	return data
}
