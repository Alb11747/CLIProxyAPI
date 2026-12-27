package auth

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type poolResetBootstrapExecutor struct {
	*retryTerminalPriorityExecutor
}

func (e *poolResetBootstrapExecutor) ExecuteStream(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	chunks <- cliproxyexecutor.StreamChunk{Err: e.nextError(ctx)}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func TestFirstRateLimitReportsPooledReset(t *testing.T) {
	for _, path := range []string{"execute", "count", "stream", "stream-bootstrap"} {
		for _, cappedRetry := range []bool{false, true} {
			name := path
			if cappedRetry {
				name += "-untried-available"
			}
			t.Run(name, func(t *testing.T) {
				provider := "pool-reset-" + name
				model := "model-" + name
				firstErr := &retryAfterStatusError{status: http.StatusTooManyRequests, message: "first account limited", retryAfter: 10 * time.Minute}
				lastErr := &retryAfterStatusError{status: http.StatusTooManyRequests, message: "last account limited", retryAfter: time.Hour}
				executor := &retryTerminalPriorityExecutor{identifier: provider, upstreamErr: firstErr, terminalErr: markUpstreamExecutionAttempt(lastErr)}
				manager := NewManager(nil, nil, nil)
				maxCredentials := 0
				if cappedRetry {
					maxCredentials = 1
				}
				manager.SetRetryConfig(0, 0, maxCredentials)
				if path == "stream-bootstrap" {
					manager.RegisterExecutor(&poolResetBootstrapExecutor{executor})
				} else {
					manager.RegisterExecutor(executor)
				}
				for _, suffix := range []string{"a", "b"} {
					id := provider + "-" + suffix
					registry.GetGlobalRegistry().RegisterClient(id, provider, []*registry.ModelInfo{{ID: model}})
					t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
					if _, err := manager.Register(context.Background(), &Auth{ID: id, Provider: provider}); err != nil {
						t.Fatal(err)
					}
				}
				request := cliproxyexecutor.Request{Model: model}
				var err error
				switch path {
				case "execute":
					_, err = manager.Execute(context.Background(), []string{provider}, request, cliproxyexecutor.Options{})
				case "count":
					_, err = manager.ExecuteCount(context.Background(), []string{provider}, request, cliproxyexecutor.Options{})
				case "stream":
					_, err = manager.ExecuteStream(context.Background(), []string{provider}, request, cliproxyexecutor.Options{})
				case "stream-bootstrap":
					var result *cliproxyexecutor.StreamResult
					result, err = manager.ExecuteStream(context.Background(), []string{provider}, request, cliproxyexecutor.Options{})
					if err == nil {
						chunk, ok := <-result.Chunks
						if !ok || chunk.Err == nil {
							t.Fatal("expected initial stream error chunk")
						}
						err = chunk.Err
					}
				}
				var cooldown *modelCooldownError
				if cappedRetry {
					if errors.As(err, &cooldown) || !errors.Is(err, firstErr) || executor.calls.Load() != 1 {
						t.Fatalf("available untried account must not be reported as exhausted: %v", err)
					}
					return
				}
				if !errors.As(err, &cooldown) || !errors.Is(err, lastErr) || executor.calls.Load() != 2 {
					t.Fatalf("first exhausted request must preserve last error and pooled reset: %v", err)
				}
				var earliest time.Time
				for _, suffix := range []string{"a", "b"} {
					auth, _ := manager.GetByID(provider + "-" + suffix)
					_, _, next := isAuthBlockedForModel(auth, model, time.Now())
					if earliest.IsZero() || next.Before(earliest) {
						earliest = next
					}
				}
				reset, errParse := strconv.ParseInt(ClaudeRateLimitHeaders(err).Get("Anthropic-Ratelimit-Unified-Reset"), 10, 64)
				if errParse != nil || reset < earliest.Unix() || reset > earliest.Unix()+1 {
					t.Fatalf("native pool reset = %d (%v), want earliest %s", reset, errParse, earliest)
				}
			})
		}
	}
}

func TestPooledCooldownMatchesExecutableCandidates(t *testing.T) {
	for _, provider := range []string{"kimi.com", "kimi.ai"} {
		t.Run(provider, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			canonical := canonicalSchedulingProvider(provider)
			manager.RegisterExecutor(&retryTerminalPriorityExecutor{identifier: canonical})
			const model = "pool-candidate-reset"
			next := time.Now().Add(time.Hour)
			for _, entry := range []struct {
				provider string
				blocked  bool
			}{{canonical, true}, {"no-pool-executor", false}} {
				id := provider + "-" + entry.provider
				registry.GetGlobalRegistry().RegisterClient(id, entry.provider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
				auth := &Auth{ID: id, Provider: entry.provider}
				if entry.blocked {
					auth.ModelStates = map[string]*ModelState{model: {
						Unavailable: true, NextRetryAfter: next,
						Quota: QuotaState{Exceeded: true, NextRecoverAt: next},
					}}
				}
				if _, err := manager.Register(context.Background(), auth); err != nil {
					t.Fatal(err)
				}
			}
			upstreamErr := &retryAfterStatusError{status: http.StatusTooManyRequests, message: "limited"}
			err := manager.pooledCooldownAfterRateLimit(context.Background(), []string{provider, "no-pool-executor"}, model, cliproxyexecutor.Options{}, upstreamErr)
			var cooldown *modelCooldownError
			if !errors.As(err, &cooldown) || !errors.Is(err, upstreamErr) || !cooldown.resetAt.Equal(next) {
				t.Fatalf("executable pool must report reset for provider alias %s: %v", provider, err)
			}
		})
	}
}
