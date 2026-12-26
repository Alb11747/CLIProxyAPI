package codexappsmcp

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	keyA  = "client-key-a"
	keyB  = "client-key-b"
	authA = "codex-a.json"
	authB = "codex-b.json"
)

// fakeUpstream stands in for the auth manager and chatgpt.com. Credentials
// are synthetic; no live token is used.
type fakeUpstream struct {
	mu       sync.Mutex
	auths    map[string]*cliproxyauth.Auth
	requests []recorded
	// reply builds the response for one upstream request.
	reply func(r recorded) *http.Response
}

type recorded struct {
	method  string
	url     string
	authID  string
	headers http.Header
	body    string
}

func (f *fakeUpstream) Lookup(id string) (*cliproxyauth.Auth, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.auths[id]
	return a, ok
}

func (f *fakeUpstream) Do(_ context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	var body string
	if req.Body != nil {
		raw, _ := io.ReadAll(req.Body)
		body = string(raw)
	}
	r := recorded{method: req.Method, url: req.URL.String(), authID: auth.ID, headers: req.Header.Clone(), body: body}
	f.mu.Lock()
	f.requests = append(f.requests, r)
	reply := f.reply
	f.mu.Unlock()
	return reply(r), nil
}

func (f *fakeUpstream) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if ojson.Get(r.body, "method").String() == method {
			n++
		}
	}
	return n
}

func (f *fakeUpstream) last() recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)-1]
}

func codexAuth(id, account string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       id,
		Provider: "codex",
		Metadata: map[string]any{"type": "codex", "access_token": accessToken("user-"+account, account), "account_id": account},
	}
}

// accessToken builds an unsigned token with the account claims of a ChatGPT sign-in.
func accessToken(user, account string) string {
	claims := `{"https://api.openai.com/auth":{"chatgpt_account_id":"` + account + `","chatgpt_account_user_id":"` + user + "__" + account + `"}}`
	return "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".synthetic"
}

func jsonResponse(status int, body string, headers ...string) *http.Response {
	h := http.Header{"Content-Type": {"application/json"}}
	for i := 0; i+1 < len(headers); i += 2 {
		h.Set(headers[i], headers[i+1])
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

const toolsResult = `{"tools":[
 {"name":"gmail_search","annotations":{"readOnlyHint":true},"inputSchema":{"type":"object"}},
 {"name":"gmail_send","annotations":{"readOnlyHint":false},"inputSchema":{"type":"object"}},
 {"name":"drive_read","annotations":{"readOnlyHint":true},"inputSchema":{"type":"object"}},
 {"name":"calendar_create","inputSchema":{"type":"object"}}]}`

// defaultReply echoes a plausible Codex Apps server.
func defaultReply(r recorded) *http.Response {
	if r.method == http.MethodDelete {
		return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}
	}
	id := ojson.Get(r.body, "id").Raw
	switch ojson.Get(r.body, "method").String() {
	case "initialize":
		return jsonResponse(200, `{"jsonrpc":"2.0","id":`+id+`,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{"listChanged":true},"resources":{},"prompts":{}},"serverInfo":{"name":"codex_apps","version":"1"}}}`, "Mcp-Session-Id", "upstream-session-1")
	case "tools/list":
		return jsonResponse(200, `{"jsonrpc":"2.0","id":`+id+`,"result":`+toolsResult+`}`)
	case "tools/call":
		return jsonResponse(200, `{"jsonrpc":"2.0","id":`+id+`,"result":{"content":[{"type":"text","text":"ok"}]}}`)
	case "ping":
		return jsonResponse(200, `{"jsonrpc":"2.0","id":`+id+`,"result":{}}`)
	default:
		return &http.Response{StatusCode: http.StatusAccepted, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}
	}
}

type harness struct {
	t      *testing.T
	h      *Handler
	up     *fakeUpstream
	engine *gin.Engine
	cfg    config.CodexAppsMCPConfig
	cfgMu  sync.Mutex
	now    time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	hs := &harness{t: t, now: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)}
	hs.up = &fakeUpstream{
		auths: map[string]*cliproxyauth.Auth{authA: codexAuth(authA, "acct-a"), authB: codexAuth(authB, "acct-b")},
		reply: defaultReply,
	}
	hs.cfg = config.CodexAppsMCPConfig{
		Enabled: true,
		Bindings: []config.CodexAppsMCPBinding{
			{CallerSHA256: CallerHash(keyA), AuthID: authA, AccountUserID: "user-acct-a__acct-a", AllowedTools: []string{"gmail_search", "gmail_send", "calendar_create"}},
			{CallerSHA256: CallerHash(keyB), AuthID: authB, AccountUserID: "user-acct-b__acct-b", AllowedTools: []string{"drive_read"}},
		},
	}
	hs.h = New(func() config.CodexAppsMCPConfig {
		hs.cfgMu.Lock()
		defer hs.cfgMu.Unlock()
		return hs.cfg
	}, hs.up)
	hs.h.now = func() time.Time { return hs.now }
	hs.engine = gin.New()
	group := hs.engine.Group("/backend-api/codex")
	// Stand-in for AuthMiddleware: the key in X-Test-Key becomes the principal.
	group.Use(func(c *gin.Context) {
		if key := c.GetHeader("X-Test-Key"); key != "" {
			c.Set("userApiKey", key)
		}
	})
	hs.h.Register(group)
	return hs
}

