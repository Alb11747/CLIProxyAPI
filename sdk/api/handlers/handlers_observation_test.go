package handlers

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type observationScheduler struct {
	picks []pluginapi.SchedulerPickRequest
}

func (s *observationScheduler) PickAuth(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	s.picks = append(s.picks, req)
	return pluginapi.SchedulerPickResponse{}, false, nil
}

type observationUsage struct {
	model   string
	records chan coreusage.Record
}

func (u observationUsage) HandleUsage(_ context.Context, record coreusage.Record) {
	if u.records != nil && record.Model == u.model {
		u.records <- record
	}
}

func TestHandlerExecutionIdentityAcrossCredentialRetry(t *testing.T) {
	for _, mode := range []string{"execute", "count", "stream"} {
		t.Run(mode, func(t *testing.T) {
			model := "observation-retry-" + mode
			capture := observationUsage{model: model, records: make(chan coreusage.Record, 4)}
			coreusage.RegisterNamedPlugin(model, capture)
			t.Cleanup(func() { coreusage.RegisterNamedPlugin(model, observationUsage{}) })
			calls := 0
			execute := func(ctx context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
				calls++
				reporter := helps.NewUsageReporter(ctx, "codex", model, auth)
				logging.SetResponseHeaders(ctx, http.Header{"X-Attempt": {auth.ID}})
				if calls == 1 {
					err := &coreauth.Error{Code: "upstream_error", Message: "retry", HTTPStatus: http.StatusServiceUnavailable}
					reporter.PublishFailure(ctx, err)
					return coreexecutor.Response{}, err
				}
				reporter.Publish(ctx, coreusage.Detail{InputTokens: 2, OutputTokens: 1, TotalTokens: 3})
				return coreexecutor.Response{Payload: []byte("ok")}, nil
			}
			executor := &interceptorCaptureExecutor{execute: execute, executeCount: execute}
			executor.stream = func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
				resp, err := execute(ctx, auth, req, opts)
				if err != nil {
					return nil, err
				}
				chunks := make(chan coreexecutor.StreamChunk, 1)
				chunks <- coreexecutor.StreamChunk{Payload: resp.Payload}
				close(chunks)
				return &coreexecutor.StreamResult{Chunks: chunks}, nil
			}
			h := newInterceptorHandler(t, model, executor, &sdkconfig.SDKConfig{})
			h.AuthManager.SetRetryConfig(0, 0, 2)
			second := &coreauth.Auth{ID: model + "-second", Provider: "codex", Status: coreauth.StatusActive}
			if _, err := h.AuthManager.Register(context.Background(), second); err != nil {
				t.Fatal(err)
			}
			registry.GetGlobalRegistry().RegisterClient(second.ID, "codex", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(second.ID) })
			scheduler := &observationScheduler{}
			h.AuthManager.SetPluginScheduler(scheduler)
			var lifecycleID string
			completed := make(chan pluginapi.RequestCompletion, 1)
			h.SetPluginHost(&handlerInterceptorTestHost{
				interceptRequestBeforeAuth: func(ctx context.Context, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
					lifecycleID = req.RequestID
					if coreexecutor.RequestExecutionID(ctx) != lifecycleID {
						t.Error("before-auth context lost lifecycle ID")
					}
					return pluginapi.RequestInterceptResponse{}
				},
				completeRequest: func(_ context.Context, completion pluginapi.RequestCompletion) { completed <- completion },
			})
			payload := []byte(`{"model":"` + model + `"}`)
			switch mode {
			case "execute":
				if _, _, err := h.ExecuteWithAuthManager(context.Background(), "openai", model, payload, ""); err != nil {
					t.Fatal(err)
				}
			case "count":
				if _, _, err := h.ExecuteCountWithAuthManager(context.Background(), "openai", model, payload, ""); err != nil {
					t.Fatal(err)
				}
			case "stream":
				chunks, _, errs := h.ExecuteStreamWithAuthManager(context.Background(), "openai", model, payload, "")
				for range chunks {
				}
				for err := range errs {
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			if len(scheduler.picks) != 2 || lifecycleID == "" {
				t.Fatalf("picks=%v lifecycle=%q", scheduler.picks, lifecycleID)
			}
			ids := make(map[string]bool)
			for attempt := 1; attempt <= 2; attempt++ {
				pick := scheduler.picks[attempt-1]
				if pick.RequestID != lifecycleID || pick.Attempt != attempt {
					t.Fatalf("pick identity = %q %d", pick.RequestID, pick.Attempt)
				}
				select {
				case rec := <-capture.records:
					if rec.ExecutionRequestID != lifecycleID || rec.Attempt != attempt || rec.RequestID == "" || rec.RequestID == lifecycleID || ids[rec.RequestID] {
						t.Fatalf("usage identity = %#v", rec)
					}
					ids[rec.RequestID] = true
					if rec.Failed != (attempt == 1) || rec.ResponseHeaders.Get("X-Attempt") != rec.AuthID || rec.ResponseHeadersCapturedAt.IsZero() ||
						!rec.ResponseHeaderCapturedAt["X-Attempt"].Equal(rec.ResponseHeadersCapturedAt) {
						t.Fatalf("attempt evidence = %#v", rec)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("missing usage")
				}
			}
			select {
			case completion := <-completed:
				if completion.RequestID != lifecycleID || completion.Outcome != pluginapi.RequestCompletionSucceeded {
					t.Fatalf("completion=%#v", completion)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("missing completion")
			}
		})
	}
}
