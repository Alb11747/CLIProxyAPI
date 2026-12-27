package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const capacityWaitTestModel = "gpt-5.6-terra"

type codexTurnCapacityTestError struct{ customStatusError }

func (codexTurnCapacityTestError) IsTransientRateLimit() bool { return true }

type codexCapacityWaitTestExecutor struct {
	customStreamMockExecutor
	executeFn func(context.Context, *Auth, cliproxyexecutor.Request) (cliproxyexecutor.Response, error)
}

func (e *codexCapacityWaitTestExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return e.executeFn(ctx, auth, req)
}

func newCodexCapacityWaitTestManager(t *testing.T, enabled bool, credentials int) (*Manager, []string) {
	t.Helper()
	m := NewManager(nil, nil, nil)
	m.SetConfig(&config.Config{Codex: config.CodexConfig{WaitForModelCapacity: enabled}})
	// A zero retry budget and a one-credential limit make any extra
	// upstream attempts attributable to capacity waiting.
	m.SetRetryConfig(0, 0, 1)
	return m, registerOverloadAuths(t, m, credentials)
}

func TestCodexCapacityWaitRecoversBeyondOrdinaryBudget(t *testing.T) {
	for _, streamed := range []bool{false, true} {
		name := "non-streaming turn capacity"
		if streamed {
			name = "streaming structured overload"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, _ := newCodexCapacityWaitTestManager(t, true, 1)
				var attempts []time.Time
				attempt := func(ctx context.Context, req cliproxyexecutor.Request) error {
					if req.Model != capacityWaitTestModel {
						t.Fatalf("attempt uses model %q", req.Model)
					}
					attempts = append(attempts, time.Now())
					cliproxyexecutor.MarkUpstreamAttempt(ctx)
					if len(attempts) == 3 {
						return nil
					}
					if streamed {
						// Codex's HTTP executor leaves a 503 hint in the
						// per-attempt response headers.
						logging.SetResponseHeaders(ctx, http.Header{"Retry-After": {"3"}})
						return overloadStatusError()
					}
					return codexTurnCapacityTestError{customStatusError{
						code:       http.StatusTooManyRequests,
						msg:        `{"error":{"type":"rate_limit_error","code":"turn_rate_limit_exceeded","message":"Codex is at capacity, please try again later"}}`,
						retryAfter: new(time.Duration(0)),
					}}
				}
				m.RegisterExecutor(&codexCapacityWaitTestExecutor{
					customStreamMockExecutor: customStreamMockExecutor{
						identifier: "codex",
						streamFn: func(ctx context.Context, _ *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
							if err := attempt(ctx, req); err != nil {
								if len(attempts) == 2 {
									return streamErrorResult(nil, err), nil
								}
								return nil, err
							}
							return successStreamResult(), nil
						},
					},
					executeFn: func(ctx context.Context, _ *Auth, req cliproxyexecutor.Request) (cliproxyexecutor.Response, error) {
						return cliproxyexecutor.Response{Payload: []byte("{}")}, attempt(ctx, req)
					},
				})
				ctx := context.Background()
				req := cliproxyexecutor.Request{Model: capacityWaitTestModel}
				if streamed {
					result, err := m.ExecuteStream(ctx, []string{"codex"}, req, cliproxyexecutor.Options{})
					if err != nil {
						t.Fatal(err)
					}
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}
					}
				} else if _, err := m.Execute(ctx, []string{"codex"}, req, cliproxyexecutor.Options{}); err != nil {
					t.Fatal(err)
				}
				if len(attempts) != 3 {
					t.Fatalf("attempted %d times, want 3", len(attempts))
				}
				minDelay := time.Second
				if streamed {
					minDelay = 3 * time.Second
				}
				for i := 1; i < len(attempts); i++ {
					if gap := attempts[i].Sub(attempts[i-1]); gap < minDelay {
						t.Fatalf("gap between attempts = %s, want at least %s", gap, minDelay)
					}
				}
			})
		})
	}
}

