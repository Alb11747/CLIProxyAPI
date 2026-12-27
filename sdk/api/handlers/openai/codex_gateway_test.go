package openai

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type gatewayRejectScheduler struct{ calls atomic.Int32 }

func (s *gatewayRejectScheduler) PickAuth(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	s.calls.Add(1)
	blocks, _ := req.Options.Metadata[pluginapi.CodexCooldownsKey].(map[string]any)
	entry, _ := blocks["gateway-http"].(map[string]any)
	if len(req.Candidates) != 0 || entry["model"] != req.Model || entry["reason"] != "host_cooldown" {
		return pluginapi.SchedulerPickResponse{}, true, fmt.Errorf("missing host cooldown")
	}
	return pluginapi.SchedulerPickResponse{Handled: true, Reject: true, RejectHTTPStatus: 503, RejectCode: "affinity_account_unavailable", RejectReason: "host cooldown", RejectRetryAfterSeconds: 90}, true, nil
}

// The paired router computes the remaining delay. This fixture fixes its reply
// at 90 seconds to detect header stripping or conversion on either HTTP path.
func TestCodexGatewayResponsesRetryAfter(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			const id, model = "gateway-http", "gpt-5-codex"
			m := coreauth.NewManager(nil, nil, nil)
			m.RegisterExecutor(&sseContinuityCodexExecutor{})
			s := &gatewayRejectScheduler{}
			m.SetPluginScheduler(s)
			registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			if _, err := m.Register(t.Context(), &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive}); err != nil {
				t.Fatal(err)
			}
			delay := 90 * time.Second
			m.MarkResult(t.Context(), coreauth.Result{Provider: "codex", AuthID: id, Model: model, Error: &coreauth.Error{HTTPStatus: 504, Message: "gateway timeout"}, RetryAfter: &delay})
			h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, m))
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":"%s","stream":%t,"input":"hi"}`, model, stream)))
			h.Responses(c)
			if w.Code != 503 || w.Header().Get("Retry-After") != "90" || s.calls.Load() != 1 {
				t.Fatalf("HTTP %d headers=%v picks=%d body=%s", w.Code, w.Header(), s.calls.Load(), w.Body.String())
			}
		})
	}
}
