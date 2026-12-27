package openai

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/tidwall/gjson"
)

func TestResponsesCodexPooledCooldownHTTP(t *testing.T) {
	for _, identity := range []struct {
		name, header, value string
		native              bool
	}{
		{"codex", "User-Agent", "codex_cli_rs/0.161.0", true},
		{"t3-originator", "Originator", "T3 Code", true},
		{"t3-agent", "User-Agent", "T3 Code/0.161.0 (Windows)", true},
		{"standard", "User-Agent", "openai-python/1.0", false},
	} {
		for _, passthrough := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/passthrough=%t", identity.name, passthrough), func(t *testing.T) {
				gin.SetMode(gin.TestMode)
				h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: passthrough}, nil))
				recorder := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(recorder)
				ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				ctx.Request.Header.Set(identity.header, identity.value)
				msg := &interfaces.ErrorMessage{
					StatusCode: http.StatusTooManyRequests,
					Error:      coreauth.NewModelCooldownError("gpt-6.1-sol", "", 20*time.Second),
					Addon: http.Header{
						"Retry-After":                            {"999"},
						"X-Codex-Primary-Reset-At":               {"9999999999"},
						"X-Codex-Secondary-Used-Percent":         {"100"},
						"X-Codex-Secondary-Reset-At":             {"9999999999"},
						"X-Codex-Active-Limit":                   {"bengalfox"},
						"X-Codex-Bengalfox-Primary-Used-Percent": {"100"},
						"X-Codex-Turn-State":                     {"turn-state"},
					},
				}
				h.WriteErrorResponse(ctx, msg)
				body := recorder.Body.Bytes()
				if recorder.Code != http.StatusTooManyRequests {
					t.Fatalf("status = %d, want 429", recorder.Code)
				}
				if !identity.native {
					if gjson.GetBytes(body, "error.code").String() != "model_cooldown" || gjson.GetBytes(body, "error.type").Exists() {
						t.Fatalf("standard client cooldown changed: %s", body)
					}
					return
				}
				if got := gjson.GetBytes(body, "error.type").String(); got != "usage_limit_reached" {
					t.Fatalf("Codex cannot classify quota error type %q: %s", got, body)
				}
				reset, err := strconv.ParseInt(recorder.Header().Get("X-Codex-Primary-Reset-At"), 10, 64)
				if err != nil || reset != gjson.GetBytes(body, "error.resets_at").Int() || reset <= time.Now().Unix() {
					t.Fatalf("native reset headers/body disagree: %v, %s", recorder.Header(), body)
				}
				if recorder.Header().Get("X-Codex-Primary-Used-Percent") != "100" || recorder.Header().Get("Retry-After") != "20" || len(recorder.Header().Values("Retry-After")) != 1 {
					t.Fatalf("incorrect native quota/retry headers: %v", recorder.Header())
				}
				for _, name := range []string{"X-Codex-Secondary-Used-Percent", "X-Codex-Secondary-Reset-At", "X-Codex-Active-Limit", "X-Codex-Bengalfox-Primary-Used-Percent"} {
					if recorder.Header().Get(name) != "" {
						t.Fatalf("last-account quota leaked through %s", name)
					}
				}
				if passthrough && recorder.Header().Get("X-Codex-Turn-State") != "turn-state" {
					t.Fatal("unrelated transport header was removed")
				}
				if msg.Addon.Get("X-Codex-Active-Limit") != "bengalfox" {
					t.Fatal("normalization mutated original error headers")
				}
			})
		}
	}
}

func TestCodexPooledCooldownPreservesWrappedCause(t *testing.T) {
	err := coreauth.NewModelCooldownError("gpt-6.1-sol", "codex", time.Minute)
	msg := sanitizeResponsesInitialErrorMessage(&interfaces.ErrorMessage{StatusCode: http.StatusTooManyRequests, Error: fmt.Errorf("wrapped: %w", err)})
	native := codexPooledCooldownMessage(msg)
	if native == msg || !errors.Is(native.Error, err) {
		t.Fatalf("lost wrapped pool cooldown: %v", native.Error)
	}
	upstream := &interfaces.ErrorMessage{StatusCode: http.StatusTooManyRequests, Error: errors.New(`{"error":{"code":"model_cooldown","type":"usage_limit_reached"}}`)}
	if codexPooledCooldownMessage(upstream) != upstream || shouldExposeResponsesUpstreamError(upstream) {
		t.Fatal("untrusted per-account error classified as an exhausted pool")
	}
}

func TestCodexPooledCooldownWebsocketDeliversReset(t *testing.T) {
	gin.SetMode(gin.TestMode)
	serverErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := responsesWebsocketUpgrader.Upgrade(w, r, nil)
		if err != nil {
			serverErr <- err
			return
		}
		defer func() { _ = conn.Close() }()
		h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil))
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = r
		errs := make(chan *interfaces.ErrorMessage, 1)
		errs <- &interfaces.ErrorMessage{StatusCode: http.StatusTooManyRequests, Error: coreauth.NewModelCooldownError("gpt-6.1-sol", "codex", time.Minute), Addon: http.Header{"X-Codex-Active-Limit": {"bengalfox"}}}
		_, _, _, _, err = h.forwardResponsesWebsocket(ctx, newResponsesWebsocketWriter(conn), func(...interface{}) {}, nil, errs, newInMemoryWebsocketTimelineLog(), "pool-reset")
		if errors.Is(err, websocket.ErrCloseSent) {
			err = nil
		}
		serverErr <- err
	}))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, payload, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(payload, "type").String() != "error" || gjson.GetBytes(payload, "status").Int() != 429 || gjson.GetBytes(payload, "error.type").String() != "usage_limit_reached" {
		t.Fatalf("exhausted pool was hidden or misclassified: %s", payload)
	}
	reset := gjson.GetBytes(payload, "error.resets_at").Int()
	if reset <= time.Now().Unix() || gjson.GetBytes(payload, "headers.X-Codex-Primary-Reset-At").String() != strconv.FormatInt(reset, 10) || gjson.GetBytes(payload, "headers.X-Codex-Primary-Used-Percent").String() != "100" || gjson.GetBytes(payload, "headers.X-Codex-Active-Limit").Exists() {
		t.Fatalf("missing or conflicting native reset metadata: %s", payload)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}
