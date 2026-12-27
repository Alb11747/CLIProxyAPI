package executor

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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	claudehandler "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
)

const capacityFixtureModel = "claude-sonnet-4-6-capacity-fixture"
const capacityFixtureError = `{"type":"error","error":{"type":"overloaded_error","message":"upstream capacity"}}`

func serveCapacityFixture(t *testing.T, cfg *config.Config, upstream http.HandlerFunc) (*gin.Engine, *registry.ModelRegistry) {
	t.Helper()
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "claude", Attributes: map[string]string{"api_key": "fixture", "base_url": srv.URL}}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: capacityFixtureModel}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })

	m := cliproxyauth.NewManager(nil, nil, nil)
	m.SetConfig(cfg)
	m.SetRetryConfig(0, 0, 1)
	m.RegisterExecutor(NewClaudeExecutor(cfg))
	if _, err := m.Register(context.Background(), auth); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	h := claudehandler.NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, m))
	router := gin.New()
	router.GET("/v1/models", h.ClaudeModels)
	router.POST("/v1/messages", h.ClaudeMessages)
	return router, reg
}

func runCapacityFixtureRequest(router http.Handler, stream bool) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	body := fmt.Sprintf(`{"model":%q,"max_tokens":128,"stream":%t,"messages":[{"role":"user","content":"hello"}]}`, capacityFixtureModel, stream)
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	return rec
}

// This regression also compiles on the affected proxy release.
func TestClaudeNative529KeepsCatalogAndExactRetryAfter(t *testing.T) {
	var attempts atomic.Int32
	router, reg := serveCapacityFixture(t, &config.Config{}, func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(529)
		_, _ = fmt.Fprint(w, capacityFixtureError)
	})
	listed := func() bool {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		return strings.Contains(rec.Body.String(), capacityFixtureModel)
	}
	if !listed() {
		t.Fatal("fixture model absent before dispatch")
	}
	rec := runCapacityFixtureRequest(router, false)
	if rec.Code != 529 || rec.Header().Get("Retry-After") != "3" || gjson.Get(rec.Body.String(), "error.type").String() != "overloaded_error" {
		t.Errorf("HTTP %d, Retry-After %q, body %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body)
	}
	if !listed() {
		t.Error("model vanished from /v1/models during native overload")
	}
	if reg.GetModelCount(capacityFixtureModel) != 0 || attempts.Load() != 1 {
		t.Errorf("overloaded credential was not cooled or retried while disabled: count=%d, attempts=%d", reg.GetModelCount(capacityFixtureModel), attempts.Load())
	}
}

func TestClaudeNativeCapacityStreamBoundary(t *testing.T) {
	for _, tc := range []struct {
		name       string
		retryAfter string
		sseError   bool
		useful     bool
		nonStream  bool
		wantStatus int
		wantCalls  int32
	}{
		{"recover from HTTP overload", "1", false, false, false, 200, 2},
		{"recover from SSE preamble", "1", true, false, false, 200, 2},
		{"defer HTTP overload with SSE keepalives enabled", "301", false, false, false, 529, 1},
		{"defer HTTP overload with nonstream keepalives enabled", "301", false, false, true, 529, 1},
		{"defer SSE preamble overload", "301", true, false, false, 529, 1},
		{"forward overload after output", "1", true, true, false, 200, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			cfg := &config.Config{Claude: config.ClaudeConfig{WaitForModelCapacity: true}}
			cfg.NonStreamKeepAliveInterval = 1
			cfg.Streaming.KeepAliveSeconds = 1
			cfg.Streaming.SendKeepAliveBeforeFT = true
			start := make(chan time.Time, 2)
			router, _ := serveCapacityFixture(t, cfg, func(w http.ResponseWriter, r *http.Request) {
				start <- time.Now()
				if r.URL.Path != "/v1/messages" {
					t.Errorf("unexpected upstream path %q", r.URL.Path)
				}
				const messageStart = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_fixture\",\"content\":[],\"model\":\"" + capacityFixtureModel + "\"}}\n\n"
				const contentStart = "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"fixture output\"}}\n\n"
				if attempts.Add(1) == 1 {
					w.Header().Set("Retry-After", tc.retryAfter)
					if !tc.sseError {
						if tc.wantStatus == 529 {
							// Cross a downstream keepalive tick while upstream has sent no headers.
							<-time.After(1100 * time.Millisecond)
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(529)
						_, _ = fmt.Fprint(w, capacityFixtureError)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, messageStart, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
					if tc.useful {
						_, _ = fmt.Fprint(w, contentStart)
					}
					_, _ = fmt.Fprint(w, "event: error\ndata: ", capacityFixtureError, "\n\n")
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, messageStart, contentStart, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			})
			rec := runCapacityFixtureRequest(router, !tc.nonStream)
			if rec.Code != tc.wantStatus || attempts.Load() != tc.wantCalls {
				t.Fatalf("HTTP %d, attempts %d, body %s", rec.Code, attempts.Load(), rec.Body)
			}
			switch {
			case tc.wantStatus == 529:
				if rec.Header().Get("Retry-After") != tc.retryAfter || gjson.Get(rec.Body.String(), "error.type").String() != "overloaded_error" {
					t.Fatalf("handback Retry-After %q, body %s", rec.Header().Get("Retry-After"), rec.Body)
				}
			case tc.useful:
				if !strings.Contains(rec.Body.String(), "fixture output") || !strings.Contains(rec.Body.String(), "overloaded_error") {
					t.Fatalf("missing forwarded stream: %s", rec.Body)
				}
			default:
				a, b := <-start, <-start
				if b.Sub(a) < time.Second || strings.Count(rec.Body.String(), "event: message_start") != 1 ||
					strings.Contains(rec.Body.String(), "overloaded_error") || !strings.Contains(rec.Body.String(), "event: message_stop") {
					t.Fatalf("retry gap %s or incorrect stream: %s", b.Sub(a), rec.Body)
				}
			}
		})
	}
}
