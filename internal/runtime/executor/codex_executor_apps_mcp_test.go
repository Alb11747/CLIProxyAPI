package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexappsmcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexfunding"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// The Codex Apps MCP gateway must never follow a redirect: no request may
// reach the redirect target, whether cross-origin or same-origin.
func TestCodexHttpRequestRedirectsDisabledSendsNothingToTarget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		location string
	}{
		{"307 cross-origin", http.StatusTemporaryRedirect, "https://attacker.example/collect"},
		{"308 cross-origin", http.StatusPermanentRedirect, "https://attacker.example/collect"},
		{"307 same-origin", http.StatusTemporaryRedirect, "https://chatgpt.com/backend-api/other"},
		{"308 same-origin", http.StatusPermanentRedirect, "https://chatgpt.com/backend-api/other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, disabled := range []bool{true, false} {
				auth := codexSearchDualPartitionAuth()
				auth.EnsureIndex()
				manager := cliproxyauth.NewManager(nil, nil, nil)
				manager.RegisterExecutor(NewCodexExecutor(&config.Config{}))
				var origin, target int
				var originAuthorization string
				ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == codexAppsMCPUpstreamPath {
						origin++
						originAuthorization = req.Header.Get("Authorization")
						return &http.Response{
							StatusCode: tc.status,
							Header:     http.Header{"Location": {tc.location}},
							Body:       io.NopCloser(strings.NewReader("")),
							Request:    req,
						}, nil
					}
					target++
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
				}))
				if disabled {
					ctx = cliproxyexecutor.WithRedirectsDisabled(ctx)
				}
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://chatgpt.com"+codexAppsMCPUpstreamPath, strings.NewReader(`{}`))
				if err != nil {
					t.Fatal(err)
				}
				resp, err := manager.HttpRequest(ctx, auth, req)
				if err != nil {
					t.Fatalf("HttpRequest: %v", err)
				}
				_ = resp.Body.Close()
				if origin != 1 {
					t.Fatalf("origin requests = %d, want 1", origin)
				}
				if disabled {
					if target != 0 {
						t.Fatalf("redirect target requests = %d, want 0", target)
					}
					if resp.StatusCode != tc.status {
						t.Fatalf("status = %d, want unfollowed %d", resp.StatusCode, tc.status)
					}
				} else if target != 1 {
					// Control: without the marker the shared client follows it,
					// which proves the disabled case is what stopped the request.
					t.Fatalf("control redirect target requests = %d, want 1", target)
				}
				// Codex Apps uses the original OAuth partition, not SIWC.
				if want := "Bearer " + auth.Metadata["access_token"].(string); originAuthorization != want {
					t.Fatalf("Authorization did not use the original OAuth token")
				}
			}
		})
	}
}

func TestGatewayFundingGuard(t *testing.T) {
	t.Setenv("CLIPROXY_CODEX_FUNDING_REQUIRED", "1")
	auth := codexSearchDualPartitionAuth()
	auth.EnsureIndex()
	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(NewCodexExecutor(&config.Config{}))
	gateway := codexappsmcp.ManagerUpstream{Manager: func() *cliproxyauth.Manager { return manager }}
	sent := 0
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		sent++
		return &http.Response{StatusCode: 307, Header: http.Header{"Location": {"/other"}}, Body: http.NoBody, Request: req}, nil
	}))
	for _, tc := range []struct {
		method, url       string
		viaGateway, allow bool
	}{
		{"POST", codexappsmcp.UpstreamURL, true, true},
		{"DELETE", codexappsmcp.UpstreamURL, true, true},
		{"POST", codexappsmcp.UpstreamURL, false, false},
		{"POST", codexappsmcp.UpstreamURL + "?other", true, false},
		{"POST", "https://chatgpt.com/backend-api/codex/responses", true, false},
		{"POST", "https://example.org" + codexAppsMCPUpstreamPath, true, false},
		{"PUT", codexappsmcp.UpstreamURL, true, false},
	} {
		req, err := http.NewRequestWithContext(ctx, tc.method, tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		do := manager.HttpRequest
		if tc.viaGateway {
			do = gateway.Do
		}
		resp, err := do(cliproxyexecutor.WithRedirectsDisabled(ctx), auth, req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if tc.allow {
			if err != nil || resp.StatusCode != 307 {
				t.Fatal("gateway request blocked or redirected")
			}
		} else if err != codexfunding.ErrDenied {
			t.Fatal("unexpected funding exception")
		}
	}
	if sent != 2 {
		t.Fatalf("sent %d requests", sent)
	}
}
