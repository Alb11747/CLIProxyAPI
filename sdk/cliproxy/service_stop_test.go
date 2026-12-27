package cliproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// The manager subscribes to its parent when it starts a refresh loop, and
// unsubscribes when StopAutoRefresh cancels it.
type refreshSubscriptionContext struct {
	context.Context
	done   chan struct{}
	starts atomic.Int32
	stops  atomic.Int32
}

func (c *refreshSubscriptionContext) Done() <-chan struct{} { return c.done }
func (c *refreshSubscriptionContext) AfterFunc(func()) func() bool {
	c.starts.Add(1)
	return func() bool { c.stops.Add(1); return true }
}

func TestServiceStandbyPromotesAutoRefreshOnce(t *testing.T) {
	t.Setenv("CLIPROXY_STANDBY", "1")
	cfg := &config.Config{AuthDir: t.TempDir()}
	cfg.RemoteManagement.SecretKey = "configured-key"
	svc, err := NewBuilder().WithConfig(cfg).WithConfigPath(filepath.Join(t.TempDir(), "config.yaml")).Build()
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Shutdown(context.Background())
	parent := &refreshSubscriptionContext{Context: context.Background(), done: make(chan struct{})}
	svc.initializeAutoRefresh(parent)
	svc.applyWatcherConfigUpdate(cfg)
	if n := parent.starts.Load(); n != 0 {
		t.Fatalf("standby started %d refresh loops", n)
	}
	svc.server = api.NewServer(cfg, svc.coreManager, nil, "", api.WithLocalManagementPassword("test-password"), api.WithStandbyPromotion(svc.promoteStandby))
	for _, route := range []string{"/v0/management/standby/promote", "/v8/management/server/standby/promote"} {
		for _, authorized := range []bool{false, true, true} {
			startsBefore := parent.starts.Load()
			req := httptest.NewRequest(http.MethodPost, route, nil)
			req.RemoteAddr = "127.0.0.1:1234"
			want := http.StatusUnauthorized
			if authorized {
				req.Header.Set("Authorization", "Bearer test-password")
				want = http.StatusOK
			}
			resp := httptest.NewRecorder()
			svc.server.Handler().ServeHTTP(resp, req)
			if resp.Code != want {
				t.Fatalf("promote status = %d, want %d: %s", resp.Code, want, resp.Body.String())
			}
			if !authorized && parent.starts.Load() != startsBefore {
				t.Fatal("unauthorized promotion started auto-refresh")
			}
		}
	}
	svc.applyWatcherConfigUpdate(cfg)
	if n := parent.starts.Load(); n != 1 {
		t.Fatalf("promotion and reload started %d refresh loops, want 1", n)
	}
	if err := svc.stopRefreshAndWatchers(); err != nil {
		t.Fatal(err)
	}
	svc.promoteStandby()
	if parent.stops.Load() != 1 || parent.starts.Load() != 1 {
		t.Fatal("promotion restarted refresh after drain")
	}
}

