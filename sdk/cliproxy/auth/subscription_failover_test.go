package auth

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestSubscriptionQuotaFailoverBeforeOutput(t *testing.T) {
	for _, tc := range []struct {
		name, phase                                                         string
		commit, wait, pin, bound, noAuthorization, noRoom, replacementFails bool
	}{
		{name: "replacement succeeds", phase: "before_output"},
		{name: "keepalive already committed", phase: "after_output", commit: true},
		{name: "wait when out", phase: "before_output", wait: true},
		{name: "host pin", phase: "before_output", pin: true},
		{name: "bound responses continuation", phase: "before_output", bound: true},
		{name: "old or unrelated plugin", phase: "before_output", noAuthorization: true},
		{name: "no eligible replacement", phase: "before_output", noRoom: true},
		{name: "replacement fails", phase: "before_output", replacementFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, ids := newCodexCapacityWaitTestManager(t, false, 2)
			manager.SetRetryConfig(0, 0, 0)
			ctx := WithSubscriptionQuotaTracking(context.Background())
			opts := cliproxyexecutor.Options{Stream: true, Headers: make(http.Header), Metadata: make(map[string]any)}
			if tc.commit {
				BeginSubscriptionOutput(ctx)(true)
			}
			if tc.wait {
				opts.Headers.Set(waitWhenOutHeader, "1")
			}
			if tc.pin {
				opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = ids[0]
			}
			if tc.bound {
				opts.OriginalRequest = []byte(`{"previous_response_id":"resp_bound"}`)
			}
			var attempts []string
			retryAfter := time.Hour
			quotaErr := customStatusError{code: 429, msg: `{"error":{"type":"usage_limit_reached"}}`, retryAfter: &retryAfter}
			manager.RegisterExecutor(&customStreamMockExecutor{
				identifier: "codex",
				streamFn: func(_ context.Context, selected *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
					attempts = append(attempts, selected.ID)
					if selected.ID == ids[0] || tc.replacementFails {
						chunks := make(chan cliproxyexecutor.StreamChunk, 1)
						chunks <- cliproxyexecutor.StreamChunk{Err: quotaErr}
						close(chunks)
						return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
					}
					chunks := make(chan cliproxyexecutor.StreamChunk, 1)
					chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.completed\"}\n\n")}
					close(chunks)
					return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
				},
			})
			scheduler := &fakePluginScheduler{
				pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
					from, _ := req.Options.Metadata[subscriptionRetryFromKey].(string)
					if from == "" {
						return pluginapi.SchedulerPickResponse{Handled: true, AuthID: ids[0]}, true, nil
					}
					if from != ids[0] || !slices.Equal(req.Providers, []string{"codex"}) {
						t.Fatalf("retry request has wrong provider or original auth: %+v", req)
					}
					if tc.noRoom || len(req.Candidates) == 0 {
						return pluginapi.SchedulerPickResponse{Handled: true, Reject: true}, true, nil
					}
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: ids[1], SubscriptionFailover: !tc.noAuthorization}, true, nil
				},
			}
			manager.SetPluginScheduler(scheduler)
			result, err := manager.ExecuteStream(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: capacityWaitTestModel}, opts)
			wantReplacement := !(tc.pin || tc.bound || tc.wait || tc.commit || tc.noAuthorization || tc.noRoom)
			succeeded := wantReplacement && !tc.replacementFails
			if succeeded {
				if err != nil {
					t.Fatal(err)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
				}
			} else if !isSubscriptionQuotaError("codex", err) {
				t.Fatalf("lost the native quota error: %v", err)
			}
			want := ids[:1]
			if wantReplacement {
				want = ids[:2]
			}
			if !slices.Equal(attempts, want) {
				t.Fatalf("dispatched to %v, want %v", attempts, want)
			}
			meta := SubscriptionQuotaMetadata(ctx, nil, succeeded)
			count := meta["cliproxy_subscription_quota"].(map[string]map[string]uint64)["codex"][tc.phase]
			wantCount := uint64(1)
			if tc.replacementFails {
				wantCount++
			}
			if count != wantCount {
				t.Fatalf("got %d %s quota failures, want %d", count, tc.phase, wantCount)
			}
			notice, _ := meta["cliproxy_subscription_switch"].(map[string]string)
			if succeeded && (notice["from"] != ids[0] || notice["to"] != ids[1]) || !succeeded && notice != nil {
				t.Fatalf("wrong switch for the outcome: %+v", notice)
			}
		})
	}
}

