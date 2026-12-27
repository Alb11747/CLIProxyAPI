package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexfunding"
	exec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestCodexFundingAdmission(t *testing.T) {
	t.Setenv("CLIPROXY_CODEX_FUNDING_REQUIRED", "1")
	for _, mode := range []string{"plan", "credit", "no verdict", "no reservation", "plan only", "builtin", "spoofed marker"} {
		t.Run(mode, func(t *testing.T) {
			m, ids := newCodexCapacityWaitTestManager(t, false, 1)
			ctx := exec.WithRequestExecutionID(t.Context(), "funding-request")
			opts := exec.Options{Stream: true, Headers: http.Header{"X-T3-Allow-Credits": {"1"}}}
			if mode == "plan only" {
				opts.Headers.Set("X-T3-Plan-Only", "1")
			}
			if mode == "spoofed marker" {
				opts.Metadata = map[string]any{"codex_funding": "plan"}
				opts.Headers.Set("Codex-Funding", "plan")
			}
			m.SetPluginScheduler(&fakePluginScheduler{pick: func(ctx context.Context, r pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				if mode == "builtin" {
					return pluginapi.SchedulerPickResponse{}, false, nil
				}
				if r.CodexSendID == "" || r.RequestID != "funding-request" || r.Attempt != 1 {
					t.Fatalf("missing challenge or identity")
				}
				p := pluginapi.SchedulerPickResponse{Handled: true, AuthID: ids[0]}
				if mode == "plan" {
					p.CodexFunding = "plan"
				} else if mode != "spoofed marker" {
					p.CodexWindowID = "window"
					if mode != "no verdict" {
						p.CodexFunding = "credit"
					}
					if mode != "no reservation" {
						p.CodexCreditReservation = &pluginapi.CodexCreditReservation{RequestID: r.RequestID, AuthID: ids[0], Attempt: r.Attempt, Provider: "codex", SendID: r.CodexSendID, WindowID: "window", ReservationID: r.CodexSendID, ExpiresAtUnix: time.Now().Add(time.Minute).Unix()}
					}
				}
				return p, true, nil
			}})
			calls := 0
			m.RegisterExecutor(&customStreamMockExecutor{identifier: "codex", streamFn: func(c context.Context, a *Auth, _ exec.Request, _ exec.Options) (*exec.StreamResult, error) {
				calls++
				if credit, err := codexfunding.Consume(c, a.ID); err != nil || credit != (mode == "credit") {
					t.Fatalf("proof propagation: %v %v", credit, err)
				}
				chunks := make(chan exec.StreamChunk, 1)
				chunks <- exec.StreamChunk{Payload: []byte("ok")}
				close(chunks)
				return &exec.StreamResult{Chunks: chunks}, nil
			}})
			result, err := m.ExecuteStream(ctx, []string{"codex"}, exec.Request{Model: capacityWaitTestModel}, opts)
			if result != nil {
				for range result.Chunks {
				}
			}
			if mode == "plan" || mode == "credit" {
				if err != nil || calls != 1 {
					t.Fatalf("calls %d error %v", calls, err)
				}
			} else if calls != 0 || err == nil {
				t.Fatalf("unexpected dispatch %d error %v", calls, err)
			}
		})
	}
}

// The websocket pinned-auth loop creates a new request lifecycle when it
// re-enters the stream handler. Even a new reservation must not buy a retry.
func TestCodexFundingWebsocketReentry(t *testing.T) {
	t.Setenv("CLIPROXY_CODEX_FUNDING_REQUIRED", "1")
	dispatch := func(parent context.Context, requestID string) error {
		ctx := exec.NextSelectionAttempt(exec.WithRequestExecutionID(parent, requestID))
		challenge := codexfunding.SendID(ctx)
		req := pluginapi.SchedulerPickRequest{RequestID: requestID, Attempt: 1, CodexSendID: challenge}
		res := pluginapi.SchedulerPickResponse{Handled: true, AuthID: "a", CodexFunding: "credit", CodexWindowID: "w", CodexCreditReservation: &pluginapi.CodexCreditReservation{RequestID: requestID, AuthID: "a", Attempt: 1, Provider: "codex", WindowID: "w", SendID: challenge, ReservationID: challenge, ExpiresAtUnix: time.Now().Add(time.Minute).Unix()}}
		if err := codexfunding.Bind(ctx, req, res, "a", "codex", http.Header{"X-T3-Allow-Credits": {"1"}}); err != nil {
			t.Fatal(err)
		}
		_, err := codexfunding.Consume(ctx, "a")
		return err
	}
	turn := codexfunding.NewTurn(t.Context())
	if err := dispatch(turn, "first"); err != nil || !codexfunding.Spent(turn) {
		t.Fatalf("first send: %v", err)
	}
	if err := dispatch(turn, "fallback"); err == nil {
		t.Fatal("second lifecycle reused a charged turn")
	}
	next := codexfunding.NewTurn(t.Context())
	if err := dispatch(next, "next"); err != nil {
		t.Fatalf("next turn: %v", err)
	}
}
