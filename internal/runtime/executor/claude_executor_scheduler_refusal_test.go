package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeExecutorAsksSchedulerAboutRefusal(t *testing.T) {
	const week = "Anthropic-Ratelimit-Unified-7d-Status"
	for _, tc := range []struct {
		name                    string
		status                  int
		header, value, encoding string
		fast, retry             bool
		asked                   bool
	}{
		{name: "retry", status: 429, header: week, value: "rejected", retry: true, asked: true},
		{name: "retry fast", status: 429, header: week, value: "rejected", fast: true, retry: true, asked: true},
		{name: "retry with an unreadable body", status: 429, header: week, value: "rejected", encoding: "gzip", retry: true, asked: true},
		{name: "retry fast with an unreadable body", status: 429, header: week, value: "rejected", encoding: "gzip", fast: true, retry: true, asked: true},
		{name: "pass", status: 429, header: week, value: "rejected", asked: true},
		{name: "pass fast", status: 429, header: week, value: "rejected", fast: true, asked: true},
		{name: "single-model limit", status: 429, header: "Anthropic-Ratelimit-Unified-7d_oi-Status", value: "rejected", retry: true},
		{name: "429 without a limit", status: 429, retry: true},
		{name: "overloaded", status: 529, header: week, value: "rejected", retry: true},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{true: " stream"}[stream], func(t *testing.T) {
				transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					headers := http.Header{"Content-Type": {"application/json"}, "Retry-After": {"3600"}, "X-Private": {"no"}}
					if tc.header != "" {
						headers.Set(tc.header, tc.value)
					}
					if tc.encoding != "" {
						headers.Set("Content-Encoding", tc.encoding)
					}
					return &http.Response{StatusCode: tc.status, Header: headers, Request: req,
						Body: io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"rate_limit_error","message":"limit reached"}}`))}, nil
				})
				ctx := cliproxyexecutor.WithRequestExecutionID(context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(transport)), "request-1")
				ctx = cliproxyexecutor.NextSelectionAttempt(ctx)
				var asked []pluginapi.SchedulerRefusalRequest
				opts := cliproxyexecutor.Options{
					Stream: stream, SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatClaude,
					RetryRefusal: func(_ context.Context, req pluginapi.SchedulerRefusalRequest) bool {
						asked = append(asked, req)
						return tc.retry
					},
				}
				speed := ""
				if tc.fast {
					speed = `"speed":"fast",`
				}
				request := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(`{"model":"claude-opus-5","max_tokens":16,` + speed + `"messages":[{"role":"user","content":"reply OK"}]}`)}
				auth := &cliproxyauth.Auth{ID: "a", Provider: "claude", Attributes: map[string]string{"api_key": "sk-ant-oat-refusal"}, Metadata: claudeOAuthTestMetadata()}
				executor := NewClaudeExecutor(&config.Config{})
				var err error
				if stream {
					_, err = executor.ExecuteStream(ctx, auth, request, opts)
				} else {
					_, err = executor.Execute(ctx, auth, request, opts)
				}

				if !tc.asked {
					if len(asked) != 0 {
						t.Fatalf("asked %v", asked)
					}
				} else if len(asked) != 1 || asked[0].Provider != "claude" || asked[0].AuthID != "a" || asked[0].RequestID != "request-1" ||
					asked[0].Attempt != 1 || len(asked[0].Headers) != 1 || asked[0].Headers.Get(week) != "rejected" {
					t.Fatalf("asked %+v", asked)
				}
				var retry helps.RefusalRetryError
				if got := errors.As(err, &retry); got != (tc.asked && tc.retry) {
					t.Fatalf("error = %T %v", err, err)
				}
				var status cliproxyexecutor.StatusError
				if want := map[bool]int{true: 503, false: tc.status}[tc.asked && tc.retry]; !errors.As(err, &status) || status.StatusCode() != want {
					t.Fatalf("error = %v, want status %d", err, want)
				}
				if tc.asked && tc.retry {
					var limit *claudeRateLimitError
					_, hasDelay := err.(interface{ RetryAfter() *time.Duration })
					if errors.As(err, &limit) || hasDelay || !cliproxyauth.IsRequestStopError(err) {
						t.Fatalf("error = %T still carries the refusal", err)
					}
				}
			})
		}
	}
}