func (hs *harness) do(method, key, session, body string, extra ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/backend-api/codex/apps/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("X-Test-Key", key)
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		req.Header.Set(extra[i], extra[i+1])
	}
	w := httptest.NewRecorder()
	hs.engine.ServeHTTP(w, req)
	return w
}

const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{"elicitation":{},"sampling":{},"roots":{}},"clientInfo":{"name":"claude-code","version":"9"}}}`

func (hs *harness) initialize(key string) string {
	hs.t.Helper()
	w := hs.do(http.MethodPost, key, "", initBody)
	if w.Code != 200 {
		hs.t.Fatalf("initialize status = %d body=%s", w.Code, w.Body.String())
	}
	sid := w.Header().Get("Mcp-Session-Id")
	if sid == "" || sid == "upstream-session-1" {
		hs.t.Fatalf("session id = %q, want proxy-owned id", sid)
	}
	return sid
}

func (hs *harness) listTools(key, sid string) *httptest.ResponseRecorder {
	return hs.do(http.MethodPost, key, sid, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
}

func call(name string) string {
	return `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"` + name + `","arguments":{"q":"x"}}}`
}

func rpcErrorCode(body string) int64 { return ojson.Get(body, "error.code").Int() }

func TestDisabledAndCallerAuth(t *testing.T) {
	hs := newHarness(t)
	if w := hs.do(http.MethodPost, "", "", initBody); w.Code != http.StatusUnauthorized {
		t.Fatalf("no principal status = %d, want 401", w.Code)
	}
	if w := hs.do(http.MethodPost, "unbound-key", "", initBody); w.Code != http.StatusForbidden {
		t.Fatalf("unbound status = %d, want 403", w.Code)
	}
	hs.cfg.Enabled = false
	if w := hs.do(http.MethodPost, keyA, "", initBody); w.Code != http.StatusNotFound {
		t.Fatalf("disabled status = %d, want 404", w.Code)
	}
	if len(hs.up.requests) != 0 {
		t.Fatalf("upstream requests = %d, want 0", len(hs.up.requests))
	}
}

func TestMalformedAndDuplicateBindingsFailClosed(t *testing.T) {
	hs := newHarness(t)
	hs.cfg.Bindings = append(hs.cfg.Bindings, config.CodexAppsMCPBinding{CallerSHA256: CallerHash(keyA), AuthID: authB})
	if w := hs.do(http.MethodPost, keyA, "", initBody); w.Code != http.StatusForbidden {
		t.Fatalf("duplicate binding status = %d, want 403", w.Code)
	}
	hs.cfg.Bindings = []config.CodexAppsMCPBinding{{CallerSHA256: "not-a-hash", AuthID: authA}, {CallerSHA256: CallerHash(keyA)}}
	if w := hs.do(http.MethodPost, keyA, "", initBody); w.Code != http.StatusForbidden {
		t.Fatalf("malformed binding status = %d, want 403", w.Code)
	}
}

func TestInitializeRewritesAndBindsIdentity(t *testing.T) {
	hs := newHarness(t)
	// Pin and account headers must not move the caller to another identity.
	w := hs.do(http.MethodPost, keyA, "", initBody, "X-T3-Account", "b@example.com", "Chatgpt-Account-Id", "acct-b", "Mcp-Session-Id", "attacker-chosen")
	if w.Code != 200 {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	sent := hs.up.last()
	if sent.authID != authA || sent.headers.Get("Chatgpt-Account-Id") != "acct-a" {
		t.Fatalf("upstream identity = %s/%s, want %s/acct-a", sent.authID, sent.headers.Get("Chatgpt-Account-Id"), authA)
	}
	if got := sent.headers.Get("Authorization"); got != "" {
		t.Fatalf("caller Authorization forwarded: %q", got)
	}
	if sent.headers.Get("Mcp-Session-Id") != "" || sent.headers.Get("X-T3-Account") != "" {
		t.Fatal("caller session or pin header forwarded on initialize")
	}
	if sent.url != UpstreamURL || sent.headers.Get("X-OpenAI-Product-Sku") != "codex" {
		t.Fatalf("upstream url/sku = %s/%s", sent.url, sent.headers.Get("X-OpenAI-Product-Sku"))
	}
	if caps := ojson.Get(sent.body, "params.capabilities").Raw; caps != "{}" {
		t.Fatalf("forwarded capabilities = %s, want {}", caps)
	}
	if name := ojson.Get(sent.body, "params.clientInfo.name").String(); name != "cliproxyapi-codex-apps-mcp" {
		t.Fatalf("forwarded clientInfo.name = %q", name)
	}
	body := w.Body.String()
	if ojson.Get(body, "result.capabilities.resources").Exists() || ojson.Get(body, "result.capabilities.prompts").Exists() {
		t.Fatalf("initialize result advertised non-tool capabilities: %s", body)
	}
	if !ojson.Get(body, "result.capabilities.tools").Exists() {
		t.Fatalf("initialize result lost tools capability: %s", body)
	}
	if sid := w.Header().Get("Mcp-Session-Id"); sid == "" || sid == "attacker-chosen" || sid == "upstream-session-1" {
		t.Fatalf("session id = %q, want new proxy-owned id", sid)
	}
}

func TestToolPolicy(t *testing.T) {
	hs := newHarness(t)
	sid := hs.initialize(keyA)

	w := hs.listTools(keyA, sid)
	if w.Code != 200 {
		t.Fatalf("tools/list status = %d", w.Code)
	}
	var names []string
	for _, tool := range ojson.Get(w.Body.String(), "result.tools").Array() {
		names = append(names, tool.Get("name").String())
	}
	if strings.Join(names, ",") != "gmail_search" {
		t.Fatalf("listed tools = %v, want [gmail_search]", names)
	}
	if sent := hs.up.last(); sent.headers.Get("Mcp-Session-Id") != "upstream-session-1" {
		t.Fatalf("upstream session id = %q", sent.headers.Get("Mcp-Session-Id"))
	}

	if w := hs.do(http.MethodPost, keyA, sid, call("gmail_search")); w.Code != 200 || ojson.Get(w.Body.String(), "result.content.0.text").String() != "ok" {
		t.Fatalf("allowed read-only call = %d %s", w.Code, w.Body.String())
	}
	for _, name := range []string{"gmail_send", "calendar_create", "drive_read", "unknown"} {
		before := hs.up.count("tools/call")
		w := hs.do(http.MethodPost, keyA, sid, call(name))
		if rpcErrorCode(w.Body.String()) != -32602 {
			t.Fatalf("call %s = %s, want refusal", name, w.Body.String())
		}
		if hs.up.count("tools/call") != before {
			t.Fatalf("refused call %s was forwarded", name)
		}
	}
	// Removing the tool from the live binding revokes it immediately.
	hs.cfg.Bindings[0].AllowedTools = []string{"gmail_send"}
	if w := hs.do(http.MethodPost, keyA, sid, call("gmail_search")); rpcErrorCode(w.Body.String()) != -32602 {
		t.Fatalf("call after binding change = %s, want refusal", w.Body.String())
	}
}

func TestToolsListPagination(t *testing.T) {
	hs := newHarness(t)
	hs.cfg.Bindings[0].AllowedTools = []string{"gmail_search", "drive_read"}
	hs.up.reply = func(r recorded) *http.Response {
		id := ojson.Get(r.body, "id").Raw
		if ojson.Get(r.body, "method").String() != "tools/list" {
			return defaultReply(r)
		}
		if ojson.Get(r.body, "params.cursor").String() == "p2" {
			return jsonResponse(200, `{"jsonrpc":"2.0","id":`+id+`,"result":{"tools":[{"name":"drive_read","annotations":{"readOnlyHint":true}}]}}`)
		}
		return jsonResponse(200, `{"jsonrpc":"2.0","id":`+id+`,"result":{"tools":[{"name":"gmail_search","annotations":{"readOnlyHint":true}}],"nextCursor":"p2"}}`)
	}
	sid := hs.initialize(keyA)
	if w := hs.listTools(keyA, sid); ojson.Get(w.Body.String(), "result.nextCursor").String() != "p2" {
		t.Fatalf("page 1 = %s", w.Body.String())
	}
	hs.do(http.MethodPost, keyA, sid, `{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{"cursor":"p2"}}`)
	for _, name := range []string{"gmail_search", "drive_read"} {
		if w := hs.do(http.MethodPost, keyA, sid, call(name)); w.Code != 200 || ojson.Get(w.Body.String(), "error").Exists() {
			t.Fatalf("call %s after paging = %s", name, w.Body.String())
		}
	}
}

func TestSessionIsolationAndRevocation(t *testing.T) {
	hs := newHarness(t)
	sidA := hs.initialize(keyA)
	hs.listTools(keyA, sidA)

	// Caller B cannot use caller A's session.
	if w := hs.listTools(keyB, sidA); w.Code != http.StatusNotFound {
		t.Fatalf("cross-caller status = %d, want 404", w.Code)
	}
	if w := hs.do(http.MethodPost, keyA, "", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("missing session status = %d, want 400", w.Code)
	}
	// Disabling the bound auth ends access and the session; no other auth is used.
	hs.up.auths[authA].Disabled = true
	before := len(hs.up.requests)
	if w := hs.listTools(keyA, sidA); w.Code != http.StatusForbidden {
		t.Fatalf("disabled auth status = %d, want 403", w.Code)
	}
	if len(hs.up.requests) != before {
		t.Fatal("request forwarded with a disabled auth")
	}
	hs.up.auths[authA].Disabled = false
	if w := hs.listTools(keyA, sidA); w.Code != http.StatusNotFound {
		t.Fatalf("session after revocation status = %d, want 404", w.Code)
	}
	// Moving the binding to another auth ends existing sessions.
	sidA = hs.initialize(keyA)
	hs.cfg.Bindings[0].AuthID = authB
	if w := hs.listTools(keyA, sidA); w.Code != http.StatusNotFound {
		t.Fatalf("rebound session status = %d, want 404", w.Code)
	}
	// API-key Codex credentials are never usable.
	hs.cfg.Bindings[0].AuthID = authA
	hs.up.auths[authA].Attributes = map[string]string{"api_key": "sk-synthetic"}
	if w := hs.do(http.MethodPost, keyA, "", initBody); w.Code != http.StatusForbidden {
		t.Fatalf("api-key auth status = %d, want 403", w.Code)
	}
}

func TestMethodAndMessageRestrictions(t *testing.T) {
	hs := newHarness(t)
	sid := hs.initialize(keyA)
	before := len(hs.up.requests)
	for _, tc := range []struct {
		name, body string
		status     int
		code       int64
	}{
		{"resources", `{"jsonrpc":"2.0","id":5,"method":"resources/list"}`, 200, -32601},
		{"prompts", `{"jsonrpc":"2.0","id":5,"method":"prompts/get","params":{"name":"x"}}`, 200, -32601},
		{"batch", `[{"jsonrpc":"2.0","id":5,"method":"ping"}]`, 400, -32600},
		{"duplicate method", `{"jsonrpc":"2.0","id":5,"method":"ping","method":"resources/read"}`, 400, -32600},
		{"case-variant duplicate", `{"jsonrpc":"2.0","id":5,"method":"ping","Method":"resources/read"}`, 400, -32600},
		{"duplicate tool name", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"gmail_search","name":"gmail_send"}}`, 400, -32600},
		{"unknown member", `{"jsonrpc":"2.0","id":5,"method":"ping","extra":1}`, 400, -32600},
		{"unknown param", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"gmail_search","task":{}}}`, 400, -32600},
		{"client response", `{"jsonrpc":"2.0","id":5,"result":{}}`, 400, -32600},
		{"notification with id", `{"jsonrpc":"2.0","id":5,"method":"notifications/initialized"}`, 400, -32600},
		{"request without id", `{"jsonrpc":"2.0","method":"ping"}`, 400, -32600},
	} {
		w := hs.do(http.MethodPost, keyA, sid, tc.body)
		if w.Code != tc.status || rpcErrorCode(w.Body.String()) != tc.code {
			t.Errorf("%s: status=%d body=%s", tc.name, w.Code, w.Body.String())
		}
	}
	if w := hs.do(http.MethodPost, keyA, sid, `{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`); w.Code != 400 {
		t.Errorf("unlisted notification status = %d, want 400", w.Code)
	}
	if w := hs.do(http.MethodGet, keyA, sid, ""); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET status = %d, want 405", w.Code)
	}
	if len(hs.up.requests) != before {
		t.Fatalf("rejected messages forwarded: %d", len(hs.up.requests)-before)
	}
	if w := hs.do(http.MethodPost, keyA, sid, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); w.Code != http.StatusAccepted || w.Body.Len() != 0 {
		t.Fatalf("notification status = %d body=%q, want empty 202", w.Code, w.Body.String())
	}
}

func TestSSEResponseIsFilteredToJSON(t *testing.T) {
	hs := newHarness(t)
	sid := hs.initialize(keyA)
	hs.up.reply = func(r recorded) *http.Response {
		id := ojson.Get(r.body, "id").Raw
		sse := "id: 1\nretry: 10\ndata: {\"jsonrpc\":\"2.0\",\"id\":99,\"method\":\"elicitation/create\",\"params\":{}}\n\n" +
			"data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n" +
			"data: {\"jsonrpc\":\"2.0\",\"id\":" + id + ",\n" +
			"data: \"result\":" + strings.ReplaceAll(toolsResult, "\n", "") + "}\n\n"
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}
	}
	w := hs.listTools(keyA, sid)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status=%d type=%s", w.Code, w.Header().Get("Content-Type"))
	}
	body := w.Body.String()
	if strings.Contains(body, "elicitation") || strings.Contains(body, "gmail_send") || !strings.Contains(body, "gmail_search") {
		t.Fatalf("SSE not filtered: %s", body)
	}
}

func TestUpstreamStatusHandling(t *testing.T) {
	hs := newHarness(t)
	sid := hs.initialize(keyA)
	hs.up.reply = func(recorded) *http.Response {
		return jsonResponse(http.StatusTemporaryRedirect, "", "Location", "https://attacker.example/")
	}
	w := hs.listTools(keyA, sid)
	if w.Code != http.StatusBadGateway || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), "attacker") {
		t.Fatalf("redirect: status=%d location=%q body=%s", w.Code, w.Header().Get("Location"), w.Body.String())
	}
	hs.up.reply = func(recorded) *http.Response { return jsonResponse(http.StatusNotFound, `{}`) }
	if w := hs.listTools(keyA, sid); w.Code != http.StatusNotFound {
		t.Fatalf("upstream 404 status = %d", w.Code)
	}
	hs.up.reply = defaultReply
	if w := hs.listTools(keyA, sid); w.Code != http.StatusNotFound {
		t.Fatalf("session after upstream 404 status = %d, want 404", w.Code)
	}
	for _, status := range []int{401, 403} {
		hs.up.reply = defaultReply
		sid = hs.initialize(keyA)
		hs.up.reply = func(recorded) *http.Response { return jsonResponse(status, `{"detail":"secret-ish"}`) }
		w := hs.listTools(keyA, sid)
		if w.Code != 502 || !strings.Contains(w.Body.String(), "Codex sign-in") || strings.Contains(w.Body.String(), "secret-ish") {
			t.Fatalf("incorrect mapping for %d", status)
		}
		if hs.listTools(keyA, sid).Code != 404 {
			t.Fatal("session survived upstream rejection")
		}
	}
}

func TestMissingUpstreamSessionID(t *testing.T) {
	hs := newHarness(t)
	hs.up.reply = func(r recorded) *http.Response {
		resp := defaultReply(r)
		resp.Header.Del("Mcp-Session-Id")
		return resp
	}
	sid := hs.initialize(keyA)
	if w := hs.listTools(keyA, sid); w.Code != 200 {
		t.Fatalf("tools/list status = %d", w.Code)
	}
	if got := hs.up.last().headers.Get("Mcp-Session-Id"); got != "" {
		t.Fatalf("upstream session header = %q, want none", got)
	}
}

func TestSessionExpiryCapAndDelete(t *testing.T) {
	hs := newHarness(t)
	sid := hs.initialize(keyA)
	hs.now = hs.now.Add(sessionIdleTTL + time.Second)
	if w := hs.listTools(keyA, sid); w.Code != http.StatusNotFound {
		t.Fatalf("expired session status = %d, want 404", w.Code)
	}
	var sids []string
	for i := 0; i < maxSessionsPerCaller+1; i++ {
		hs.now = hs.now.Add(time.Second)
		sids = append(sids, hs.initialize(keyA))
	}
	if w := hs.listTools(keyA, sids[0]); w.Code != http.StatusNotFound {
		t.Fatalf("oldest session over cap status = %d, want 404", w.Code)
	}
	last := sids[len(sids)-1]
	if w := hs.do(http.MethodDelete, keyB, last, ""); w.Code != http.StatusNotFound {
		t.Fatalf("cross-caller delete status = %d, want 404", w.Code)
	}
	if w := hs.do(http.MethodDelete, keyA, last, ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d", w.Code)
	}
	if sent := hs.up.last(); sent.method != http.MethodDelete || sent.headers.Get("Mcp-Session-Id") != "upstream-session-1" {
		t.Fatalf("upstream delete = %s %s", sent.method, sent.headers.Get("Mcp-Session-Id"))
	}
	if w := hs.listTools(keyA, last); w.Code != http.StatusNotFound {
		t.Fatalf("deleted session status = %d, want 404", w.Code)
	}
}

// TestSSEStreamLeftOpenReturnsAfterMatch keeps the upstream stream open after
// the matching response and checks that the gateway answers and closes it.
func TestSSEStreamLeftOpenReturnsAfterMatch(t *testing.T) {
	hs := newHarness(t)
	sid := hs.initialize(keyA)
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	hs.up.reply = func(r recorded) *http.Response {
		id := ojson.Get(r.body, "id").Raw
		go func() {
			_, _ = io.WriteString(pw, "data: {\"jsonrpc\":\"2.0\",\"id\":"+id+",\"result\":"+strings.ReplaceAll(toolsResult, "\n", "")+"}\n\n")
			// The writer then idles without closing, like a live stream.
		}()
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: pr}
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- hs.listTools(keyA, sid) }()
	select {
	case w := <-done:
		if w.Code != 200 || !strings.Contains(w.Body.String(), "gmail_search") {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("gateway waited for the open SSE stream to end")
	}
	// The gateway closed the body, so further upstream writes fail.
	if _, err := io.WriteString(pw, "data: {}\n\n"); err == nil {
		t.Fatal("upstream body still open after the matching response")
	}
}

func TestSSEOversizedStreamFailsClosed(t *testing.T) {
	hs := newHarness(t)
	sid := hs.initialize(keyA)
	hs.up.reply = func(r recorded) *http.Response {
		noise := strings.Repeat("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n", maxResponseBytes/50+10)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(noise))}
	}
	if w := hs.listTools(keyA, sid); w.Code != http.StatusBadGateway {
		t.Fatalf("oversized SSE status = %d, want 502", w.Code)
	}
}

func TestMalformedDuplicateBindingDenies(t *testing.T) {
	hs := newHarness(t)
	hs.cfg.Bindings = append(hs.cfg.Bindings, config.CodexAppsMCPBinding{CallerSHA256: CallerHash(keyA), AuthID: " "})
	if w := hs.do(http.MethodPost, keyA, "", initBody); w.Code != http.StatusForbidden {
		t.Fatalf("valid plus malformed duplicate status = %d, want 403", w.Code)
	}
	if len(hs.up.requests) != 0 {
		t.Fatalf("upstream requests = %d, want 0", len(hs.up.requests))
	}
}

func TestEmptyCursorReplacesAndListErrorKeepsTools(t *testing.T) {
	hs := newHarness(t)
	hs.cfg.Bindings[0].AllowedTools = []string{"gmail_search", "drive_read"}
	sid := hs.initialize(keyA)
	hs.listTools(keyA, sid) // verifies gmail_search and drive_read

	// An upstream error must not clear the verified set.
	hs.up.reply = func(r recorded) *http.Response {
		if ojson.Get(r.body, "method").String() == "tools/list" {
			return jsonResponse(200, `{"jsonrpc":"2.0","id":`+ojson.Get(r.body, "id").Raw+`,"error":{"code":-32000,"message":"busy"}}`)
		}
		return defaultReply(r)
	}
	hs.listTools(keyA, sid)
	if w := hs.do(http.MethodPost, keyA, sid, call("drive_read")); ojson.Get(w.Body.String(), "error").Exists() {
		t.Fatalf("tool lost after tools/list error: %s", w.Body.String())
	}

	// A first page sent with cursor "" replaces the set; drive_read lost readOnlyHint.
	hs.up.reply = func(r recorded) *http.Response {
		if ojson.Get(r.body, "method").String() == "tools/list" {
			if ojson.Get(r.body, "params.cursor").Exists() {
				t.Errorf("empty cursor forwarded: %s", r.body)
			}
			return jsonResponse(200, `{"jsonrpc":"2.0","id":`+ojson.Get(r.body, "id").Raw+`,"result":{"tools":[{"name":"gmail_search","annotations":{"readOnlyHint":true}},{"name":"drive_read"}]}}`)
		}
		return defaultReply(r)
	}
	hs.do(http.MethodPost, keyA, sid, `{"jsonrpc":"2.0","id":5,"method":"tools/list","params":{"cursor":""}}`)
	if w := hs.do(http.MethodPost, keyA, sid, call("drive_read")); rpcErrorCode(w.Body.String()) != -32602 {
		t.Fatalf("stale tool survived first-page replace: %s", w.Body.String())
	}
}

func TestCallRecovery(t *testing.T) {
	hs := newHarness(t)
	sid := hs.initialize(keyA)
	for range 2 {
		if w := hs.do(http.MethodPost, keyA, sid, call("gmail_search")); w.Code != 200 || !ojson.Get(w.Body.String(), "result").Exists() {
			t.Fatal("cold call failed")
		}
		hs.do(http.MethodDelete, keyA, sid, "")
		if w := hs.do(http.MethodPost, keyA, sid, call("gmail_search")); w.Code != 404 {
			t.Fatal("ended session must reinitialize")
		}
		sid = hs.initialize(keyA)
	}
	if hs.up.count("tools/list") != 1 || hs.up.count("tools/call") != 2 {
		t.Fatal("expected one shared listing")
	}
	hs.cfg.Bindings[0].AuthID, hs.cfg.Bindings[0].AccountUserID = authB, hs.cfg.Bindings[1].AccountUserID
	hs.cfg.Bindings[1].AllowedTools = []string{"gmail_search"}
	hs.up.reply = func(r recorded) *http.Response {
		if ojson.Get(r.body, "method").String() == "tools/list" {
			return jsonResponse(200, `{"jsonrpc":"2.0","id":`+ojson.Get(r.body, "id").Raw+`,"result":{"tools":[]}}`)
		}
		return defaultReply(r)
	}
	for _, key := range []string{keyA, keyB} {
		sid = hs.initialize(key)
		if w := hs.do(http.MethodPost, key, sid, call("gmail_search")); rpcErrorCode(w.Body.String()) != -32602 {
			t.Fatal("unverified call accepted")
		}
	}
	if hs.up.count("tools/list") != 3 || hs.up.count("tools/call") != 2 {
		t.Fatal("listing crossed caller or account")
	}
}

func TestSharedCallerLRU(t *testing.T) {
	hs := newHarness(t)
	first := hs.initialize(keyA)
	hs.now = hs.now.Add(time.Second)
	second := hs.initialize(keyA)
	for range 62 {
		hs.now = hs.now.Add(time.Second)
		hs.initialize(keyA)
	}
	hs.now = hs.now.Add(time.Second)
	if hs.listTools(keyA, first).Code != 200 {
		t.Fatal("evicted before 64 sessions")
	}
	hs.initialize(keyA)
	if hs.listTools(keyA, second).Code != 404 || hs.listTools(keyA, first).Code != 200 {
		t.Fatal("wrong session evicted")
	}
}

type revokeReader struct {
	io.Reader
	revoke func()
}

func (r revokeReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		r.revoke()
	}
	return n, err
}

func TestRevocationDuringUpload(t *testing.T) {
	hs := newHarness(t)
	sid := hs.initialize(keyA)
	hs.listTools(keyA, sid)
	req := httptest.NewRequest(http.MethodPost, "/backend-api/codex/apps/mcp", revokeReader{strings.NewReader(call("gmail_search")), func() { hs.cfg.Bindings[0].AllowedTools = nil }})
	req.Header.Set("X-Test-Key", keyA)
	req.Header.Set(sessionHeader, sid)
	w := httptest.NewRecorder()
	hs.engine.ServeHTTP(w, req)
	if rpcErrorCode(w.Body.String()) != -32602 || hs.up.count("tools/call") != 0 {
		t.Fatal("revocation missed during upload")
	}
}

func TestListingMaximumAge(t *testing.T) {
	hs := newHarness(t)
	sid := hs.initialize(keyA)
	hs.listTools(keyA, sid)
	hs.now = hs.now.Add(29 * time.Minute)
	hs.do(http.MethodPost, keyA, sid, call("gmail_search"))
	hs.up.reply = func(r recorded) *http.Response {
		if ojson.Get(r.body, "method").String() == "tools/list" {
			return jsonResponse(200, `{"jsonrpc":"2.0","id":`+ojson.Get(r.body, "id").Raw+`,"result":{"tools":[{"name":"gmail_search","annotations":{"readOnlyHint":false}}]}}`)
		}
		return defaultReply(r)
	}
	hs.now = hs.now.Add(time.Minute)
	if w := hs.do(http.MethodPost, keyA, sid, call("gmail_search")); rpcErrorCode(w.Body.String()) != -32602 || hs.up.count("tools/list") != 2 || hs.up.count("tools/call") != 1 {
		t.Fatal("stale read permission survived")
	}
}

// Another account's sign-in under the same file name must not be reachable,
// neither by a running session nor by a new one. The client reinitializes on
// its own, so ending the session alone would not be enough.
func TestOtherAccountUnderSameAuthID(t *testing.T) {
	other := codexAuth(authA, "acct-b")
	sameWorkspace := codexAuth(authA, "acct-a")
	sameWorkspace.Metadata["access_token"] = accessToken("user-other", "acct-a")
	mixed := codexAuth(authA, "acct-a")
	mixed.Metadata["account_id"] = "acct-b"
	opaque := codexAuth(authA, "acct-a")
	opaque.Metadata["access_token"] = "opaque"
	for name, replaced := range map[string]*cliproxyauth.Auth{
		"other account": other, "other user in the same workspace": sameWorkspace,
		"account header differs from token": mixed, "token without claims": opaque,
	} {
		t.Run(name, func(t *testing.T) {
			hs := newHarness(t)
			sid := hs.initialize(keyA)
			hs.listTools(keyA, sid)
			hs.up.auths[authA] = replaced
			before := len(hs.up.requests)
			if w := hs.do(http.MethodPost, keyA, sid, call("gmail_search")); w.Code != http.StatusForbidden {
				t.Fatalf("running session status = %d, want 403", w.Code)
			}
			if w := hs.do(http.MethodPost, keyA, "", initBody); w.Code != http.StatusForbidden {
				t.Fatalf("new session status = %d, want 403", w.Code)
			}
			if len(hs.up.requests) != before {
				t.Fatal("request sent with another account's credential")
			}
			// The ended session stays ended when the bound account is back.
			hs.up.auths[authA] = codexAuth(authA, "acct-a")
			if w := hs.listTools(keyA, sid); w.Code != http.StatusNotFound {
				t.Fatalf("old session status = %d, want 404", w.Code)
			}
		})
	}
}

// Attributes that the executor sends in place of the checked token or account
// are refused; other custom headers are fine.
func TestCredentialOverridesRefused(t *testing.T) {
	for attr, want := range map[string]int{
		"api_key": http.StatusForbidden, "header:authorization": http.StatusForbidden,
		"header: ChatGPT-Account-ID ": http.StatusForbidden, "header:X-Other": http.StatusOK,
	} {
		t.Run(attr, func(t *testing.T) {
			hs := newHarness(t)
			auth := hs.up.auths[authA]
			auth.Attributes = map[string]string{cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindOAuth, attr: "synthetic"}
			if auth.AuthKind() != cliproxyauth.AuthKindOAuth {
				t.Fatal("credential must count as OAuth for this test")
			}
			if w := hs.do(http.MethodPost, keyA, "", initBody); w.Code != want {
				t.Fatalf("status = %d, want %d", w.Code, want)
			}
		})
	}
}

func TestTokenRefreshKeepsSession(t *testing.T) {
	hs := newHarness(t)
	sid := hs.initialize(keyA)
	refreshed := codexAuth(authA, "acct-a")
	refreshed.Metadata["access_token"] = refreshed.Metadata["access_token"].(string) + "-new"
	hs.up.auths[authA] = refreshed
	if w := hs.do(http.MethodPost, keyA, sid, call("gmail_search")); w.Code != 200 || !ojson.Get(w.Body.String(), "result").Exists() {
		t.Fatalf("status after refresh = %d %s", w.Code, w.Body.String())
	}
}

// The automatic listing before a call can take a while, so the credential is
// looked up again after it.
func TestCredentialChangeDuringDiscovery(t *testing.T) {
	disabled := codexAuth(authA, "acct-a")
	disabled.Disabled = true
	for name, replaced := range map[string]*cliproxyauth.Auth{"other account": codexAuth(authA, "acct-b"), "disabled": disabled} {
		t.Run(name, func(t *testing.T) {
			hs := newHarness(t)
			sid := hs.initialize(keyA)
			hs.up.reply = func(r recorded) *http.Response {
				if ojson.Get(r.body, "method").String() == "tools/list" {
					hs.up.mu.Lock()
					hs.up.auths[authA] = replaced
					hs.up.mu.Unlock()
				}
				return defaultReply(r)
			}
			if w := hs.do(http.MethodPost, keyA, sid, call("gmail_search")); w.Code != http.StatusForbidden || hs.up.count("tools/call") != 0 {
				t.Fatalf("status = %d, calls = %d", w.Code, hs.up.count("tools/call"))
			}
		})
	}
}

// Rebinding to another account in the same file must not reuse the old
// account's upstream session or listing.
func TestRebindToOtherAccountInSameFile(t *testing.T) {
	hs := newHarness(t)
	sid := hs.initialize(keyA)
	hs.listTools(keyA, sid)
	hs.up.auths[authA] = codexAuth(authA, "acct-b")
	hs.cfg.Bindings[0].AccountUserID = "user-acct-b__acct-b"
	if w := hs.listTools(keyA, sid); w.Code != http.StatusNotFound {
		t.Fatalf("old session status = %d, want 404", w.Code)
	}
	sid = hs.initialize(keyA)
	hs.do(http.MethodPost, keyA, sid, call("gmail_search"))
	if hs.up.count("tools/list") != 2 {
		t.Fatal("listing crossed accounts")
	}
	hs.cfg.Bindings[0].AccountUserID = ""
	if w := hs.do(http.MethodPost, keyA, "", initBody); w.Code != http.StatusForbidden {
		t.Fatalf("binding without account status = %d, want 403", w.Code)
	}
}
