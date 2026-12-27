package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	ex "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type rotatingClaude struct {
	*ClaudeExecutor
	beforeSend func()
	client     *http.Client
}

func (*rotatingClaude) ShouldPrepareRequestAuth(*auth.Auth) bool { return false }

func (e *rotatingClaude) Execute(ctx context.Context, selected *auth.Auth, r ex.Request, _ ex.Options) (ex.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://provider.invalid/v1/messages", bytes.NewReader(r.Payload))
	if err != nil {
		return ex.Response{}, err
	}
	initial, _ := claudeCreds(selected)
	req.Header.Set("Authorization", "Bearer "+initial)
	// The executor has already built the complete request when the refresh commits.
	e.beforeSend()
	resp, err := doClaudeUpstreamRequest(e.client, req, selected, r.Payload, &config.Config{})
	if err != nil {
		return ex.Response{}, err
	}
	return ex.Response{}, resp.Body.Close()
}

type claudeWaitScheduler struct {
	id           string
	whileWaiting func()
}

func (s claudeWaitScheduler) PickAuth(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	s.whileWaiting()
	return pluginapi.SchedulerPickResponse{Handled: true, AuthID: s.id}, true, nil
}

func TestClaudeRefreshBeforeSend(t *testing.T) {
	for _, phase := range []string{"normal", "scheduler", "afterHeaders", "disabled", "replaced", "reregistered"} {
		t.Run(phase, func(t *testing.T) {
			const model = "claude-sonnet-4-6"
			id := t.Name()
			ctx := t.Context()
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { reg.UnregisterClient(id) })
			m := auth.NewManager(nil, nil, nil)
			m.SetRetryConfig(0, 0, 1)
			body := []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}]}`)
			original := bytes.Clone(body)
			calls, picks := 0, 0
			client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				wire, err := io.ReadAll(r.Body)
				if err != nil || !bytes.Equal(original, wire) {
					t.Error("wire body changed")
				}
				current, _ := m.GetByID(id)
				want, _ := claudeCreds(current)
				if r.Header.Get("Authorization") != "Bearer "+want {
					t.Error("wire credential is stale")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})}
			executor := &rotatingClaude{ClaudeExecutor: NewClaudeExecutor(&config.Config{}), client: client}
			m.RegisterExecutor(executor)
			a, err := m.Register(ctx, &auth.Auth{ID: id, Provider: "claude", Metadata: map[string]any{"access_token": "initial", "refresh_token": "synthetic"}})
			if err != nil {
				t.Fatal(err)
			}
			rotate := func() {
				next := a.Clone()
				next.Metadata["access_token"] = "rotated"
				updated, err := m.UpdateRefreshedAuth(ctx, a, next)
				if err != nil || updated == nil || updated.Metadata["access_token"] != "rotated" {
					t.Fatal("refresh did not commit")
				}
			}
			executor.beforeSend = func() {
				if phase == "afterHeaders" {
					rotate()
				}
			}
			m.SetPluginScheduler(claudeWaitScheduler{id, func() {
				picks++
				next := a.Clone()
				switch phase {
				case "scheduler":
					rotate()
				case "disabled":
					next.Disabled = true
					_, err = m.Update(ctx, next)
				case "replaced", "reregistered":
					next.Metadata["access_token"] = "other"
					next.Metadata["refresh_token"] = "different"
					if phase == "reregistered" {
						_, err = m.Register(ctx, next)
					} else {
						_, err = m.Update(ctx, next)
					}
				}
				if err != nil {
					t.Fatal(err)
				}
			}})
			_, err = m.Execute(ctx, []string{"claude"}, ex.Request{Model: model, Payload: body}, ex.Options{SourceFormat: translator.FormatClaude})
			blocked := phase == "disabled" || phase == "replaced" || phase == "reregistered"
			if picks != 1 || (blocked && (calls != 0 || err == nil)) || (!blocked && (calls != 1 || err != nil)) {
				t.Fatalf("error=%t calls=%d picks=%d", err != nil, calls, picks)
			}
		})
	}
}