func TestServiceDrainStopsRefreshAndWatchersBeforeWaiting(t *testing.T) {
	t.Setenv("CLIPROXY_STANDBY", "0")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Host: "127.0.0.1", Port: port, AuthDir: t.TempDir()}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	selector := &trackingStoppableSelector{}
	watcherStopped := make(chan struct{})
	ready := make(chan struct{})
	release := make(chan struct{})
	svc, err := NewBuilder().WithConfig(cfg).WithConfigPath(path).
		WithCoreAuthManager(coreauth.NewManager(nil, selector, nil)).
		WithServerOptions(api.WithRouterConfigurator(func(engine *gin.Engine, _ *handlers.BaseAPIHandler, _ *config.Config) {
			engine.GET("/drain-stream", func(c *gin.Context) {
				c.String(http.StatusOK, "first")
				c.Writer.Flush()
				<-release
				_, _ = io.WriteString(c.Writer, "last")
			})
		})).WithWatcherFactory(func(_, _ string, _ func(*config.Config)) (*WatcherWrapper, error) {
		var watcherCtx context.Context
		return &WatcherWrapper{
			start: func(ctx context.Context) error { watcherCtx = ctx; close(ready); return nil },
			stop: func() error {
				if !selector.stopped {
					t.Error("auto-refresh not stopped before watcher shutdown")
				}
				if watcherCtx.Err() == nil {
					t.Error("watcher context not canceled")
				}
				close(watcherStopped)
				return nil
			},
		}, nil
	}).Build()
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- svc.Run(runCtx) }()
	<-ready
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/drain-stream", port))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	first := make([]byte, 5)
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatal(err)
	}
	svc.RequestDrain()
	<-watcherStopped
	select {
	case err := <-done:
		t.Fatalf("service exited before stream completed: %v", err)
	default:
	}
	close(release)
	tail, err := io.ReadAll(resp.Body)
	if err != nil || string(tail) != "last" {
		t.Fatalf("stream tail = %q, %v", tail, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestServiceShutdown_ViolentShutdownImmediatelyClosesServer(t *testing.T) {
	ln, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("failed to listen: %v", errListen)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if errClose := ln.Close(); errClose != nil {
		t.Fatalf("failed to close listener: %v", errClose)
	}

	cfg := &config.Config{
		Host: "127.0.0.1",
		Port: port,
	}

	server := api.NewServer(cfg, nil, nil, "")
	go func() {
		_ = server.Start()
	}()

	// Wait briefly for server to bind.
	var conn net.Conn
	var errDial error
	for i := 0; i < 20; i++ {
		conn, errDial = net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if errDial == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if errDial != nil {
		t.Fatalf("server failed to start listening: %v", errDial)
	}
	defer func() {
		if conn != nil {
			if errCloseConn := conn.Close(); errCloseConn != nil {
				t.Logf("connection close error: %v", errCloseConn)
			}
		}
	}()

	service := &Service{
		server: server,
		cfg:    cfg,
	}

	stopStart := time.Now()
	errShutdown := service.Shutdown(context.Background())
	stopDuration := time.Since(stopStart)

	if stopDuration >= time.Second {
		t.Fatalf("service.Shutdown took %v, want immediate violent shutdown (<1s)", stopDuration)
	}
	if errShutdown != nil {
		t.Fatalf("service.Shutdown error = %v, want nil", errShutdown)
	}

	// Verify server port is closed.
	conn2, errDial2 := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if errDial2 == nil {
		_ = conn2.Close()
		t.Fatal("expected server to be closed, but dial succeeded")
	}
}

func TestServiceRun_ShutdownContextFreshAtExit(t *testing.T) {
	ln, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("failed to listen: %v", errListen)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if errClose := ln.Close(); errClose != nil {
		t.Fatalf("failed to close listener: %v", errClose)
	}

	authDir := t.TempDir()
	cfg := &config.Config{
		Host:    "127.0.0.1",
		Port:    port,
		AuthDir: authDir,
	}

	cfgPath := filepath.Join(authDir, "config.yaml")
	if errWrite := os.WriteFile(cfgPath, []byte("{}"), 0o644); errWrite != nil {
		t.Fatalf("failed to write dummy config: %v", errWrite)
	}

	service, errBuild := NewBuilder().
		WithConfig(cfg).
		WithConfigPath(cfgPath).
		Build()
	if errBuild != nil {
		t.Fatalf("failed to build service: %v", errBuild)
	}

	runCtx, cancel := context.WithCancel(context.Background())

	runDone := make(chan error, 1)
	go func() {
		runDone <- service.Run(runCtx)
	}()

	// Wait for server to accept connections.
	var conn net.Conn
	var errDial error
	for i := 0; i < 50; i++ {
		conn, errDial = net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if errDial == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if errDial != nil {
		cancel()
		t.Fatalf("failed to dial service server: %v", errDial)
	}
	if errCloseConn := conn.Close(); errCloseConn != nil {
		t.Logf("connection close error: %v", errCloseConn)
	}

	// Trigger stop.
	stopStart := time.Now()
	cancel()

	select {
	case errRun := <-runDone:
		stopDuration := time.Since(stopStart)
		if stopDuration >= 5*time.Second {
			t.Fatalf("service.Run stop took %v, want fast shutdown", stopDuration)
		}
		if errRun != nil && !errors.Is(errRun, context.Canceled) {
			t.Fatalf("unexpected service.Run error: %v", errRun)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for service.Run to exit")
	}

	// Verify server port is closed.
	connClosed, errDialClosed := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if errDialClosed == nil {
		_ = connClosed.Close()
		t.Fatal("expected server to be closed after Run exit, but dial succeeded")
	}
}
