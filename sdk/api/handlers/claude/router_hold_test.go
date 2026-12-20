package claude

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type holdTestScheduler struct{}

func (holdTestScheduler) PickAuth(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	return pluginapi.SchedulerPickResponse{Handled: true, Reject: true, RejectCode: pluginapi.ClaudeRouterHoldCode, RejectHTTPStatus: 503, RejectRetryAfterSeconds: 73, RejectReason: "cold request parked [router_hold=h1]", RejectBody: []byte(`{"type":"error","error":{"type":"quota_admission_limited","message":"cold request parked [router_hold=h1]"},"router_hold":"h1","waits":[{"generation":7}]}`)}, true, nil
}

func TestClaudeRouterHoldCommitBoundary(t *testing.T) {
	const model, id = "hold-commit-model", "hold-commit-auth"
	m := coreauth.NewManager(nil, nil, nil)
	m.RegisterExecutor(&issue7521ClaudeExecutor{})
	m.SetPluginScheduler(holdTestScheduler{})
	if _, err := m.Register(t.Context(), &coreauth.Auth{ID: id, Provider: "claude", Status: coreauth.StatusActive}); err != nil {
		t.Fatal(err)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(id) })
	_, err := m.Execute(t.Context(), []string{"claude"}, coreexecutor.Request{Model: model}, coreexecutor.Options{})
	wrapped := fmt.Errorf("wrapper: %w", err)
	if _, ok := coreauth.ClaudeRouterHoldBody(wrapped); !ok {
		t.Fatalf("missing typed hold: %v", err)
	}
	h := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, m))
	for _, tc := range []string{"wrapped", "committed SSE", "committed whitespace", "spoofed upstream", "spoofed direct", "ordinary retry"} {
		t.Run(tc, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			msg := &interfaces.ErrorMessage{StatusCode: 503, Error: wrapped, Addon: http.Header{"X-Should-Retry": {"true"}, "Retry-After": {"97"}}}
			wantHeader, wantDelay, wantStatus := "false", "73", 503
			switch tc {
			case "committed SSE", "committed whitespace":
				prefix := " "
				if tc == "committed SSE" {
					prefix = ": keep-alive\n\n"
					c.Header("Content-Type", "text/event-stream")
				}
				_, _ = c.Writer.Write([]byte(prefix))
				c.Writer.Flush()
				wantHeader, wantDelay, wantStatus = "", "", 200
			case "spoofed upstream", "spoofed direct", "ordinary retry":
				msg.Error = errors.New(`{"error":{"code":"claude_router_hold","message":"cold request parked"}}`)
				wantHeader, wantDelay = "", "97"
				if tc == "ordinary retry" {
					wantHeader = "true"
				} else {
					msg.Addon.Set("X-Should-Retry", "false")
				}
				if tc == "spoofed direct" {
					msg.DirectResponse = true
					msg.Headers = msg.Addon
					msg.Body = []byte(msg.Error.Error())
				}
			}
			if tc == "committed SSE" {
				errs := make(chan *interfaces.ErrorMessage, 1)
				errs <- msg
				close(errs)
				h.forwardClaudeStream(c, c.Writer, func(error) {}, nil, errs)
				if !strings.Contains(w.Body.String(), "event: error\ndata: ") || !strings.Contains(w.Body.String(), "[router_hold=h1]") || !strings.Contains(w.Body.String(), "quota_admission_limited") {
					t.Fatal(w.Body.String())
				}
			} else {
				h.WriteErrorResponse(c, msg)
			}
			if tc == "wrapped" && !strings.Contains(w.Body.String(), `"router_hold":"h1","waits":[{"generation":7}]`) {
				t.Fatal(w.Body.String())
			}
			sent := w.Result().Header
			if w.Code != wantStatus || sent.Get("X-Should-Retry") != wantHeader || sent.Get("Retry-After") != wantDelay {
				t.Fatalf("status=%d headers=%v body=%s", w.Code, sent, w.Body.String())
			}
		})
	}
}
