package management

import (
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestClaudeUsageUserAgent(t *testing.T) {
	const usageURL = "https://api.anthropic.com/api/oauth/usage"
	for _, tc := range []struct {
		name, method, url, body, host, userAgent, provider, configured, want string
	}{
		{name: "default usage client", method: "GET", url: usageURL, provider: "claude", want: "claude-code/2.1.280"},
		{name: "configured version", method: "GET", url: usageURL, provider: "claude", configured: "claude-cli/2.1.293 (external, cli)", want: "claude-code/2.1.293"},
		{name: "caller identity", method: "GET", url: usageURL, provider: "claude", userAgent: "custom-client", want: "custom-client"},
		{name: "other credential", method: "GET", url: usageURL, provider: "codex"},
		{name: "no credential", method: "GET", url: usageURL},
		{name: "inference", method: "POST", url: "https://api.anthropic.com/v1/messages", provider: "claude"},
		{name: "post usage", method: "POST", url: usageURL, provider: "claude"},
		{name: "usage with body", method: "GET", url: usageURL, provider: "claude", body: "{}"},
		{name: "other host", method: "GET", url: "https://other.example/api/oauth/usage", provider: "claude"},
		{name: "host override", method: "GET", url: usageURL, provider: "claude", host: "other.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reqBody *strings.Reader
			var req *http.Request
			var err error
			if tc.body != "" {
				reqBody = strings.NewReader(tc.body)
				req, err = http.NewRequest(tc.method, tc.url, reqBody)
			} else {
				req, err = http.NewRequest(tc.method, tc.url, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.host != "" {
				req.Host = tc.host
			}
			req.Header.Set("User-Agent", tc.userAgent)
			var auth *coreauth.Auth
			if tc.provider != "" {
				auth = &coreauth.Auth{Provider: tc.provider}
			}
			var cfg *config.Config
			if tc.configured != "" {
				cfg = &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{UserAgent: tc.configured}}
			}
			applyClaudeUsageUserAgent(req, auth, cfg)
			if got := req.Header.Get("User-Agent"); got != tc.want {
				t.Fatalf("User-Agent = %q, want %q", got, tc.want)
			}
		})
	}
}
