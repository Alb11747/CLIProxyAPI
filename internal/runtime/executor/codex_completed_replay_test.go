package executor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/codex/openai/responses"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type codexReplayScheduler struct{}

func (codexReplayScheduler) PickAuth(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	if len(req.Candidates) == 0 {
		return pluginapi.SchedulerPickResponse{}, false, nil
	}
	return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[0].ID}, true, nil
}

func TestCodexCompletedTranslationNoReplay(t *testing.T) {
	for _, tc := range []struct {
		name     string
		accounts int
		stream   bool
		first502 bool
	}{
		{"account retry", 1, false, false},
		{"account fallback", 2, false, false},
		{"stream", 1, true, false},
		{"retry before completion", 1, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 && tc.first502 {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				// The terminal event lacks the response object the non-stream translator extracts.
				fmt.Fprint(w, "data: {\"type\":\"response.completed\"}\n\n")
			}))
			defer server.Close()

			const model = "gpt-5-codex-no-replay"
			manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
			// Scheduled Codex accounts remain eligible after a local transient 502.
			manager.SetPluginScheduler(codexReplayScheduler{})
			manager.SetRetryConfig(0, time.Second, 0)
			manager.RegisterExecutor(NewCodexExecutor(&config.Config{}))
			for i := range tc.accounts {
				account := &cliproxyauth.Auth{
					ID:         fmt.Sprintf("codex-no-replay-%d", i),
					Provider:   "codex",
					Status:     cliproxyauth.StatusActive,
					Attributes: map[string]string{"base_url": server.URL},
					Metadata:   map[string]any{"request_retry": 1},
				}
				if _, err := manager.Register(cliproxyauth.WithSkipPersist(t.Context()), account); err != nil {
					t.Fatal(err)
				}
				registry.GetGlobalRegistry().RegisterClient(account.ID, account.Provider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(account.ID) })
			}

			req := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"model":"gpt-5-codex-no-replay","input":"hello"}`)}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Stream: tc.stream}
			if tc.stream {
				result, err := manager.ExecuteStream(t.Context(), []string{"codex"}, req, opts)
				if err != nil {
					t.Fatal(err)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Error(chunk.Err)
					}
				}
			} else {
				_, err := manager.Execute(t.Context(), []string{"codex"}, req, opts)
				var status interface{ StatusCode() int }
				if !errors.As(err, &status) || status.StatusCode() != http.StatusBadGateway || err.Error() != helps.ApplyPatchUpstreamErrorMessage {
					t.Errorf("expected unchanged translation 502, got %v", err)
				}
			}
			want := int32(1)
			if tc.first502 {
				want++
			}
			if got := requests.Load(); got != want {
				t.Errorf("upstream requests = %d, want %d", got, want)
			}
		})
	}
}