func TestCodexCapacityWaitKeepsRouterStallPinVisible(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, authIDs := newCodexCapacityWaitTestManager(t, true, 2)
		pinnedID := authIDs[0]
		var attempts []time.Time
		m.SetPluginScheduler(&fakePluginScheduler{
			acrossPriorities: true,
			pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				for _, candidate := range req.Candidates {
					if candidate.ID == pinnedID {
						cooling, _ := candidate.Metadata["codex_capacity_cooling"].(bool)
						wantCooling := len(attempts) == 1 && time.Now().Before(attempts[0].Add(time.Second))
						if cooling != wantCooling {
							t.Fatalf("candidate capacity marker = %v, want %v", cooling, wantCooling)
						}
						if cooling {
							want := attempts[0].Add(time.Second).UTC().Format(time.RFC3339Nano)
							if candidate.Metadata["codex_capacity_retry_at"] != want {
								t.Fatalf("candidate retry timestamp = %v, want %s", candidate.Metadata["codex_capacity_retry_at"], want)
							}
						}
						return pluginapi.SchedulerPickResponse{Handled: true, AuthID: pinnedID}, true, nil
					}
				}
				// The router cannot reconsider an omitted credential during this pick.
				time.Sleep(570 * time.Second)
				return pluginapi.SchedulerPickResponse{Handled: true, Reject: true, RejectCode: "auth_unavailable"}, true, nil
			},
		})
		m.RegisterExecutor(&customStreamMockExecutor{
			identifier: "codex",
			streamFn: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				if auth.ID != pinnedID || req.Model != capacityWaitTestModel {
					t.Fatalf("stall pin used auth %q, model %q", auth.ID, req.Model)
				}
				attempts = append(attempts, time.Now())
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
				if len(attempts) == 1 {
					logging.SetResponseHeaders(ctx, http.Header{"Retry-After": {"1"}})
					return nil, overloadStatusError()
				}
				return successStreamResult(), nil
			},
		})
		result, err := m.ExecuteStream(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: capacityWaitTestModel}, cliproxyexecutor.Options{})
		if err != nil {
			t.Fatal(err)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
		}
		if len(attempts) != 2 || attempts[1].Sub(attempts[0]) < time.Second || attempts[1].Sub(attempts[0]) > codexCapacityWaitBudget {
			t.Fatalf("want two attempts on the pin with a bounded capacity wait, got %v", attempts)
		}
	})
}

func TestCodexCapacityWaitDoesNotDispatchFallbackAfterBudget(t *testing.T) {
	for _, streamed := range []bool{false, true} {
		name := "nonstreaming"
		if streamed {
			name = "streaming"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, ids := newCodexCapacityWaitTestManager(t, true, 2)
				var attempts []string
				attempt := func(ctx context.Context, auth *Auth) error {
					attempts = append(attempts, auth.ID)
					cliproxyexecutor.MarkUpstreamAttempt(ctx)
					if auth.ID != ids[0] {
						return nil
					}
					// Let the initial upstream attempt finish normally even
					// when its response arrives after the retry budget.
					time.Sleep(codexCapacityWaitBudget + time.Second)
					logging.SetResponseHeaders(ctx, http.Header{"Retry-After": {"301"}})
					return overloadStatusError()
				}
				m.RegisterExecutor(&codexCapacityWaitTestExecutor{
					customStreamMockExecutor: customStreamMockExecutor{
						identifier: "codex",
						streamFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
							if err := attempt(ctx, auth); err != nil {
								return nil, err
							}
							return successStreamResult(), nil
						},
					},
					executeFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request) (cliproxyexecutor.Response, error) {
						return cliproxyexecutor.Response{Payload: []byte("{}")}, attempt(ctx, auth)
					},
				})
				ctx := context.Background()
				req := cliproxyexecutor.Request{Model: capacityWaitTestModel}
				var err error
				if streamed {
					_, err = m.ExecuteStream(ctx, []string{"codex"}, req, cliproxyexecutor.Options{})
				} else {
					_, err = m.Execute(ctx, []string{"codex"}, req, cliproxyexecutor.Options{})
				}
				if len(attempts) != 1 || !IsCodexCapacityDeferred(err) || SafeResponseHeaders(err).Get("Retry-After") != "301" {
					t.Fatalf("expected one completed attempt and a typed 301s handback, got attempts=%v, deferred=%t, headers=%v, error=%v", attempts, IsCodexCapacityDeferred(err), SafeResponseHeaders(err), err)
				}
			})
		})
	}
}

