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
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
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
		compact  bool
		retries  int
	}{
		{"account retry", 1, false, false, false, 1},
		{"account fallback", 2, false, false, false, 1},
		{"stream", 1, true, false, false, 1},
		{"retry before completion", 1, false, true, false, 1},
		{"compaction retry", 1, false, false, true, 1},
		{"compaction fallback", 2, false, false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 && tc.first502 {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if tc.compact {
					// A completed refusal has usage but no text to seal as a summary.
					fmt.Fprint(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"Cannot summarize."}]}],"usage":{"input_tokens":14,"output_tokens":8,"total_tokens":22}}}`+"\n\n")
					return
				}
				// The terminal event lacks the response object the non-stream translator extracts.
				fmt.Fprint(w, "data: {\"type\":\"response.completed\"}\n\n")
			}))
			defer server.Close()

			const model = "gpt-5-codex-no-replay"
			manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
			// Scheduled Codex accounts remain eligible after a local transient 502.
			manager.SetPluginScheduler(codexReplayScheduler{})
			manager.SetRetryConfig(0, time.Second, 0)
			cfg := &config.Config{}
			if tc.compact {
				cfg.CodexKey = []config.CodexKey{{BaseURL: server.URL, Models: []config.CodexModel{{Name: model, IsCompat: true}}}}
			}
			manager.RegisterExecutor(NewCodexExecutor(cfg))
			for i := range tc.accounts {
				account := &cliproxyauth.Auth{
					ID:         fmt.Sprintf("codex-no-replay-%d", i),
					Provider:   "codex",
					Status:     cliproxyauth.StatusActive,
					Attributes: map[string]string{"base_url": server.URL},
					Metadata:   map[string]any{"request_retry": tc.retries},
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
				wantErr := helps.ApplyPatchUpstreamErrorMessage
				var capture *codexResponseModelUsageCapture
				if tc.compact {
					req.Payload = []byte(`{"model":"gpt-5-codex-no-replay","input":[{"type":"message","role":"user","content":"hello"},{"type":"compaction_trigger"}]}`)
					wantErr = "extract summary: no summary text found in upstream response"
					opts.Metadata = map[string]any{cliproxyexecutor.RequestedModelMetadataKey: t.Name()}
					capture = &codexResponseModelUsageCapture{alias: t.Name(), records: make(chan coreusage.Record, 4)}
					coreusage.RegisterNamedPlugin(t.Name(), capture)
					t.Cleanup(func() { coreusage.RegisterNamedPlugin(t.Name(), codexResponseModelNoopUsagePlugin{}) })
				}
				_, err := manager.Execute(t.Context(), []string{"codex"}, req, opts)
				var status interface{ StatusCode() int }
				if !errors.As(err, &status) || status.StatusCode() != http.StatusBadGateway || err.Error() != wantErr {
					t.Fatalf("expected 502 %q, got %v", wantErr, err)
				}
				if tc.compact {
					rec := capture.await(t)
					if !rec.Failed || rec.Detail.InputTokens != 14 || rec.Detail.OutputTokens != 8 || rec.Detail.TotalTokens != 22 {
						t.Errorf("unexpected compaction usage: failed=%t detail=%+v", rec.Failed, rec.Detail)
					}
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
