package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestCodexCapacityCooldownDoesNotReportExhaustedQuota(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, test := range []struct {
		name, code, message string
		quota               bool
	}{
		{name: "turn capacity", code: "turn_rate_limit_exceeded", message: "Codex is at capacity, please try again later"},
		{name: "model capacity", message: `{"error":{"message":"Selected model is at capacity. Please try a different model."}}`},
		{name: "request rate", message: `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded"}}`},
		{name: "usage quota", message: `{"error":{"type":"usage_limit_reached","resets_in_seconds":3600}}`, quota: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			const model = "gpt-capacity-cooldown"
			manager := NewManager(nil, nil, nil)
			manager.RegisterExecutor(&customStreamMockExecutor{identifier: "codex"})
			auth := &Auth{ID: "capacity-" + test.name, Provider: "codex", Status: StatusActive}
			registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			if _, err := manager.Register(context.Background(), auth); err != nil {
				t.Fatal(err)
			}
			retryAfter := time.Hour
			before := time.Now()
			manager.MarkResult(context.Background(), Result{
				AuthID: auth.ID, Provider: "codex", Model: model, RetryAfter: &retryAfter,
				Error: &Error{HTTPStatus: 429, Code: test.code, Message: test.message},
			})
			snapshot, _ := manager.GetByID(auth.ID)
			state := snapshot.ModelStates[model]
			if state == nil || state.NextRetryAfter.Before(before.Add(retryAfter)) {
				t.Fatalf("upstream retry delay was lost: %+v", state)
			}
			if state.Quota.Exceeded != test.quota {
				t.Fatalf("quota exhausted = %t, want %t", state.Quota.Exceeded, test.quota)
			}
			_, err := manager.availableAuthsForRouteModel([]*Auth{snapshot}, "codex", model, time.Now())
			wantStatus := http.StatusServiceUnavailable
			if test.quota {
				wantStatus = http.StatusTooManyRequests
			}
			if statusCodeFromError(err) != wantStatus {
				t.Fatalf("pool error = %v, want HTTP %d", err, wantStatus)
			}
			if (len(CodexRateLimitHeaders(err)) != 0) != test.quota {
				t.Fatalf("pool reported wrong native quota metadata: %v", CodexRateLimitHeaders(err))
			}
			if SafeResponseHeaders(err).Get("Retry-After") == "" {
				t.Fatal("pool lost retry timing")
			}
			_, _, scheduledErr := manager.scheduler.pickMixed(context.Background(), []string{"codex"}, model, cliproxyexecutor.Options{}, nil)
			if statusCodeFromError(scheduledErr) != wantStatus || (len(CodexRateLimitHeaders(scheduledErr)) != 0) != test.quota {
				t.Fatalf("scheduler reported wrong cooldown: %v", scheduledErr)
			}
			upstream := &Error{HTTPStatus: 429, Code: test.code, Message: test.message}
			firstErr := manager.pooledCooldownAfterRateLimit(context.Background(), []string{"codex"}, model, cliproxyexecutor.Options{}, upstream)
			if (len(CodexRateLimitHeaders(firstErr)) != 0) != test.quota {
				t.Fatalf("first failed request reported wrong quota: %v", firstErr)
			}
			if !test.quota && firstErr != upstream {
				t.Fatalf("capacity cause was replaced: %v", firstErr)
			}
		})
	}
}

func TestCodexCapacityPreservesActiveQuotaAcrossRepeatedFailures(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, model := range []string{"", "gpt-capacity"} {
		now := time.Now()
		manager := NewManager(nil, nil, nil)
		auth := &Auth{ID: "active-quota", Provider: "codex"}
		if _, err := manager.Register(context.Background(), auth); err != nil {
			t.Fatal(err)
		}
		delay := time.Hour
		manager.MarkResult(context.Background(), Result{AuthID: auth.ID, Provider: "codex", Model: model, RetryAfter: &delay, Error: &Error{HTTPStatus: 429, Code: "usage_limit_reached"}})
		for range 2 {
			manager.MarkResult(context.Background(), Result{AuthID: auth.ID, Provider: "codex", Model: model, Error: &Error{HTTPStatus: 429, Code: "turn_rate_limit_exceeded", Message: "Codex is at capacity"}})
			snapshot, _ := manager.GetByID(auth.ID)
			quota := snapshot.Quota
			if model != "" {
				quota = snapshot.ModelStates[model].Quota
			}
			if !quota.Exceeded || quota.NextRecoverAt.Before(now.Add(time.Hour)) {
				t.Fatalf("model %q: capacity failure erased active quota: %+v", model, quota)
			}
			if blocked, reason, _ := isAuthBlockedForModel(snapshot, model, now); !blocked || reason != blockReasonCooldown {
				t.Fatal("active quota no longer blocks selection")
			}
		}
	}
}