func TestSubscriptionQuotaErrorSelectorsExcludeOverload(t *testing.T) {
	if isSubscriptionQuotaError("codex", customStatusError{code: 429, msg: `{"error":{"type":"rate_limit_error"}}`}) {
		t.Fatal("generic rate limit must not authorize subscription failover")
	}
}

func TestSubscriptionQuotaNonStreamingFailover(t *testing.T) {
	manager, ids := newCodexCapacityWaitTestManager(t, false, 2)
	manager.SetRetryConfig(0, 0, 0)
	ctx := WithSubscriptionQuotaTracking(context.Background())
	manager.SetPluginScheduler(&fakePluginScheduler{pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
		if req.Options.Metadata[subscriptionRetryFromKey] == ids[0] {
			return pluginapi.SchedulerPickResponse{Handled: true, SubscriptionFailover: true, AuthID: ids[1]}, true, nil
		}
		return pluginapi.SchedulerPickResponse{Handled: true, AuthID: ids[0]}, true, nil
	}})
	manager.RegisterExecutor(&mockCustomErrorExecutor{
		identifier: "codex",
		executeFn: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			if auth.ID == ids[0] {
				return cliproxyexecutor.Response{}, customStatusError{code: 429, msg: `{"type":"usage_limit_reached"}`}
			}
			return cliproxyexecutor.Response{Payload: []byte(`{"status":"completed"}`)}, nil
		},
	})
	opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.CanonicalSessionIDMetadataKey: "codex:session"}}
	if _, err := manager.Execute(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: capacityWaitTestModel}, opts); err != nil {
		t.Fatal(err)
	}
	notice, _ := SubscriptionQuotaMetadata(ctx, nil, true)["cliproxy_subscription_switch"].(map[string]string)
	if notice["from"] != ids[0] || notice["to"] != ids[1] || notice["session"] != "codex:session" {
		t.Fatalf("missing successful replacement: %v", notice)
	}
}

func TestSubscriptionQuotaStreamErrorAfterCommittedPayload(t *testing.T) {
	manager, ids := newCodexCapacityWaitTestManager(t, false, 2)
	ctx := WithSubscriptionQuotaTracking(context.Background())
	ready := make(chan struct{})
	scheduler := &fakePluginScheduler{handled: true, resp: pluginapi.SchedulerPickResponse{Handled: true, AuthID: ids[0]}}
	manager.SetPluginScheduler(scheduler)
	manager.RegisterExecutor(&customStreamMockExecutor{
		identifier: "codex",
		streamFn: func(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
			chunks := make(chan cliproxyexecutor.StreamChunk, 1)
			chunks <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"type":"response.output_text.delta","delta":"partial"}`)}
			go func() {
				defer close(chunks)
				<-ready
				chunks <- cliproxyexecutor.StreamChunk{Err: customStatusError{code: 429, msg: `{"error":{"type":"usage_limit_reached"}}`}}
			}()
			return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
		},
	})
	result, err := manager.ExecuteStream(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: capacityWaitTestModel}, cliproxyexecutor.Options{Stream: true})
	if err != nil {
		close(ready)
		t.Fatal(err)
	}
	first := <-result.Chunks
	if len(first.Payload) == 0 {
		close(ready)
		t.Fatalf("missing initial payload: %+v", first)
	}
	BeginSubscriptionOutput(ctx)(true)
	close(ready)
	chunk := <-result.Chunks
	if !isSubscriptionQuotaError("codex", chunk.Err) {
		t.Fatalf("lost the post-output quota error: %v", chunk.Err)
	}
	for range result.Chunks {
	}
	counts := SubscriptionQuotaMetadata(ctx, nil, false)["cliproxy_subscription_quota"].(map[string]map[string]uint64)
	if scheduler.calls != 1 || counts["codex"]["after_output"] != 1 || counts["codex"]["before_output"] != 0 {
		t.Fatalf("retried or misclassified an error after output: calls=%d counts=%+v", scheduler.calls, counts)
	}
}
