package auth

import (
	"context"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// A temporary upstream failure on the only credential must not drop the model from the
// Codex catalog, while a rejected model or credential still must.
func TestCodexCatalogKeepsModelDuringTransientCooldown(t *testing.T) {
	previousCooldown := transientErrorCooldownSeconds.Load()
	transientErrorCooldownSeconds.Store(0)
	t.Cleanup(func() { transientErrorCooldownSeconds.Store(previousCooldown) })

	overloaded := &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "Our servers are currently overloaded. Please try again later."}
	unsupported := &Error{HTTPStatus: http.StatusBadRequest, Message: "requested model is not supported"}
	for _, tc := range []struct {
		name       string
		errs       []*Error // one credential, in order
		otherErr   *Error   // a second credential's failure
		wantListed bool
	}{
		{"503", []*Error{overloaded}, nil, true},
		{"504", []*Error{{HTTPStatus: http.StatusGatewayTimeout, Message: "<html></html>"}}, nil, true},
		{"408", []*Error{{HTTPStatus: http.StatusRequestTimeout, Message: "stream disconnected"}}, nil, true},
		{"capacity 429", []*Error{{Code: transientRateLimitErrorCode, HTTPStatus: http.StatusTooManyRequests, Message: "at capacity"}}, nil, true},
		{"401", []*Error{{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"}}, nil, false},
		{"404", []*Error{{HTTPStatus: http.StatusNotFound, Message: "model not found"}}, nil, false},
		{"unsupported", []*Error{unsupported}, nil, false},
		// The 503 replaces LastError, but the 12-hour block survives it.
		{"unsupported then 503", []*Error{unsupported, overloaded}, nil, false},
		{"503 with another credential rejected", []*Error{overloaded}, unsupported, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			model := "codex-catalog-model-" + tc.name
			reg := registry.GetGlobalRegistry()
			fail := func(authID string, errs ...*Error) {
				t.Helper()
				if _, err := m.Register(context.Background(), &Auth{ID: authID, Provider: "codex", Status: StatusActive}); err != nil {
					t.Fatal(err)
				}
				reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model, OwnedBy: "openai"}})
				t.Cleanup(func() { reg.UnregisterClient(authID) })
				for _, err := range errs {
					m.MarkResult(context.Background(), Result{AuthID: authID, Provider: "codex", Model: model, Error: err})
				}
				if !reg.IsModelSuspendedForClient(authID, model) {
					t.Fatal("expected the failure to start a cooldown")
				}
			}
			fail("codex-catalog-"+tc.name, tc.errs...)
			if tc.otherErr != nil {
				fail("codex-catalog-other-"+tc.name, tc.otherErr)
			}

			if count := reg.GetModelCount(model); count != 0 {
				t.Errorf("scheduler reported %d available clients during the cooldown", count)
			}
			if got := openAIListedModelSet(reg.GetAvailableModels("openai"))[model]; got != tc.wantListed {
				t.Errorf("Codex catalog lists the model = %v, want %v", got, tc.wantListed)
			}
		})
	}
}
