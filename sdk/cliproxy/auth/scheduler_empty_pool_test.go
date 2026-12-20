package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestPluginSchedulerExplainsUnavailableAccount(t *testing.T) {
	for _, pool := range []string{"empty", "cooldown"} {
		for _, route := range []string{"single", "mixed"} {
			t.Run(pool+"/"+route, func(t *testing.T) {
				manager := NewManager(nil, &RoundRobinSelector{}, nil)
				manager.executors["claude"] = schedulerTestExecutor{provider: "claude"}
				if pool == "cooldown" {
					_, err := manager.Register(context.Background(), &Auth{
						ID: "assigned-account", Provider: "claude",
						Quota: QuotaState{Exceeded: true, NextRecoverAt: time.Now().Add(time.Hour)},
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				const explanation = "Usage limit reached; assigned account resets at 2026-11-02T15:10:00Z."
				scheduler := &fakePluginScheduler{handled: true, resp: pluginapi.SchedulerPickResponse{
					Handled: true, Reject: true, RejectCode: "quota_admission_limited",
					RejectReason: explanation, RejectHTTPStatus: http.StatusServiceUnavailable,
				}}
				manager.SetPluginScheduler(scheduler)
				var picked *Auth
				var err error
				if route == "single" {
					picked, _, err = manager.pickNext(context.Background(), "claude", "", cliproxyexecutor.Options{}, nil)
				} else {
					picked, _, _, err = manager.pickNextMixed(context.Background(), []string{"claude"}, "", cliproxyexecutor.Options{}, nil)
				}
				var authErr *Error
				if picked != nil || !errors.As(err, &authErr) || authErr.Message != explanation || authErr.HTTPStatus != http.StatusServiceUnavailable {
					t.Fatalf("pick = %v, error = %v; want the retryable assigned-account explanation", picked, err)
				}
				if scheduler.calls != 1 || len(scheduler.requests[0].Candidates) != 0 {
					t.Fatalf("scheduler requests = %#v; want one empty-pool notification", scheduler.requests)
				}
			})
		}
	}
}

func TestEmptyPoolPluginCannotDelegateAroundCooldown(t *testing.T) {
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	scheduler := &fakePluginScheduler{handled: true, resp: pluginapi.SchedulerPickResponse{
		Handled: true, AuthID: "unavailable-account", DelegateBuiltin: pluginapi.SchedulerBuiltinRoundRobin,
	}}
	picked, handled, _, err := manager.pickViaPluginScheduler(context.Background(), scheduler, "claude", []string{"claude"}, "", cliproxyexecutor.Options{}, nil, nil, nil, nil)
	if picked != nil || handled || err != nil || scheduler.calls != 1 {
		t.Fatalf("empty-pool selection = %v, %v, %v; calls = %d", picked, handled, err, scheduler.calls)
	}
}
