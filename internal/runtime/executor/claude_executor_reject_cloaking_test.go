package executor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeExecutorRejectsCloakingBeforeUpstream(t *testing.T) {
	cfg, err := config.ParseConfigBytes([]byte("config-version: 8\nupstream:\n  claude:\n    reject-claude-cloaking: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"messages", "stream", "count_tokens"} {
		t.Run(operation, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1},"input_tokens":7}`)
			}))
			defer server.Close()
			auth := &cliproxyauth.Auth{ID: "reject-cloaking-test", Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL, "cloak_mode": "always"}}
			payload := []byte(`{"model":"claude-opus-5-5","system":"caller instructions","messages":[{"role":"user","content":"hello"}]}`)
			req := cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload}
			executor := NewClaudeExecutor(cfg)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var errRun error
			switch operation {
			case "messages":
				_, errRun = executor.Execute(ctx, auth, req, opts)
			case "stream":
				_, errRun = executor.ExecuteStream(ctx, auth, req, opts)
			case "count_tokens":
				_, errRun = executor.countTokensUpstream(ctx, auth, req, opts)
			}
			if errRun == nil || !strings.Contains(errRun.Error(), "would require cloaking") {
				t.Fatalf("error = %v, want local cloaking rejection", errRun)
			}
			var status interface{ StatusCode() int }
			if !errors.As(errRun, &status) || status.StatusCode() != http.StatusBadRequest {
				t.Fatalf("error = %v, want HTTP 400", errRun)
			}
			var scoped cliproxyexecutor.RequestScopedError
			if !errors.As(errRun, &scoped) || !scoped.IsRequestScoped() {
				t.Fatalf("error = %v, want request-scoped rejection", errRun)
			}
			if calls.Load() != 0 {
				t.Fatalf("upstream calls = %d, want zero", calls.Load())
			}
		})
	}
}

func TestRejectClaudeCloakingPreservesUncloakedRequests(t *testing.T) {
	cfg := &config.Config{RejectClaudeCloaking: true}
	payload := []byte(`{"model":"claude-opus-5-5","system":"caller instructions","messages":[{"role":"user","content":"hello"}]}`)
	for _, tc := range []struct {
		name      string
		confirmed bool
		mode      string
	}{
		{"confirmed native client", true, "always"},
		{"explicitly uncloaked credential", false, "never"},
		{"ordinary API key", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test-key", "cloak_mode": tc.mode}}
			out, cloaked, errApply := applyCloaking(context.Background(), cfg, auth, payload, "test-key", tc.confirmed, false)
			if errApply != nil || cloaked || string(out) != string(payload) {
				t.Fatalf("applyCloaking() = (%s, %v, %v), want untouched caller payload", out, cloaked, errApply)
			}
		})
	}
}

func TestRejectClaudeCloakingStillRejectsForeignT3Title(t *testing.T) {
	const userID = `{"device_id":"0000000000000000000000000000000000000000000000000000000000000000","account_uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","session_id":"11111111-2222-4333-8444-555555555555"}`
	payload := []byte(`{"model":"claude-haiku-5-5","messages":[{"role":"user","content":[{"type":"text","text":"<session>\nName this session\n</session>\n\nWrite a title."}]}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.317.047; cc_entrypoint=t3-code;"},{"type":"text","text":"You are another client."},{"type":"text","text":"You are naming a coding session so the user can pick it out of a long list of sessions."}],"tools":[],"metadata":{"user_id":` + fmt.Sprintf("%q", userID) + `},"max_tokens":128000,"output_config":{"effort":"medium"},"stream":true}`)
	headers := http.Header{}
	for name, value := range map[string]string{
		"User-Agent": "claude-cli/2.1.317 (external, t3-code)", "X-App": "cli",
		"Anthropic-Beta": "interleaved-thinking-2025-05-14,effort-2025-11-24", "Anthropic-Version": "2023-06-01",
		"Accept": "application/json", "Content-Type": "application/json", "Accept-Encoding": "gzip, deflate, br, zstd",
		"Anthropic-Dangerous-Direct-Browser-Access": "true", "X-Claude-Code-Session-Id": "11111111-2222-4333-8444-555555555555",
		"X-Stainless-Lang": "js", "X-Stainless-Runtime": "node", "X-Stainless-Retry-Count": "0", "X-Stainless-Timeout": "3600",
		"X-Stainless-Package-Version": "0.128.0", "X-Stainless-Runtime-Version": "v26.12.1", "X-Stainless-OS": "Linux", "X-Stainless-Arch": "x64",
	} {
		headers.Set(name, value)
	}
	detection := helps.DetectClaudeCodeRequest(headers, payload, false)
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"cloak_mode": "always"}}
	_, _, err := applyCloaking(context.Background(), &config.Config{RejectClaudeCloaking: true}, auth, payload, "test-key", detection.Confirmed, false)
	var scoped cliproxyexecutor.RequestScopedError
	if err == nil || !errors.As(err, &scoped) || !scoped.IsRequestScoped() || !strings.Contains(err.Error(), "would require cloaking") {
		t.Fatalf("error = %v, want request-scoped cloaking rejection for foreign T3 title", err)
	}
}
