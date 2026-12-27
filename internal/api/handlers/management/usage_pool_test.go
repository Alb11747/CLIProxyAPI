package management

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const plainUsage = "https://api.anthropic.com/api/oauth/usage"
const savedUsage = plainUsage + "?cedar_ember=1&skip_spend=1"
const codexUsage = "https://chatgpt.com/backend-api/wham/usage"

func TestUsageReadingAPICall(t *testing.T) {
	var calls atomic.Int32
	var limited atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if limited.Load() {
			w.WriteHeader(429)
			return
		}
		io.WriteString(w, `{"five_hour":{"utilization":17,"resets_at":"2027-01-01T00:00:00Z"},"seven_day":{"utilization":100,"resets_at":"2027-01-02T00:00:00Z"}}`)
	}))
	defer server.Close()
	orig := http.DefaultTransport
	defer func() { http.DefaultTransport = orig }()
	http.DefaultTransport = &http.Transport{DisableKeepAlives: true, DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}}
	manager := coreauth.NewManager(nil, nil, nil)
	a, err := manager.Register(t.Context(), &coreauth.Auth{ID: "fixture", Provider: "claude", Metadata: map[string]any{"access_token": "fixture-one"}})
	if err != nil {
		t.Fatal(err)
	}
	index := a.EnsureIndex()
	h := &Handler{authManager: manager}
	now := time.Now().UTC()
	h.usageChecks.nowFunc = func() time.Time { return now }
	req := apiCallRequest{AuthIndexSnake: &index, Method: "GET", URL: plainUsage, Header: map[string]string{"Authorization": "Bearer $TOKEN$"}}
	call := func(v8 bool, want int32) apiCallResponse {
		t.Helper()
		raw, _ := json.Marshal(req)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set(ConfigV8ContextKey, v8)
		c.Request = httptest.NewRequest("POST", "/", bytes.NewReader(raw))
		h.APICall(c)
		var out apiCallResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || calls.Load() != want {
			t.Fatalf("status %d calls %d want %d", w.Code, calls.Load(), want)
		}
		return out
	}
	// When supplied, exercise the complete APICall -> worker -> shared
	// library path against the same synthetic provider as the ordinary test.
	if path := os.Getenv("QUOTA_ROUTER_TEST_SO"); path != "" {
		dir := t.TempDir()
		arch := filepath.Join(dir, runtime.GOOS, runtime.GOARCH)
		if err := os.MkdirAll(arch, 0700); err != nil {
			t.Fatal(err)
		}
		so, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(arch, "router.so"), so, 0700); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.ParseConfigBytes([]byte("plugins:\n  enabled: true\n  dir: " + dir + "\n  configs:\n    router:\n      enabled: true\n      state_dir: " + dir + "\n      queue_capacity: 2048\n      pending_capacity: 128\n"))
		if err != nil {
			t.Fatal(err)
		}
		host := pluginhost.New()
		defer host.ShutdownAll()
		host.ApplyConfig(t.Context(), cfg)
		if !host.PluginRegistered("router") {
			t.Fatal("router registration failed")
		}
		h.SetPluginHost(host)
		call(false, 1)
		file := filepath.Join(dir, "quota-history", now.Format("2006-01-02")+".jsonl")
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		for {
			data, _ := os.ReadFile(file)
			if bytes.Contains(data, []byte(`"u":17`)) && bytes.Contains(data, []byte(`"s":"poll"`)) {
				break
			}
			select {
			case <-deadline.C:
				t.Fatal("original Claude utilization missing from history")
			case <-time.After(10 * time.Millisecond):
			}
		}
		h.SetPluginHost(nil)
	}
	first := call(false, 1)
	if first.TakenAt != nil || first.FromPool != nil || strings.Contains(first.Body, `"utilization":17`) {
		t.Fatal("legacy response changed")
	}
	call(true, 1)
	age := int64(300000)
	req.MaxAge = &age
	req.Header["X-Client"] = "other"
	hit := call(true, 1)
	if hit.FromPool == nil || !*hit.FromPool || !hit.TakenAt.Equal(now) || hit.Body != first.Body {
		t.Fatal("missing normalized pooled answer")
	}
	wantDrops := uint64(1)
	if os.Getenv("QUOTA_ROUTER_TEST_SO") != "" {
		wantDrops = 0
	}
	if h.readings.dropped.Load() != wantDrops {
		t.Fatal("stored answers were delivered")
	}
	now = now.Add(time.Second)
	req.TakenAfter = hit.TakenAt
	fresh := call(false, 2)
	if *fresh.FromPool || !fresh.TakenAt.Equal(now) {
		t.Fatal("strict after")
	}
	req.TakenAfter = nil
	req.URL = savedUsage
	if !strings.Contains(call(true, 3).Body, `"utilization":17`) {
		t.Fatal("saved-reset answer changed")
	}
	req.URL = plainUsage
	call(false, 3)
	req.URL = savedUsage
	req.MaxAge = nil
	call(true, 4)
	call(false, 5)
	req.URL = plainUsage
	req.MaxAge = &age
	now = now.Add(6 * time.Minute)
	limited.Store(true)
	if call(true, 6).StatusCode != 429 {
		t.Fatal("expected refusal")
	}
	limited.Store(false)
	age = 3600000
	call(true, 6)
	req.Method = "POST"
	call(false, 7)
	req.Method = "GET"
	call(true, 8)
	a.Metadata["access_token"] = "fixture-two"
	if _, err := manager.Update(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	call(true, 9)
	now = now.Add(2 * time.Hour)
	age = 7200000
	call(false, 10)
}