// Codex keeps its catalog through any temporary failure, because it falls back to
// degraded metadata for a missing model. Other providers need a confirmed overload.
func TestCatalogKeepsTemporaryCodexSuspension(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	now := time.Now()
	for _, tc := range []struct {
		provider string
		message  string
		want     string
	}{
		{"codex", `{"error":{"code":"server_is_overloaded"}}`, registry.SuspendReasonCodexCapacity},
		{"codex", "upstream network unavailable", registry.SuspendReasonCodexCapacity},
		{"claude", `{"error":{"code":"server_is_overloaded"}}`, "transient_error"},
	} {
		auth := &Auth{Provider: tc.provider, ModelStates: map[string]*ModelState{
			capacityWaitTestModel: {Unavailable: true, StatusMessage: "transient_error", NextRetryAfter: now.Add(time.Minute), LastError: &Error{HTTPStatus: 503, Message: tc.message}},
		}}
		if projection := manager.clientModelProjectionForAuth(auth, capacityWaitTestModel, now); !projection.Suspended || projection.SuspendReason != tc.want {
			t.Fatalf("%s %q projected as %#v, want %q", tc.provider, tc.message, projection, tc.want)
		}
	}
}

func TestCodexCapacityWaitUsesReadyCredentialBeforeRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, ids := newCodexCapacityWaitTestManager(t, true, 2)
		m.SetPluginScheduler(&fakePluginScheduler{
			pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				for _, candidate := range req.Candidates {
					if candidate.ID == ids[0] && candidate.Metadata["codex_capacity_cooling"] != true {
						return pluginapi.SchedulerPickResponse{Handled: true, AuthID: candidate.ID}, true, nil
					}
				}
				for _, candidate := range req.Candidates {
					if candidate.ID == ids[1] {
						// A pin may need this ready credential even when the
						// cooling credential had higher priority.
						return pluginapi.SchedulerPickResponse{Handled: true, AuthID: candidate.ID}, true, nil
					}
				}
				t.Fatalf("router cannot see the ready credential: %+v", req.Candidates)
				return pluginapi.SchedulerPickResponse{}, false, nil
			},
		})
		var order []string
		m.RegisterExecutor(&customStreamMockExecutor{
			identifier: "codex",
			streamFn: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				if req.Model != capacityWaitTestModel {
					t.Fatalf("attempt uses model %q", req.Model)
				}
				order = append(order, auth.ID)
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
				if auth.ID == ids[0] {
					logging.SetResponseHeaders(ctx, http.Header{"Retry-After": {"120"}})
					return nil, overloadStatusError()
				}
				return successStreamResult(), nil
			},
		})
		started := time.Now()
		result, err := m.ExecuteStream(context.Background(), []string{"codex"},
			cliproxyexecutor.Request{Model: capacityWaitTestModel}, cliproxyexecutor.Options{})
		if err != nil {
			t.Fatal(err)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
		}
		if len(order) != 2 || order[0] != ids[0] || order[1] != ids[1] {
			t.Fatalf("attempt order = %v, want %v", order, ids)
		}
		if elapsed := time.Since(started); elapsed != 0 {
			t.Fatalf("ready second credential was delayed by %s", elapsed)
		}
	})
}

