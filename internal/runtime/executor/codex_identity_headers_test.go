package executor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodexConfiguredIdentityHeaders(t *testing.T) {
	for _, transport := range []string{"http", "websocket"} {
		for _, apiKey := range []bool{false, true} {
			for _, disabled := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/api-key=%t/disabled=%t", transport, apiKey, disabled), func(t *testing.T) {
					cfg, err := config.ParseConfigBytes([]byte(`
upstream:
  codex:
    client-identity: desktop
    identity-headers:
      Originator: Codex Desktop
      User-Agent: Codex Desktop/fixture-version (Windows; x86_64) fixture-terminal
      Version: ""
`))
					if err != nil {
						t.Fatal(err)
					}
					if disabled {
						cfg.Codex.ClientIdentity = "passthrough"
					}
					auth := &cliproxyauth.Auth{Provider: "codex"}
					if apiKey {
						auth.Attributes = map[string]string{"api_key": "dummy-key"}
						cfg = cfg.ForAPIKey()
					}
					client := http.Header{
						"Originator": {"T3 Code"}, "User-Agent": {"T3 Code/old-version"},
						"Version": {"old-version"}, "Session-Id": {"session-1"}, "Thread-Id": {"thread-1"},
					}
					var got http.Header
					if transport == "http" {
						req, errRequest := http.NewRequest(http.MethodPost, "https://example.invalid/responses", nil)
						if errRequest != nil {
							t.Fatal(errRequest)
						}
						applyCodexHeaders(req, auth, "dummy-token", true, cfg, client)
						got = req.Header
					} else {
						got = applyCodexWebsocketHeaders(context.Background(), nil, auth, "dummy-token", cfg, true, client)
					}
					wantOriginator, wantAgent, wantVersion := "Codex Desktop", "Codex Desktop/fixture-version (Windows; x86_64) fixture-terminal", ""
					if disabled {
						wantOriginator, wantAgent, wantVersion = "T3 Code", "T3 Code/old-version", "old-version"
					}
					for name, want := range map[string]string{"Originator": wantOriginator, "User-Agent": wantAgent, "Version": wantVersion} {
						if value := got.Get(name); value != want {
							t.Errorf("%s = %q, want %q", name, value, want)
						}
					}
					if value := got.Get("Thread-Id"); transport == "http" && value != "thread-1" {
						t.Errorf("Thread-Id = %q", value)
					}
					if got.Get("Authorization") != "Bearer dummy-token" {
						t.Error("configured identity changed authorization")
					}
				})
			}
		}
	}
}

func TestCodexIdentityModelPrecedence(t *testing.T) {
	for _, mode := range []string{"desktop", "passthrough"} {
		for _, credentialDisabled := range []string{"true", "false"} {
			t.Run(mode+"/credential="+credentialDisabled, func(t *testing.T) {
				captured := make(chan http.Header, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					captured <- r.Header.Clone()
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[]}}\n\n")
				}))
				defer server.Close()
				cfg := &config.Config{Codex: config.CodexConfig{ClientIdentity: mode, IdentityHeaders: map[string]string{"Originator": "Codex Desktop", "User-Agent": "desktop/fixture", "Version": ""}}}
				auth := codexTestAuth(server.URL)
				auth.Attributes[cliproxyauth.AttributeCodexDisableCloaking] = credentialDisabled
				client := http.Header{"Originator": {"codex_exec"}, "User-Agent": {"exec/fixture"}, "Version": {"caller-version"}}
				result, err := NewCodexExecutor(cfg).ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: "gpt-5.6-luna", Payload: []byte(`{"model":"gpt-5.6-luna","input":[]}`)}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatCodex, ResponseFormat: sdktranslator.FormatCodex, Headers: client, Stream: true})
				if err != nil {
					t.Fatal(err)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
				}
				got := <-captured
				want := map[string]string{"Originator": "Codex Desktop", "User-Agent": "desktop/fixture", "Version": ""}
				if mode == "passthrough" {
					for name := range want {
						want[name] = client.Get(name)
					}
				}
				for name, value := range want {
					if got.Get(name) != value {
						t.Errorf("%s = %q, want %q", name, got.Get(name), value)
					}
				}
			})
		}
	}
}

func TestCodexIdentityPreparationAndCompatibility(t *testing.T) {
	for _, mode := range []string{"desktop", "passthrough"} {
		for _, host := range []string{"api.openai.com", "chatgpt.com", "api.anthropic.com"} {
			t.Run(mode+"/"+host, func(t *testing.T) {
				cfg := &config.Config{Codex: config.CodexConfig{ClientIdentity: mode, IdentityHeaders: map[string]string{"Originator": "Codex Desktop", "User-Agent": "desktop/fixture", "Version": ""}}}
				for _, codex := range []bool{true, false} {
					req, err := http.NewRequest(http.MethodGet, "https://"+host+"/backend-api/codex/alpha/search", nil)
					if err != nil {
						t.Fatal(err)
					}
					req.Header = http.Header{"Originator": {"client"}, "User-Agent": {"client/fixture"}, "Version": {"caller-version"}}
					auth := &cliproxyauth.Auth{Provider: "codex", Attributes: map[string]string{"api_key": "dummy-key", "header:User-Agent": "credential/old"}}
					if codex {
						err = NewCodexExecutor(cfg).PrepareRequest(req, auth)
					} else {
						err = NewOpenAICompatExecutor("compat", cfg).PrepareRequest(req, auth)
					}
					if err != nil {
						t.Fatal(err)
					}
					want := "desktop/fixture"
					if mode == "passthrough" {
						want = "client/fixture"
					}
					if !codex && host == "api.anthropic.com" {
						want = "credential/old"
					}
					if req.Header.Get("User-Agent") != want {
						t.Errorf("codex=%t UA=%q, want %q", codex, req.Header.Get("User-Agent"), want)
					}
				}
			})
		}
	}
}

func TestCodexSIWCConfiguredIdentityHeaders(t *testing.T) {
	for _, transport := range []string{"http", "websocket"} {
		for _, disabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/disabled=%t", transport, disabled), func(t *testing.T) {
				cfg := &config.Config{Codex: config.CodexConfig{
					ClientIdentity:  "desktop",
					IdentityHeaders: map[string]string{"Originator": "Codex Desktop", "User-Agent": "desktop/fixture", "Version": ""},
				}}
				if disabled {
					cfg.Codex.ClientIdentity = "passthrough"
				}
				auth := &cliproxyauth.Auth{Provider: "codex", Metadata: map[string]any{"use_siwc": true}}
				var got http.Header
				if transport == "http" {
					req := &http.Request{Header: http.Header{}}
					applyCodexHeaders(req, auth, "dummy-token", true, cfg, http.Header{})
					got = req.Header
				} else {
					got = applyCodexWebsocketHeaders(context.Background(), nil, auth, "dummy-token", cfg, false, http.Header{})
				}
				wantOriginator, wantAgent := "Codex Desktop", "desktop/fixture"
				if disabled {
					wantOriginator, wantAgent = "", ""
				}
				if got.Get("Originator") != wantOriginator || got.Get("User-Agent") != wantAgent {
					t.Errorf("identity = %q / %q, want %q / %q", got.Get("Originator"), got.Get("User-Agent"), wantOriginator, wantAgent)
				}
				if got.Get("Authorization") != "Bearer dummy-token" {
					t.Error("configured identity changed authorization")
				}
			})
		}
	}
}
