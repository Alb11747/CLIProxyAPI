package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	executor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const gatewayModel = "codex-gateway-test"

func gatewayManager(t *testing.T, n int, exec *customStreamMockExecutor) *Manager {
	t.Helper()
	withQuotaCooldownEnabled(t)
	old := transientErrorCooldownSeconds.Swap(0)
	t.Cleanup(func() { transientErrorCooldownSeconds.Store(old) })
	m := NewManager(nil, nil, nil)
	m.RegisterExecutor(exec)
	m.SetPluginScheduler(&gatewayScheduler{})
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("gateway-%d", i)
		registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: gatewayModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		if _, err := m.Register(context.Background(), &Auth{ID: id, Provider: "codex", Status: StatusActive}); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

// Dec 20 2026, 00:29:59 ET. A 504 preceded 182 empty picks across six sessions.
// The next independent pick must still see the only eligible account.
func TestCodexGatewayConcurrentPicks(t *testing.T) {
	m := gatewayManager(t, 1, &customStreamMockExecutor{identifier: "codex"})
	ctx := context.Background()
	m.MarkResult(ctx, Result{AuthID: "gateway-0", Provider: "codex", Model: gatewayModel, Error: &Error{HTTPStatus: 504, Message: "gateway timeout"}})
	s := &gatewayScheduler{}
	m.SetPluginScheduler(s)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Go(func() {
			for j := i; j < 182; j += 6 {
				opts := executor.Options{Metadata: map[string]any{"session_id": fmt.Sprint(i)}}
				a, _, _, err := m.pickNextMixed(ctx, []string{"codex"}, gatewayModel, opts, map[string]struct{}{})
				if err != nil || a == nil || a.ID != "gateway-0" {
					t.Errorf("pick %d: %v", j, err)
					return
				}
			}
		})
	}
	wg.Wait()
	if s.seen.Load() != 182 {
		t.Fatalf("scheduler received %d valid picks", s.seen.Load())
	}
}

type gatewayScheduler struct{ seen atomic.Int32 }

func (s *gatewayScheduler) SchedulerWantsAcrossPriorities() bool { return true }
func (s *gatewayScheduler) PickAuth(_ context.Context, r pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	if len(r.Candidates) == 1 && r.Candidates[0].ID == "gateway-0" {
		s.seen.Add(1)
	}
	return pluginapi.SchedulerPickResponse{}, false, nil
}

func TestCodexGatewayNoReplay(t *testing.T) {
	for _, kind := range []string{"plain", "stream", "bootstrap", "committed"} {
		t.Run(kind, func(t *testing.T) {
			var sends atomic.Int32
			failure := func(ctx context.Context) error {
				sends.Add(1)
				executor.MarkUpstreamAttempt(ctx)
				return customStatusError{code: 504, msg: "gateway timeout"}
			}
			e := &customStreamMockExecutor{identifier: "codex"}
			e.executeFn = func(ctx context.Context, _ *Auth, _ executor.Request, _ executor.Options) (executor.Response, error) {
				return executor.Response{}, failure(ctx)
			}
			e.streamFn = func(ctx context.Context, _ *Auth, _ executor.Request, _ executor.Options) (*executor.StreamResult, error) {
				err := failure(ctx)
				if kind == "stream" {
					return nil, err
				}
				ch := make(chan executor.StreamChunk, 2)
				if kind == "committed" {
					ch <- executor.StreamChunk{Payload: []byte("data: hello\n\n")}
				}
				ch <- executor.StreamChunk{Err: err}
				close(ch)
				return &executor.StreamResult{Chunks: ch}, nil
			}
			m := gatewayManager(t, 2, e)
			m.SetRetryConfig(2, time.Second, 2)
			ctx := context.Background()
			req := executor.Request{Model: gatewayModel}
			var err error
			if kind == "plain" {
				_, err = m.Execute(ctx, []string{"codex"}, req, executor.Options{})
			} else {
				var r *executor.StreamResult
				r, err = m.ExecuteStream(ctx, []string{"codex"}, req, executor.Options{Stream: true})
				var output bool
				if r != nil {
					for chunk := range r.Chunks {
						if len(chunk.Payload) > 0 {
							output = true
						}
						if chunk.Err != nil {
							err = chunk.Err
						}
					}
				}
				if output != (kind == "committed") {
					t.Fatalf("output=%v", output)
				}
			}
			if statusCodeFromError(err) != 504 || sends.Load() != 1 {
				t.Fatalf("sends=%d err=%v", sends.Load(), err)
			}
		})
	}
}

