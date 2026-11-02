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