func TestCodexRestoredCapacityCooldownDoesNotSynthesizeQuota(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, model := range []string{"", "gpt-restored-capacity"} {
		manager := NewManager(nil, nil, nil)
		auth := &Auth{ID: "restored-capacity-" + model, Provider: "codex"}
		const requestedModel = "gpt-restored-capacity"
		registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: requestedModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
		if _, err := manager.Register(context.Background(), auth); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		reset := now.Add(time.Hour)
		restored := manager.restoreCooldownRecordLocked(CooldownStateRecord{AuthID: auth.ID, Model: model, NextRetryAfter: reset,
			Quota:     QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: reset},
			LastError: &Error{HTTPStatus: 429, Code: "turn_rate_limit_exceeded", Message: "Codex is at capacity"}}, now)
		if !restored {
			t.Fatal("cooldown was not restored")
		}
		snapshot, _ := manager.GetByID(auth.ID)
		manager.scheduler.upsertAuth(snapshot)
		_, directErr := manager.availableAuthsForRouteModel([]*Auth{snapshot}, "codex", requestedModel, now)
		_, _, scheduledErr := manager.scheduler.pickMixed(context.Background(), []string{"codex"}, requestedModel, cliproxyexecutor.Options{}, nil)
		for _, err := range []error{directErr, scheduledErr} {
			if err == nil || len(CodexRateLimitHeaders(err)) != 0 {
				t.Fatalf("restored capacity became quota: %v", err)
			}
			if SafeResponseHeaders(err).Get("Retry-After") == "" {
				t.Fatal("restored cooldown lost retry delay")
			}
		}
		if blocked, _, next := isAuthBlockedForModel(snapshot, requestedModel, now); !blocked || !next.Equal(reset) {
			t.Fatal("restored cooldown lost its routing deadline")
		}
		quotaAuth := &Auth{ID: "restored-quota-" + model, Provider: "codex"}
		registry.GetGlobalRegistry().RegisterClient(quotaAuth.ID, "codex", []*registry.ModelInfo{{ID: requestedModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(quotaAuth.ID) })
		if _, err := manager.Register(context.Background(), quotaAuth); err != nil {
			t.Fatal(err)
		}
		for _, order := range []time.Duration{-time.Minute, time.Minute} {
			manager.restoreCooldownRecordLocked(CooldownStateRecord{AuthID: quotaAuth.ID, Model: model, NextRetryAfter: reset, UpdatedAt: now.Add(order),
				Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: reset}, LastError: &Error{HTTPStatus: 429, Code: "usage_limit_reached"}}, now)
			quotaSnapshot, _ := manager.GetByID(quotaAuth.ID)
			manager.scheduler.upsertAuth(quotaSnapshot)
			_, mixedErr := manager.availableAuthsForRouteModel([]*Auth{snapshot, quotaSnapshot}, "codex", requestedModel, now)
			_, _, mixedScheduledErr := manager.scheduler.pickMixed(context.Background(), []string{"codex"}, requestedModel, cliproxyexecutor.Options{}, nil)
			for _, err := range []error{mixedErr, mixedScheduledErr} {
				if err == nil || len(CodexRateLimitHeaders(err)) != 0 {
					t.Fatalf("mixed restored capacity became quota (order %s): %v", order, err)
				}
				if SafeResponseHeaders(err).Get("Retry-After") == "" {
					t.Fatal("mixed pool lost retry timing")
				}
			}
		}
	}
}

func TestCodexCredentialQuotaOverridesOlderModelCapacity(t *testing.T) {
	withQuotaCooldownEnabled(t)
	manager := NewManager(nil, nil, nil)
	auth := &Auth{ID: "capacity-then-credential-quota", Provider: "codex"}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: "model-a"}, {ID: "model-b"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatal(err)
	}
	manager.MarkResult(context.Background(), Result{AuthID: auth.ID, Provider: "codex", Model: "model-a", Error: &Error{HTTPStatus: 429, Code: "turn_rate_limit_exceeded", Message: "Codex is at capacity"}})
	delay := time.Hour
	manager.MarkResult(context.Background(), Result{AuthID: auth.ID, Provider: "codex", Model: "model-b", CredentialScope: true, RetryAfter: &delay, Error: &Error{HTTPStatus: 429, Code: "usage_limit_reached"}})
	snapshot, _ := manager.GetByID(auth.ID)
	_, directErr := manager.availableAuthsForRouteModel([]*Auth{snapshot}, "codex", "model-a", time.Now())
	_, _, scheduledErr := manager.scheduler.pickMixed(context.Background(), []string{"codex"}, "model-a", cliproxyexecutor.Options{}, nil)
	for _, err := range []error{directErr, scheduledErr} {
		if CodexRateLimitHeaders(err).Get("X-Codex-Primary-Used-Percent") != "100" {
			t.Fatalf("stale capacity hid the active credential quota: %v", err)
		}
	}
}