func TestCodexCapacityWaitKeepsResolvedUpstreamModel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, ids := newCodexCapacityWaitTestManager(t, true, 2)
		models := []string{"gpt-5.6-terra-backend", "different-backend"}
		cfg := &config.Config{Codex: config.CodexConfig{WaitForModelCapacity: true}}
		ctx := context.Background()
		for i, id := range ids {
			cfg.CodexKey = append(cfg.CodexKey, config.CodexKey{
				APIKey: id, Models: []config.CodexModel{{Name: models[i], Alias: capacityWaitTestModel}},
			})
			auth, _ := m.GetByID(id)
			auth.Attributes["api_key"] = id
			if _, err := m.Update(ctx, auth); err != nil {
				t.Fatal(err)
			}
		}
		m.SetConfig(cfg)

		attempts := 0
		m.RegisterExecutor(&customStreamMockExecutor{
			identifier: "codex",
			streamFn: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				if auth.ID != ids[0] || req.Model != models[0] {
					t.Fatalf("capacity retry switched to credential %q and model %q", auth.ID, req.Model)
				}
				attempts++
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
				if attempts == 1 {
					logging.SetResponseHeaders(ctx, http.Header{"Retry-After": {"1"}})
					return nil, overloadStatusError()
				}
				return successStreamResult(), nil
			},
		})
		result, err := m.ExecuteStream(ctx, []string{"codex"},
			cliproxyexecutor.Request{Model: capacityWaitTestModel}, cliproxyexecutor.Options{})
		if err != nil {
			t.Fatal(err)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
		}
		if attempts != 2 {
			t.Fatalf("made %d attempts, want 2", attempts)
		}
	})
}

func TestCodexCapacityWaitCancelsWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newCodexCapacityWaitTestManager(t, true, 1)
		attempted := make(chan struct{}, 2)
		m.RegisterExecutor(&customStreamMockExecutor{
			identifier: "codex",
			streamFn: func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
				logging.SetResponseHeaders(ctx, http.Header{"Retry-After": {"10"}})
				attempted <- struct{}{}
				return nil, overloadStatusError()
			},
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := m.ExecuteStream(ctx, []string{"codex"},
				cliproxyexecutor.Request{Model: capacityWaitTestModel}, cliproxyexecutor.Options{})
			done <- err
		}()
		<-attempted
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("request ended before cancellation: %v", err)
		default:
		}
		cancel()
		synctest.Wait()
		assertCanceledMutation(t, done)
		if len(attempted) != 0 {
			t.Fatal("canceled request sent another upstream attempt")
		}
	})
}

func TestCodexCapacityWaitHonorsAlreadyCoolingModel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, ids := newCodexCapacityWaitTestManager(t, true, 1)
		m.RegisterExecutor(&customStreamMockExecutor{
			identifier: "codex",
			streamFn: func(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				return successStreamResult(), nil
			},
		})
		m.MarkResult(context.Background(), Result{
			AuthID: ids[0], Provider: "codex", Model: capacityWaitTestModel, RouteModel: capacityWaitTestModel,
			Error: resultErrorFromError(overloadStatusError()), RetryAfter: new(2 * time.Second),
		})

		started := time.Now()
		result, err := m.ExecuteStream(context.Background(), []string{"codex"},
			cliproxyexecutor.Request{Model: capacityWaitTestModel}, cliproxyexecutor.Options{})
		if err != nil {
			t.Fatal(err)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
		}
		if elapsed := time.Since(started); elapsed < 2*time.Second {
			t.Fatalf("request sent after %v, before the model recovered", elapsed)
		}
	})
}

