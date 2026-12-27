package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	ex "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestClaudeSupersededStopsOnlyThisRequest(t *testing.T) {
	for _, phase := range []string{"prepare", "send", "strict"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			const model = "claude-sonnet-4-6"
			id := t.Name()
			m := NewManager(nil, nil, nil)
			reg := registry.GetGlobalRegistry()
			for _, candidate := range []string{id, id + "-other"} {
				reg.RegisterClient(candidate, "claude", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { reg.UnregisterClient(candidate) })
				if _, err := m.Register(ctx, &Auth{ID: candidate, Provider: "claude", Metadata: map[string]any{"access_token": "initial", "refresh_token": "synthetic"}}); err != nil {
					t.Fatal(err)
				}
			}
			picks, sends := 0, 0
			m.SetPluginScheduler(&fakePluginScheduler{acrossPriorities: true, pick: func(ctx context.Context, r pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				picks++
				if picks == 1 {
					if len(r.Candidates) != 2 {
						t.Fatal("expected two eligible accounts")
					}
					a, _ := m.GetByID(id)
					next := a.Clone()
					next.Metadata["access_token"] = "changed"
					var err error
					if phase == "strict" {
						_, err = m.UpdateRefreshedAuth(ctx, a, next)
					} else {
						_, err = m.Update(ctx, next)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: id}, true, nil
			}})
			executor := &claudeCancellationTestExecutor{}
			if phase == "prepare" {
				executor.prepareFn = func(ctx context.Context, a *Auth) (*Auth, error) { return a, nil }
			}
			executor.executeFn = func(ctx context.Context, a *Auth) (ex.Response, error) {
				if a.ID != id {
					t.Fatal("tried a different account")
				}
				if phase == "strict" {
					ctx = m.withExecutionAuthRefresh(ctx, executionAuthRefreshOptions{expectedVersion: &a.CredentialVersion})
				}
				if _, err := ClaudeDispatchAuth(ctx, a); err != nil {
					return ex.Response{}, err
				}
				sends++
				return ex.Response{Payload: []byte("ok")}, nil
			}
			m.RegisterExecutor(executor)
			run := func() error {
				_, err := m.Execute(ctx, []string{"claude"}, ex.Request{Model: model}, ex.Options{})
				return err
			}
			err := run()
			if !errors.Is(err, errVerifyCredentialSuperseded) || !isRequestScopedError(err) || clienterror.HTTPStatusFromError(err) != http.StatusServiceUnavailable {
				t.Fatalf("expected request-scoped 503 preserving the superseded cause, got %T (status %d)", err, clienterror.HTTPStatusFromError(err))
			}
			if picks != 1 || sends != 0 {
				t.Fatalf("picks=%d sends=%d", picks, sends)
			}
			current, _ := m.GetByID(id)
			if blocked, _, _ := isAuthBlockedForModel(current, model, time.Now()); blocked {
				t.Fatal("account cooled down")
			}
			if err := run(); err != nil || picks != 2 || sends != 1 {
				t.Fatalf("next request: error=%T picks=%d sends=%d", err, picks, sends)
			}
		})
	}
}
