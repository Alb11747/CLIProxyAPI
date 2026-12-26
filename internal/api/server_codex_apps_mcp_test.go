package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexappsmcp"
	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// The gateway route runs behind client auth and resolves the caller's
// principal to its binding before any upstream access.
func TestCodexAppsMCPRouteUsesClientAuthAndBinding(t *testing.T) {
	cfg := &proxyconfig.Config{SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{"test-key", "other-key"}}}
	cfg.Codex.AppsMCP = proxyconfig.CodexAppsMCPConfig{
		Enabled:  true,
		Bindings: []proxyconfig.CodexAppsMCPBinding{{CallerSHA256: codexappsmcp.CallerHash("test-key"), AuthID: "missing-codex.json", AccountUserID: "user-a__acct-a"}},
	}
	server := newTestServerWithConfig(t, cfg)
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`
	for _, tc := range []struct {
		name, key string
		want      int
	}{
		{"no key", "", http.StatusUnauthorized},
		{"bound key, credential missing", "test-key", http.StatusForbidden},
		{"valid but unbound key", "other-key", http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodPost, "/backend-api/codex/apps/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if tc.key != "" {
			req.Header.Set("Authorization", "Bearer "+tc.key)
		}
		w := httptest.NewRecorder()
		server.engine.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("%s: status = %d, want %d (%s)", tc.name, w.Code, tc.want, w.Body.String())
		}
	}
}