func TestCodexCapacityWaitDoesNotReplayUnsafeFailures(t *testing.T) {
	quota := customStatusError{
		code: http.StatusTooManyRequests,
		msg:  `{"error":{"type":"usage_limit_reached","message":"Codex is at capacity"}}`,
	}
	generic := customStatusError{code: http.StatusServiceUnavailable, msg: "upstream unavailable"}
	for _, tc := range []struct {
		name        string
		enabled     bool
		providers   []string
		results     []error
		withPayload bool
	}{
		{name: "opt out", providers: []string{"codex"}, results: []error{overloadStatusError()}},
		{name: "mixed providers", enabled: true, providers: []string{"codex", "claude"}, results: []error{overloadStatusError()}},
		{name: "after output", enabled: true, providers: []string{"codex"}, results: []error{overloadStatusError()}, withPayload: true},
		{name: "quota after capacity", enabled: true, providers: []string{"codex"}, results: []error{overloadStatusError(), quota}},
		{name: "untyped 503 after capacity", enabled: true, providers: []string{"codex"}, results: []error{overloadStatusError(), generic}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, _ := newCodexCapacityWaitTestManager(t, tc.enabled, 1)
				calls := 0
				m.RegisterExecutor(&customStreamMockExecutor{
					identifier: "codex",
					streamFn: func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
						defer func() { calls++ }()
						if calls >= len(tc.results) {
							t.Fatal("request sent an unexpected upstream attempt")
						}
						cliproxyexecutor.MarkUpstreamAttempt(ctx)
						logging.SetResponseHeaders(ctx, http.Header{"Retry-After": {"1"}})
						err := tc.results[calls]
						if tc.withPayload {
							chunks := make(chan cliproxyexecutor.StreamChunk, 2)
							chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"a\"}")}
							chunks <- cliproxyexecutor.StreamChunk{Err: err}
							close(chunks)
							return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
						}
						return nil, err
					},
				})
				result, err := m.ExecuteStream(context.Background(), tc.providers,
					cliproxyexecutor.Request{Model: capacityWaitTestModel}, cliproxyexecutor.Options{})
				sawOutput := false
				if result != nil {
					for chunk := range result.Chunks {
						sawOutput = sawOutput || len(chunk.Payload) != 0
						if chunk.Err != nil {
							err = chunk.Err
						}
					}
				}
				wantErr := tc.results[len(tc.results)-1]
				if err == nil || (!errors.Is(err, wantErr) && err.Error() != wantErr.Error()) {
					t.Fatalf("terminal error = %v, want %v", err, wantErr)
				}
				if sawOutput != tc.withPayload || calls != len(tc.results) {
					t.Fatalf("saw output = %v and made %d attempts, want %v and %d", sawOutput, calls, tc.withPayload, len(tc.results))
				}
			})
		})
	}
}

func TestCodexCapacityWaitReturnsRetryableOverloadBeforeClientIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newCodexCapacityWaitTestManager(t, true, 1)
		calls := 0
		m.RegisterExecutor(&customStreamMockExecutor{
			identifier: "codex",
			streamFn: func(ctx context.Context, _ *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				calls++
				if req.Model != capacityWaitTestModel {
					t.Fatalf("sent the wrong model: %q", req.Model)
				}
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
				logging.SetResponseHeaders(ctx, http.Header{"Retry-After": {"301"}})
				return nil, overloadStatusError()
			},
		})
		// The upstream asks for a longer wait than Codex 0.171's default
		// first stream event / idle timeout. Virtual time tests both limits.
		const clientIdleTimeout = 5 * time.Minute
		ctx, cancel := context.WithTimeout(context.Background(), clientIdleTimeout)
		defer cancel()
		started := time.Now()
		_, err := m.ExecuteStream(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: capacityWaitTestModel}, cliproxyexecutor.Options{})
		if err == nil || statusCodeFromError(err) != 503 || !strings.Contains(err.Error(), `"code":"server_is_overloaded"`) {
			t.Fatalf("wanted a retryable Codex overload before timeout, got %v", err)
		}
		if retryAfter := SafeResponseHeaders(err).Get("Retry-After"); retryAfter != "301" {
			t.Fatalf("Retry-After %q, want the upstream recovery delay", retryAfter)
		}
		if calls != 1 || time.Since(started) >= clientIdleTimeout || ctx.Err() != nil {
			t.Fatalf("proxy let the client time out or sent another upstream attempt: calls=%d elapsed=%v", calls, time.Since(started))
		}
	})
}
