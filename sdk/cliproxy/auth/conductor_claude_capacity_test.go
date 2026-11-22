package auth

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type claudeCapacityRefreshExecutor struct {
	unauthorizedRefreshExecutor
	attempt               func(context.Context, *Auth, cliproxyexecutor.Request) error
	bootstrapUnauthorized bool
}

func (e *claudeCapacityRefreshExecutor) Execute(ctx context.Context, a *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, e.attempt(ctx, a, req)
}

func (e *claudeCapacityRefreshExecutor) ExecuteStream(ctx context.Context, a *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	err := e.attempt(ctx, a, req)
	if e.bootstrapUnauthorized && statusCodeFromError(err) == http.StatusUnauthorized {
		chunks := make(chan cliproxyexecutor.StreamChunk, 1)
		chunks <- cliproxyexecutor.StreamChunk{Err: err}
		close(chunks)
		return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
	}
	return nil, err
}

func TestClaudeCapacityRefreshRepicksBeforeDispatch(t *testing.T) {
	for _, mode := range []string{"nonstream", "stream", "bootstrap"} {
		for _, scenario := range []struct {
			name                 string
			status, picks, sends int
		}{
			{name: "scheduler rejects", status: http.StatusServiceUnavailable, picks: 4, sends: 2},
			{name: "second unauthorized", status: http.StatusUnauthorized, picks: 4, sends: 3},
			{name: "budget expires", status: 529, picks: 3, sends: 2},
		} {
			t.Run(mode+"/"+scenario.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					const model = "claude-sonnet-4-6"
					id := t.Name()
					m := NewManager(nil, nil, nil)
					m.SetRetryConfig(0, 0, 1)
					m.SetConfig(&config.Config{Claude: config.ClaudeConfig{WaitForModelCapacity: true}})
					reg := registry.GetGlobalRegistry()
					reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
					t.Cleanup(func() { reg.UnregisterClient(id) })

					var sends int
					executor := &claudeCapacityRefreshExecutor{
						unauthorizedRefreshExecutor: unauthorizedRefreshExecutor{id: "claude"},
						bootstrapUnauthorized:       mode == "bootstrap",
						attempt: func(ctx context.Context, a *Auth, req cliproxyexecutor.Request) error {
							cliproxyexecutor.MarkUpstreamAttempt(ctx)
							sends++
							if req.Model != model || a.ID != id {
								t.Fatalf("send %d changed model or account: %s, %s", sends, req.Model, a.ID)
							}
							if sends == 1 {
								return customStatusError{code: 529, msg: "overloaded", retryAfter: new(time.Second)}
							}
							if sends == 3 && authAccessToken(a) != "refreshed-access-token" {
								t.Fatal("re-admitted send did not use the refreshed credential")
							}
							return customStatusError{code: http.StatusUnauthorized, msg: "invalid access token"}
						},
					}
					if scenario.name == "budget expires" {
						executor.onRefresh = func() { <-time.After(claudeCapacityWaitBudget) }
					}
					m.RegisterExecutor(executor)
					a := &Auth{ID: id, Provider: "claude", Metadata: map[string]any{
						"access_token": "stale-access-token", "refresh_token": "refresh-token",
					}}
					if _, err := m.Register(context.Background(), a); err != nil {
						t.Fatal(err)
					}
					var picks int
					m.SetPluginScheduler(&fakePluginScheduler{
						acrossPriorities: true,
						pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
							picks++
							if len(req.Candidates) != 1 || req.Candidates[0].ID != id ||
								(req.Options.Metadata["claude_capacity_retry"] == true) != (picks > 1) {
								t.Fatalf("unexpected pick %d: %+v", picks, req)
							}
							if picks == 4 {
								if executor.RefreshCalls() != 1 || sends != 2 {
									t.Fatalf("repick order: %d refreshes, %d sends", executor.RefreshCalls(), sends)
								}
								if scenario.name == "scheduler rejects" {
									return pluginapi.SchedulerPickResponse{Handled: true, Reject: true, RejectCode: "quota_admission_limited", RejectHTTPStatus: http.StatusServiceUnavailable, RejectReason: "quota changed"}, true, nil
								}
							}
							return pluginapi.SchedulerPickResponse{Handled: true, AuthID: id}, true, nil
						},
					})
					req := cliproxyexecutor.Request{Model: model}
					opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Stream: mode != "nonstream"}
					var err error
					if opts.Stream {
						var stream *cliproxyexecutor.StreamResult
						stream, err = m.ExecuteStream(context.Background(), []string{"claude"}, req, opts)
						if stream != nil {
							for chunk := range stream.Chunks {
								if chunk.Err != nil {
									err = chunk.Err
								}
							}
						}
					} else {
						_, err = m.Execute(context.Background(), []string{"claude"}, req, opts)
					}
					if statusCodeFromError(err) != scenario.status || picks != scenario.picks || sends != scenario.sends || executor.RefreshCalls() != 1 {
						t.Fatalf("got error %v (status %d), %d picks, %d sends, %d refreshes", err, statusCodeFromError(err), picks, sends, executor.RefreshCalls())
					}
				})
			})
		}
	}
}

