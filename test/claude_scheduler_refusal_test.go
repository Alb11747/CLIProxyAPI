package test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	claudehandlers "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// refusalScheduler keeps every request on the first account and answers its refusals.
type refusalScheduler struct {
	retry        bool
	picks, asked atomic.Int32
}

func (s *refusalScheduler) PickAuth(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	s.picks.Add(1)
	for _, candidate := range req.Candidates {
		if strings.HasPrefix(candidate.ID, "refused-") {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: candidate.ID}, true, nil
		}
	}
	return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[0].ID}, true, nil
}

func (s *refusalScheduler) RetryRefusal(context.Context, pluginapi.SchedulerRefusalRequest) bool {
	s.asked.Add(1)
	return s.retry
}

// A refusal that the scheduler plugin answers with a retry reaches the client as a 503
// without Retry-After. It puts no cooldown on the account and picks no other one, so
// the client's own retry goes to the same account.
func TestClaudeSchedulerRefusalEndToEnd(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for name, tc := range map[string]struct {
		header http.Header
		stream bool
		retry  bool
	}{
		"non-streaming":      {retry: true},
		"streaming":          {stream: true, retry: true},
		"wait when out":      {header: http.Header{"X-T3-Wait-When-Out": {"1"}}, stream: true, retry: true},
		"native subagent":    {header: http.Header{"X-Claude-Code-Agent-Id": {"sub"}, "X-Claude-Code-Session-Id": {"main"}}, stream: true, retry: true},
		"refusal stands":     {stream: true},
		"refusal stands too": {},
	} {
		t.Run(name, func(t *testing.T) {
			suffix := strings.ReplaceAll(name, " ", "-")
			model := "claude-opus-5-" + suffix
			var refuse atomic.Bool
			refuse.Store(true)
			var refused, other atomic.Int32
			answer := func(w http.ResponseWriter) {
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"fine\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"fine"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
			}
			first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if !refuse.Load() {
					answer(w)
					return
				}
				refused.Add(1)
				reset := time.Now().Add(48 * time.Hour).Unix()
				w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
				w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "rejected")
				w.Header().Set("Anthropic-Ratelimit-Unified-7d-Reset", strconv.FormatInt(reset, 10))
				w.Header().Set("Retry-After", "172800")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit."}}`)
			}))
			defer first.Close()
			second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				other.Add(1)
				answer(w)
			}))
			defer second.Close()

			scheduler := &refusalScheduler{retry: tc.retry}
			manager := coreauth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(runtimeexecutor.NewClaudeExecutor(&config.Config{}))
			manager.SetPluginScheduler(scheduler)
			for id, url := range map[string]string{"refused-" + suffix: first.URL, "other-" + suffix: second.URL} {
				auth := &coreauth.Auth{ID: id, Provider: "claude", Status: coreauth.StatusActive, Attributes: map[string]string{"api_key": "key", "base_url": url}}
				if _, err := manager.Register(context.Background(), auth); err != nil {
					t.Fatal(err)
				}
				registry.GetGlobalRegistry().RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			}
			router := gin.New()
			router.POST("/v1/messages", claudehandlers.NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, manager)).ClaudeMessages)
			post := func() *httptest.ResponseRecorder {
				body := `{"model":"` + model + `","max_tokens":16,"stream":` + strconv.FormatBool(tc.stream) + `,"messages":[{"role":"user","content":"hi"}]}`
				req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
				req.Header = tc.header.Clone()
				if req.Header == nil {
					req.Header = http.Header{}
				}
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				return w
			}

			w := post()
			if scheduler.asked.Load() != 1 || refused.Load() != 1 {
				t.Fatalf("asked %d, refused %d, want 1 each; status %d body %s", scheduler.asked.Load(), refused.Load(), w.Code, w.Body)
			}
			auth, _ := manager.GetByID("refused-" + suffix)
			cooled := auth.Unavailable || !auth.NextRetryAfter.IsZero() || auth.Quota.Exceeded
			for _, state := range auth.ModelStates {
				cooled = cooled || state.Unavailable || state.Quota.Exceeded
			}
			if !tc.retry {
				if !cooled || (w.Code != http.StatusTooManyRequests && other.Load() == 0) {
					t.Fatalf("cooldown %t, status %d, want the refusal as before", cooled, w.Code)
				}
				return
			}
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "" || w.Header().Get("X-Should-Retry") == "false" {
				t.Fatalf("status %d headers %v body %s", w.Code, w.Header(), w.Body)
			}
			if cooled || scheduler.picks.Load() != 1 || other.Load() != 0 {
				t.Fatalf("cooldown %t, picks %d, requests to the other account %d", cooled, scheduler.picks.Load(), other.Load())
			}
			refuse.Store(false)
			if w = post(); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "fine") || other.Load() != 0 {
				t.Fatalf("retry: status %d, other account %d, body %s", w.Code, other.Load(), w.Body)
			}
		})
	}
}
