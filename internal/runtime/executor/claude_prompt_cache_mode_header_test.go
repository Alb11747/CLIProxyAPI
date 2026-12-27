package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

// A cloaked, markerless Claude request (Claude Code with DISABLE_PROMPT_CACHING)
// keeps zero cache_control only when it carries the explicit-mode header.
func TestClaudeExecutor_PromptCacheModeHeader_CloakedMarkerlessStream(t *testing.T) {
	tests := []struct {
		name       string
		header     string
		wantMarker bool
	}{
		{name: "explicit header", header: "explicit", wantMarker: false},
		{name: "explicit header, any case", header: " Explicit ", wantMarker: false},
		{name: "no header", header: "", wantMarker: true},
		{name: "other value", header: "auto", wantMarker: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var seenBody []byte
			var seenHeaders http.Header
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				seenBody = bytes.Clone(body)
				seenHeaders = r.Header.Clone()
				writeClaudeSSEMockResponse(w)
			}))
			defer server.Close()

			executor := NewClaudeExecutor(&config.Config{
				ClaudeKey: []config.ClaudeKey{{
					APIKey: "key-123",
					Cloak:  &config.CloakConfig{Mode: "always"},
				}},
			})
			auth := &cliproxyauth.Auth{Attributes: map[string]string{
				"api_key":  "key-123",
				"base_url": server.URL,
			}}
			originalReq := []byte(`{
				"model": "claude-3-5-sonnet-20241022",
				"stream": true,
				"system": [{"type": "text", "text": "Summarize the conversation."}],
				"messages": [
					{"role": "user", "content": [{"type": "text", "text": "Old history"}]},
					{"role": "assistant", "content": [{"type": "text", "text": "Old answer"}]},
					{"role": "user", "content": [{"type": "text", "text": "Summarize"}]}
				]
			}`)
			headers := http.Header{}
			if tt.header != "" {
				headers.Set(promptCacheModeHeader, tt.header)
			}

			streamRes, err := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "claude-3-5-sonnet-20241022",
				Payload: originalReq,
			}, cliproxyexecutor.Options{
				Stream:          true,
				SourceFormat:    sdktranslator.FromString("claude"),
				OriginalRequest: originalReq,
				Headers:         headers,
			})
			if err != nil {
				t.Fatalf("ExecuteStream() error = %v", err)
			}
			for range streamRes.Chunks {
			}

			if got := countCacheControls(seenBody) > 0; got != tt.wantMarker {
				t.Fatalf("cache_control present = %v, want %v: %s", got, tt.wantMarker, string(seenBody))
			}
			if gjson.GetBytes(seenBody, "prompt_cache_options").Exists() {
				t.Fatalf("prompt_cache_options should not be forwarded upstream: %s", string(seenBody))
			}
			if seenHeaders.Get(promptCacheModeHeader) != "" {
				t.Fatalf("%s should not be forwarded upstream", promptCacheModeHeader)
			}
		})
	}
}
