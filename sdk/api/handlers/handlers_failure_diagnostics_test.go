package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestLifecycleFailureDiagnostics(t *testing.T) {
	const canary = "SECRET_ERROR_CANARY"
	for _, tc := range []struct {
		name     string
		status   int
		err      error
		code     string
		cooldown bool
	}{
		{"pool", 429, coreauth.NewModelCooldownError("model", "claude", time.Hour), "pool_cooldown", true},
		{"ended", 403, &coreauth.Error{Code: "subscription_ended", Message: canary}, "subscription_ended", false},
		{"unavailable", 503, &coreauth.Error{Code: "auth_unavailable", Message: canary}, "auth_unavailable", false},
		{"arbitrary_code", 500, &coreauth.Error{Code: canary, Message: canary}, "", false},
		{"arbitrary_error", 500, errors.New(canary), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := map[string]any{"canonical_session_id": "session", "cliproxy_failure_code": "spoofed", "cliproxy_retry_after_seconds": 123, "cliproxy_reset_at": canary}
			var got pluginapi.RequestCompletion
			calls := 0
			tracker := &requestLifecycleTracker{ctx: context.Background(), completion: pluginapi.RequestCompletion{RequestID: "request", TraceID: "trace", Metadata: original}, host: &handlerInterceptorTestHost{completeRequest: func(_ context.Context, c pluginapi.RequestCompletion) { got = c; calls++ }}}
			tracker.complete(pluginapi.RequestCompletionFailed, tc.status, tc.err)
			tracker.complete(pluginapi.RequestCompletionSucceeded, http.StatusOK, nil)
			if calls != 1 || got.StatusCode != tc.status || got.RequestID != "request" || got.TraceID != "trace" || original["cliproxy_failure_code"] != "spoofed" {
				t.Fatalf("completion changed identity, repeated or mutated original metadata: %+v", got)
			}
			code, _ := got.Metadata["cliproxy_failure_code"].(string)
			if code != tc.code {
				t.Fatalf("code = %q, want %q", code, tc.code)
			}
			_, retry := got.Metadata["cliproxy_retry_after_seconds"]
			_, reset := got.Metadata["cliproxy_reset_at"]
			if retry != tc.cooldown || reset != tc.cooldown {
				t.Fatalf("retry/reset presence = %v/%v", retry, reset)
			}
			raw, err := json.Marshal(got.Metadata)
			if err != nil || strings.Contains(string(raw), canary) || strings.Contains(string(raw), "spoofed") {
				t.Fatalf("unsafe diagnostics: %s %v", raw, err)
			}
		})
	}
}

func TestLifecycleCancellationClearsFailureDiagnostics(t *testing.T) {
	var got pluginapi.RequestCompletion
	tracker := &requestLifecycleTracker{ctx: context.Background(), completion: pluginapi.RequestCompletion{Metadata: map[string]any{"cliproxy_failure_code": "pool_cooldown", "cliproxy_retry_after_seconds": 1, "cliproxy_reset_at": "spoofed"}}, host: &handlerInterceptorTestHost{completeRequest: func(_ context.Context, c pluginapi.RequestCompletion) { got = c }}}
	tracker.complete(pluginapi.RequestCompletionCanceled, 0, coreauth.NewModelCooldownError("model", "claude", time.Hour))
	if len(got.Metadata) != 0 {
		t.Fatalf("canceled request retained failure diagnostics: %+v", got.Metadata)
	}
}