func TestCodexGatewayRespectsBlocks(t *testing.T) {
	for _, model := range []string{"", gatewayModel} {
		for _, code := range []int{401, 429, 504} {
			t.Run(fmt.Sprintf("%s-%d", model, code), func(t *testing.T) {
				m := gatewayManager(t, 1, &customStreamMockExecutor{identifier: "codex"})
				ctx := context.Background()
				delay := 2 * time.Minute
				before := time.Now()
				r := Result{AuthID: "gateway-0", Provider: "codex", Model: model, Error: &Error{HTTPStatus: code, Message: "denied"}}
				if code != 401 {
					r.RetryAfter = &delay
				}
				m.MarkResult(ctx, r)
				r.Error = &Error{HTTPStatus: 504, Message: "gateway timeout"}
				r.RetryAfter = nil
				m.MarkResult(ctx, r)
				a, _ := m.GetByID(r.AuthID)
				blocked, _, until := isAuthBlockedForModelForRequest(ctx, a, gatewayModel, time.Now())
				if !blocked || code != 401 && until.Before(before.Add(delay)) {
					t.Fatalf("lost block %d, deadline %v", code, until)
				}
			})
		}
	}
}

func TestCodexGatewaySchedulerEvidence(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		for _, count := range []int{1, 2} {
			t.Run(fmt.Sprintf("mixed=%v/count=%d", mixed, count), func(t *testing.T) {
				m := gatewayManager(t, count, &customStreamMockExecutor{identifier: "codex"})
				ctx := context.Background()
				s := &fakePluginScheduler{}
				m.SetPluginScheduler(s)
				opts := executor.Options{Metadata: map[string]any{pluginapi.CodexCooldownsKey: "spoof"}}
				pick := func() error {
					if mixed {
						_, _, _, err := m.pickNextMixed(ctx, []string{"codex"}, gatewayModel, opts, nil)
						return err
					}
					_, _, err := m.pickNext(ctx, "codex", gatewayModel, opts, nil)
					return err
				}
				if err := pick(); err != nil {
					t.Fatal(err)
				}
				if len(s.requests) != 1 || s.requests[0].Options.Metadata[pluginapi.CodexCooldownsKey] != nil {
					t.Fatal("spoof reached scheduler")
				}
				delay := 90 * time.Second
				start := time.Now()
				m.MarkResult(ctx, Result{AuthID: "gateway-0", Provider: "codex", Model: gatewayModel, Error: &Error{HTTPStatus: 504, Message: "gateway timeout"}, RetryAfter: &delay})
				if count == 1 {
					s.handled = true
					s.resp = pluginapi.SchedulerPickResponse{Handled: true, Reject: true, RejectHTTPStatus: 503, RejectCode: "affinity_account_unavailable", RejectReason: "host cooldown", RejectRetryAfterSeconds: 90}
				}
				err := pick()
				if (err != nil) != (count == 1) || len(s.requests) != 2 {
					t.Fatalf("err=%v picks=%d", err, len(s.requests))
				}
				if count == 1 {
					var h interface{ SafeResponseHeaders() http.Header }
					if !errors.As(err, &h) || h.SafeResponseHeaders().Get("Retry-After") != "90" || statusCodeFromError(err) != 503 {
						t.Fatalf("lost retry deadline: %v", err)
					}
				}
				req := s.requests[1]
				blocks, _ := req.Options.Metadata[pluginapi.CodexCooldownsKey].(map[string]any)
				entry, _ := blocks["gateway-0"].(map[string]any)
				raw, _ := entry["retry_at"].(string)
				until, parseErr := time.Parse(time.RFC3339Nano, raw)
				if parseErr != nil || until.Before(start.Add(delay)) || until.After(time.Now().Add(delay)) || len(blocks) != 1 || entry["model"] != gatewayModel || entry["reason"] != "host_cooldown" || len(req.Candidates) != count-1 || opts.Metadata[pluginapi.CodexCooldownsKey] != "spoof" {
					t.Fatalf("bad scheduler evidence: %+v", req)
				}
			})
		}
	}
}

