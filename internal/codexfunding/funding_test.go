package codexfunding

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func fixture(ctx context.Context) (pluginapi.SchedulerPickRequest, pluginapi.SchedulerPickResponse, http.Header) {
	nonce := SendID(ctx)
	req := pluginapi.SchedulerPickRequest{RequestID: "r", Attempt: 1, CodexSendID: nonce}
	res := pluginapi.SchedulerPickResponse{Handled: true, AuthID: "a", CodexFunding: "credit", CodexWindowID: "w", CodexCreditReservation: &pluginapi.CodexCreditReservation{RequestID: "r", AuthID: "a", Provider: "codex", WindowID: "w", SendID: nonce, ReservationID: nonce, Attempt: 1, ExpiresAtUnix: time.Now().Add(time.Minute).Unix()}}
	return req, res, http.Header{"X-T3-Allow-Credits": {"1"}}
}
func TestCodexFundingStrict(t *testing.T) {
	t.Setenv("CLIPROXY_CODEX_FUNDING_REQUIRED", "1")
	for _, tc := range []string{"omitted verdict", "omitted marker", "both omitted", "plan with marker", "plan only", "no intent", "request", "attempt", "auth", "provider", "window", "send", "empty reservation", "expired", "unknown"} {
		t.Run(tc, func(t *testing.T) {
			ctx := NewSelection(t.Context())
			req, res, h := fixture(ctx)
			m := res.CodexCreditReservation
			switch tc {
			case "omitted verdict":
				res.CodexFunding = ""
			case "omitted marker":
				res.CodexCreditReservation = nil
			case "both omitted":
				res.CodexCreditReservation = nil
				res.CodexFunding = ""
			case "plan with marker":
				res.CodexFunding = "plan"
			case "plan only":
				h.Set("X-T3-Plan-Only", "1")
			case "no intent":
				h = nil
			case "request":
				m.RequestID = "other"
			case "attempt":
				m.Attempt = 2
			case "auth":
				m.AuthID = "b"
			case "provider":
				m.Provider = "claude"
			case "window":
				m.WindowID = "other"
			case "send":
				m.SendID = "other"
			case "empty reservation":
				m.ReservationID = ""
			case "expired":
				m.ExpiresAtUnix = time.Now().Unix()
			case "unknown":
				res.CodexFunding = "other"
			}
			if Bind(ctx, req, res, "a", "codex", h) == nil {
				t.Fatal("bound invalid proof")
			}
			if _, err := Consume(ctx, "a"); err == nil {
				t.Fatal("missing proof allowed send")
			}
		})
	}
}
func TestCodexFundingSingleUse(t *testing.T) {
	t.Setenv("CLIPROXY_CODEX_FUNDING_REQUIRED", "1")
	ctx := NewSelection(t.Context())
	req, res, h := fixture(ctx)
	if err := Bind(ctx, req, res, "a", "codex", h); err != nil {
		t.Fatal(err)
	}
	if _, err := Consume(ctx, "b"); err == nil {
		t.Fatal("different account allowed")
	}
	var sent atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if credit, err := Consume(ctx, "a"); credit && err == nil {
				sent.Add(1)
			}
		})
	}
	wg.Wait()
	if sent.Load() != 1 {
		t.Fatal(sent.Load())
	}
	retry := NewSelection(ctx)
	r3, p3, h3 := fixture(retry)
	if err := Bind(retry, r3, p3, "a", "codex", h3); err != nil {
		t.Fatal(err)
	}
	if _, err := Consume(retry, "a"); err == nil {
		t.Fatal("retry allowed a second credit send")
	}
	next := NewSelection(NewLifecycle(ctx))
	r2, p2, _ := fixture(next)
	if Bind(next, r2, res, "a", "codex", h) == nil {
		t.Fatal("accepted stale challenge")
	}
	p2.CodexCreditReservation.ReservationID = res.CodexCreditReservation.ReservationID
	if err := Bind(next, r2, p2, "a", "codex", h); err != nil {
		t.Fatal(err)
	}
	if _, err := Consume(next, "a"); err == nil {
		t.Fatal("reservation reused")
	}
}
func TestCodexFundingBridgeAndPlan(t *testing.T) {
	for _, mode := range []string{"", "1"} {
		t.Setenv("CLIPROXY_CODEX_FUNDING_REQUIRED", mode)
		ctx := NewSelection(t.Context())
		req, res, h := fixture(ctx)
		if mode == "" && Bind(ctx, req, res, "a", "codex", h) == nil {
			t.Fatal("legacy accepted reservation")
		}
		if Bind(ctx, req, res, "a", "claude", h) != nil {
			t.Fatal("Claude affected")
		}
		res.CodexCreditReservation = nil
		if mode == "" && Bind(ctx, req, res, "a", "codex", h) == nil {
			t.Fatal("legacy accepted credit verdict")
		}
		res.CodexFunding = "plan"
		if mode == "" {
			res.CodexFunding = ""
		}
		if err := Bind(ctx, req, res, "a", "codex", h); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if credit, err := Consume(ctx, "a"); err != nil || credit {
				t.Fatalf("plan retry %v %v", credit, err)
			}
		}
	}
}