func TestUsageReadingOwnership(t *testing.T) {
	a := &coreauth.Auth{ID: "fixture", Provider: "codex", Metadata: map[string]any{"account_id": "workspace"}}
	req, _ := http.NewRequest("GET", codexUsage, nil)
	req.Header.Set("Authorization", "Bearer fixture")
	for _, workspace := range []string{"", "other", "workspace"} {
		req.Header.Set("Chatgpt-Account-Id", workspace)
		if _, ok := usageIdentity(req, a, true, "fixture"); ok != (workspace == "workspace") {
			t.Fatal(workspace)
		}
	}
	if _, ok := usageIdentity(req, a, false, "fixture"); ok {
		t.Fatal("literal authorization")
	}
	req.Host = "elsewhere.invalid"
	if _, ok := usageIdentity(req, a, true, "fixture"); ok {
		t.Fatal("host override")
	}
}

func TestUsageReadingIndependentLoads(t *testing.T) {
	var pool usagePool
	now := time.Now()
	k := usageKey{id: "fixture", address: plainUsage}
	age := int64(60000)
	req := apiCallRequest{MaxAge: &age}
	one, _ := pool.begin(k, req, true, now)
	two, hit := pool.begin(k, req, true, now.Add(time.Second))
	if hit.FromPool != nil {
		t.Fatal("joined pending read")
	}
	pool.save(k, two, now.Add(time.Second), apiCallResponse{Body: "second"})
	pool.save(k, one, now, apiCallResponse{Body: "first"})
	if _, got := pool.begin(k, req, true, now.Add(time.Minute)); got.Body != "second" {
		t.Fatal("older response replaced newer one")
	}
}

func TestUsageReadingMutationInvalidatesRunningReads(t *testing.T) {
	var pool usagePool
	k := usageKey{id: "fixture", address: plainUsage}
	now := time.Now()
	age := int64(60000)
	req := apiCallRequest{MaxAge: &age}
	slot, _ := pool.begin(k, req, true, now)
	pool.invalidate(k.id)
	next, _ := pool.begin(k, req, true, now)
	pool.save(k, slot, now, apiCallResponse{StatusCode: 200})
	if _, hit := pool.begin(k, req, true, now); hit.FromPool != nil {
		t.Fatal("late pre-claim read survived")
	}
	pool.save(k, next, now, apiCallResponse{StatusCode: 200, Body: strings.Repeat("x", usageCheckResponseLimit+1)})
	if _, hit := pool.begin(k, req, true, now); hit.FromPool != nil {
		t.Fatal("oversize response retained")
	}
}