// Dec 20 2026, 14:02Z. A 507 hid the only account for a minute, like the 503s
// and the 504 of that day.
func TestCodexGatewayTransientStatusesKeepTheAccount(t *testing.T) {
	for _, code := range []int{503, 504, 507} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			m := gatewayManager(t, 1, &customStreamMockExecutor{identifier: "codex"})
			m.MarkResult(t.Context(), Result{AuthID: "gateway-0", Provider: "codex", Model: gatewayModel, Error: &Error{HTTPStatus: code, Message: "upstream failed"}})
			a, _ := m.GetByID("gateway-0")
			if blocked, _, until := isAuthBlockedForModelForRequest(t.Context(), a, gatewayModel, time.Now()); blocked {
				t.Fatalf("the only account is hidden until %v", until)
			}
		})
	}
}

// An overloaded model without a Retry-After is asked once per request, and the
// client learns when to retry. Without the timer the capacity wait sent the
// same request about 19 times.
func TestCodexGatewayOverloadIsSentOnce(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old := transientErrorCooldownSeconds.Swap(0)
				defer transientErrorCooldownSeconds.Store(old)
				m, _ := newCodexCapacityWaitTestManager(t, true, 1)
				m.SetPluginScheduler(&fakePluginScheduler{acrossPriorities: true, pick: func(_ context.Context, r pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
					if len(r.Candidates) == 0 {
						return pluginapi.SchedulerPickResponse{Handled: true, Reject: true, RejectHTTPStatus: 503, RejectCode: "auth_unavailable", RejectReason: "absent"}, true, nil
					}
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: r.Candidates[0].ID}, true, nil
				}})
				sends := 0
				fail := func(ctx context.Context) error {
					sends++
					executor.MarkUpstreamAttempt(ctx)
					return overloadStatusError()
				}
				m.RegisterExecutor(&codexCapacityWaitTestExecutor{
					customStreamMockExecutor: customStreamMockExecutor{identifier: "codex",
						streamFn: func(ctx context.Context, _ *Auth, _ executor.Request, _ executor.Options) (*executor.StreamResult, error) {
							return nil, fail(ctx)
						}},
					executeFn: func(ctx context.Context, _ *Auth, _ executor.Request) (executor.Response, error) {
						return executor.Response{}, fail(ctx)
					},
				})
				var err error
				if stream {
					_, err = m.ExecuteStream(context.Background(), []string{"codex"}, executor.Request{Model: capacityWaitTestModel}, executor.Options{})
				} else {
					_, err = m.Execute(context.Background(), []string{"codex"}, executor.Request{Model: capacityWaitTestModel}, executor.Options{})
				}
				if hint := retryAfterFromError(err); sends != 1 || statusCodeFromError(err) != 503 || hint == nil || *hint <= 0 {
					t.Fatalf("sends=%d hint=%v err=%v", sends, hint, err)
				}
			})
		})
	}
}

func TestCodexGatewayStandaloneAndExplicitTimers(t *testing.T) {
	for _, kind := range []string{"standalone", "configured", "forced"} {
		t.Run(kind, func(t *testing.T) {
			m := gatewayManager(t, 1, &customStreamMockExecutor{identifier: "codex"})
			e := &Error{HTTPStatus: 504, Message: "gateway timeout"}
			switch kind {
			case "standalone":
				m.SetPluginScheduler(nil)
			case "configured":
				transientErrorCooldownSeconds.Store(30)
			case "forced":
				e.Code = ErrorCodeForceCooldown
			}
			m.MarkResult(t.Context(), Result{AuthID: "gateway-0", Provider: "codex", Model: gatewayModel, Error: e})
			a, _ := m.GetByID("gateway-0")
			if blocked, _, until := isAuthBlockedForModelForRequest(t.Context(), a, gatewayModel, time.Now()); !blocked || !until.After(time.Now()) {
				t.Fatal("expected active timer")
			}
		})
	}
}
