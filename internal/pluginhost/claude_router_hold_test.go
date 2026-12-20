package pluginhost

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestClaudeRouterHoldSchedulerToHTTP(t *testing.T) {
	const router = "quota-router-observe"
	const body = `{
  "type": "error",
  "error": { "type": "quota_admission_limited", "message": "cold request parked [router_hold=h1]" },
  "router_hold": "h1", "waits": [ { "generation": 7 } ]
}`
	for _, tc := range []struct {
		name, id, provider, code string
		status                   int
		want                     string
	}{
		{"marked", router, "claude", "claude_router_hold", 503, "false"},
		{"foreign", "unrelated", "claude", " claude_router_hold ", 503, ""},
		{"other provider", router, "codex", "claude_router_hold", 503, ""},
		{"unmarked", router, "claude", "auth_unavailable", 503, ""},
		{"overload", router, "claude", "claude_router_hold", 529, ""},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				const id, model = "cold-hold-auth", "cold-hold-model"
				host := newHostWithRecords(capabilityRecord{id: tc.id, plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
					Scheduler: schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
						return pluginapi.SchedulerPickResponse{Handled: true, Reject: true, RejectCode: tc.code, RejectHTTPStatus: tc.status, RejectReason: "cold request parked [router_hold=h1]", RejectBody: []byte(body)}, nil
					}),
				}}})
				manager := coreauth.NewManager(nil, nil, nil)
				cfg := &config.Config{}
				manager.SetConfig(cfg)
				manager.SetRetryConfig(0, 0, 0)
				manager.SetPluginScheduler(host)
				manager.RegisterExecutor(&endToEndSelectionTestExecutor{provider: tc.provider})
				if _, err := manager.Register(t.Context(), &coreauth.Auth{ID: id, Provider: tc.provider, Status: coreauth.StatusActive}); err != nil {
					t.Fatal(err)
				}
				reg := registry.GetGlobalRegistry()
				reg.RegisterClient(id, tc.provider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { reg.UnregisterClient(id) })
				handler := claude.NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
				r := gin.New()
				r.POST("/v1/messages", handler.ClaudeMessages)
				w := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(fmt.Sprintf(`{"model":"%s","stream":%t,"messages":[{"role":"user","content":"hi"}]}`, model, stream)))
				req.Header.Set("Content-Type", "application/json")
				r.ServeHTTP(w, req)
				if tc.want == "false" && w.Body.String() != body {
					t.Fatal(w.Body.String())
				}
				if w.Code != tc.status || w.Header().Get("Retry-After") != "" || w.Header().Get("X-Should-Retry") != tc.want {
					t.Fatalf("status=%d headers=%v body=%s", w.Code, w.Header(), w.Body.String())
				}
			})
		}
	}
}

func TestClaudeRouterHoldDoesNotTrustAdvisorOrImplicitStatus(t *testing.T) {
	for _, status := range []int{0, 600} {
		resp := pluginapi.SchedulerPickResponse{Handled: true, Reject: true, RejectCode: " claude_router_hold ", RejectHTTPStatus: status}
		if _, valid, _ := normalizeSessionBindingAdvisorResponse(resp, schedulerRequest("a")); valid {
			t.Fatal("advisor rejection accepted")
		}
		h := newHostWithRecords(capabilityRecord{id: "quota-router-observe", plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
			Scheduler: schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
				return resp, nil
			}),
		}}})
		got, handled, err := h.PickAuth(t.Context(), schedulerRequest("a"))
		if err != nil || !handled || !got.Reject || got.RejectCode != "auth_unavailable" {
			t.Fatalf("invalid status accepted: %+v %v", got, err)
		}
	}
}