func TestClaudeCapacityRetrySchedulesOnlyTheSameUpstreamModel(t *testing.T) {
	const alias, model = "capacity-fixture-alias", "claude-sonnet-4-6"
	for _, alternate := range []bool{false, true} {
		name := "wait on original"
		if alternate {
			name = "select eligible alternate"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := NewManager(nil, nil, nil)
				m.SetRetryConfig(0, 0, 1)
				cfg := &config.Config{Claude: config.ClaudeConfig{WaitForModelCapacity: true}}
				upstream := []string{model, "claude-opus-4-6"}
				if alternate {
					upstream = append(upstream, model)
				}
				ids := make([]string, len(upstream))
				for i, name := range upstream {
					ids[i] = t.Name() + "/" + string(rune('a'+i))
					cfg.ClaudeKey = append(cfg.ClaudeKey, config.ClaudeKey{
						APIKey: ids[i],
						Models: []config.ClaudeModel{{Name: name, Alias: alias}},
					})
				}
				m.SetConfig(cfg)
				reg := registry.GetGlobalRegistry()
				for _, id := range ids {
					auth := &Auth{ID: id, Provider: "claude", Attributes: map[string]string{"api_key": id}}
					reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: alias}})
					t.Cleanup(func() { reg.UnregisterClient(id) })
					if _, err := m.Register(context.Background(), auth); err != nil {
						t.Fatal(err)
					}
				}
				var attempts []string
				var picks int
				now := time.Now()
				m.SetPluginScheduler(&fakePluginScheduler{
					acrossPriorities: true,
					pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
						picks++
						selected := ids[0]
						if picks == 2 && alternate {
							selected = ids[2]
						}
						found := false
						for _, candidate := range req.Candidates {
							found = found || candidate.ID == selected
							if picks > 1 && candidate.ID == ids[1] {
								t.Fatal("retry scheduler saw a credential mapped to a different model")
							}
							if candidate.ID == ids[0] && picks == 2 {
								if candidate.Metadata["claude_capacity_cooling"] != true ||
									candidate.Metadata["claude_capacity_retry_at"] != now.Add(3*time.Second).UTC().Format(time.RFC3339Nano) {
									t.Fatalf("cooling markers = %v", candidate.Metadata)
								}
							}
						}
						if got := req.Options.Metadata["claude_capacity_retry"] == true; got != (picks > 1) || !found {
							t.Fatalf("pick %d: candidates %+v, retry marker %v", picks, req.Candidates, got)
						}
						return pluginapi.SchedulerPickResponse{Handled: true, AuthID: selected}, true, nil
					},
				})
				m.RegisterExecutor(&customStreamMockExecutor{
					identifier: "claude",
					streamFn: func(ctx context.Context, a *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
						attempts = append(attempts, a.ID)
						if req.Model != model {
							t.Fatalf("upstream model switched to %s", req.Model)
						}
						cliproxyexecutor.MarkUpstreamAttempt(ctx)
						if len(attempts) == 1 {
							return nil, customStatusError{code: 529, msg: "overloaded", retryAfter: new(3 * time.Second)}
						}
						return successStreamResult(), nil
					},
				})
				req := cliproxyexecutor.Request{Model: alias}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Stream: true}
				stream, err := m.ExecuteStream(context.Background(), []string{"claude"}, req, opts)
				if err != nil {
					t.Fatal(err)
				}
				for chunk := range stream.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
				}
				wantAttempts := []string{ids[0], ids[0]}
				wantPicks, wantElapsed := 3, 3*time.Second
				if alternate {
					wantAttempts[1], wantPicks, wantElapsed = ids[2], 2, 0
				}
				if !slices.Equal(attempts, wantAttempts) || picks != wantPicks || time.Since(now) != wantElapsed {
					t.Fatalf("attempts %v, picks %d, elapsed %s", attempts, picks, time.Since(now))
				}
			})
		})
	}
}

func TestClaudeKeepAliveDuringExtendedSchedulerHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := WithClaudeCapacityKeepAlive(context.Background())
		state := ctx.Value(claudeKeepAliveKey{}).(*claudeKeepAlive)
		since := time.Now()
		state.schedulerSince.Store(&since)
		before := AllowClaudeCapacityKeepAlive(ctx)
		<-time.After(claudeCapacityWaitBudget)
		during := AllowClaudeCapacityKeepAlive(ctx)
		state.schedulerSince.Store(nil)
		after := AllowClaudeCapacityKeepAlive(ctx)
		AllowOrdinaryClaudeKeepAlive(ctx)
		if got := []bool{before, during, after, AllowClaudeCapacityKeepAlive(ctx)}; !slices.Equal(got, []bool{false, true, false, true}) {
			t.Fatalf("keepalive phases = %v", got)
		}
	})
}
