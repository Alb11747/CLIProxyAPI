package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestSubscriptionRecoveryKeepsIndependentCooldowns(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			ctx := WithSkipPersist(internallogging.WithResponseHeadersHolder(context.Background()))
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			store := &recordingCooldownStateStore{}
			manager.SetCooldownStateStore(store)
			authID := "subscription-recovery-" + provider
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(authID, provider, []*registry.ModelInfo{{ID: "main", Type: provider}, {ID: "other", Type: provider}})
			t.Cleanup(func() { reg.UnregisterClient(authID) })
			if _, errRegister := manager.Register(ctx, &Auth{ID: authID, Provider: provider}); errRegister != nil {
				t.Fatal(errRegister)
			}

			retry := 2 * time.Hour
			manager.MarkResult(ctx, Result{AuthID: authID, Provider: provider, Model: "other",
				Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "unrelated request rate limit"}, RetryAfter: &retry})
			out := Result{AuthID: authID, Provider: provider, Model: "main", CredentialScope: true, RetryAfter: &retry}
			recovered := map[string]bool{"plan": true}
			if provider == "codex" {
				out.Error = &Error{HTTPStatus: http.StatusTooManyRequests, Message: `{"error":{"type":"usage_limit_reached"}}`}
			} else {
				out.Error = &Error{HTTPStatus: http.StatusTooManyRequests, Code: "rate_limit_error"}
				internallogging.SetResponseHeaders(ctx, http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}, "Anthropic-Ratelimit-Unified-7d-Status": {"rejected"}})
				recovered = map[string]bool{"5h": true, "7d": true}
			}
			manager.MarkResult(ctx, out)
			stale, _ := manager.GetByID(authID)
			manager.MarkResult(ctx, out)
			blocked, _ := manager.GetByID(authID)
			deadline := blocked.Quota.NextRecoverAt
			if blocked.Quota.Reason != "credential_quota" || deadline.IsZero() {
				t.Fatalf("429 did not establish credential quota cooldown: %+v", blocked.Quota)
			}
			if out, _, _ := isAuthBlockedForModel(blocked, "main", deadline.Add(-time.Second)); !out {
				t.Fatal("credential was selectable before reset")
			}
			if out, _, _ := isAuthBlockedForModel(blocked, "main", deadline); out {
				t.Fatal("credential kept cooling after reported reset")
			}
			if errRecover := manager.RecoverSubscriptionQuota(ctx, stale, recovered); errRecover != nil {
				t.Fatal(errRecover)
			}
			stillBlocked, _ := manager.GetByID(authID)
			if !stillBlocked.Quota.Exceeded {
				t.Fatal("stale probe removed a newer cooldown")
			}
			if errRecover := manager.RecoverSubscriptionQuota(ctx, stillBlocked, map[string]bool{"5h": true}); errRecover != nil {
				t.Fatal(errRecover)
			}
			stillBlocked, _ = manager.GetByID(authID)
			if !stillBlocked.Quota.Exceeded {
				t.Fatal("incomplete probe removed an active cooldown")
			}
			if errRecover := manager.RecoverSubscriptionQuota(ctx, stillBlocked, recovered); errRecover != nil {
				t.Fatal(errRecover)
			}
			after, _ := manager.GetByID(authID)
			if out, _, _ := isAuthBlockedForModel(after, "main", time.Now()); out {
				t.Fatal("fresh quota reading did not release the blocked model")
			}
			if out, _, _ := isAuthBlockedForModel(after, "other", time.Now()); !out {
				t.Fatal("credential recovery cleared the independent model cooldown")
			}
			for _, record := range store.savedRecords() {
				if record.Quota.Reason == "credential_quota" {
					t.Fatal("recovered quota cooldown was left in the store")
				}
			}
		})
	}
}

const codexSparkModel = "gpt-5.3-codex-spark"

// Readings as the usage endpoint reports them: false is an additional limit
// that is still out, and a missing "plan" is an exhausted main limit.
var (
	codexPlanOnly  = map[string]bool{"plan": true}
	codexSparkOut  = map[string]bool{"plan": true, "codex_bengalfox": false, "gpt-5.3-codex-spark": false}
	codexSparkBack = map[string]bool{"plan": true, "codex_bengalfox": true, "gpt-5.3-codex-spark": true}
	codexPlanOut   = map[string]bool{"codex_bengalfox": true, "gpt-5.3-codex-spark": true}
)

func newCodexRecoveryManager(t *testing.T, store CooldownStateStore) *Manager {
	t.Helper()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.SetCooldownStateStore(store)
	if _, errRegister := manager.Register(context.Background(), &Auth{ID: "codex", Provider: "codex"}); errRegister != nil {
		t.Fatal(errRegister)
	}
	return manager
}

// markCodexResponse records a response metered on activeLimit. A nil failure is a success.
func markCodexResponse(manager *Manager, model, activeLimit string, failure *Error, credentialScope bool) {
	headers := http.Header{"X-Codex-Plan-Type": {"pro"}}
	if activeLimit != "" {
		headers.Set("X-Codex-Active-Limit", activeLimit)
	}
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeaders(ctx, headers)
	result := Result{AuthID: "codex", Provider: "codex", Model: model, Success: failure == nil}
	if failure != nil {
		retry := 2 * time.Hour
		result.Error, result.RetryAfter, result.CredentialScope = failure, &retry, credentialScope
	}
	manager.MarkResult(ctx, result)
}

func codexAvailableAfterUsage(t *testing.T, manager *Manager, model string, reading map[string]bool) bool {
	t.Helper()
	probed, _ := manager.GetByID("codex")
	if IsAuthAvailableForModel(probed, model, time.Now()) {
		t.Fatalf("%s was not cooling before the usage reading", model)
	}
	if errRecover := manager.RecoverSubscriptionQuota(context.Background(), probed, reading); errRecover != nil {
		t.Fatal(errRecover)
	}
	after, _ := manager.GetByID("codex")
	return IsAuthAvailableForModel(after, model, time.Now())
}

func codexUsageLimit() *Error {
	return &Error{HTTPStatus: http.StatusTooManyRequests, Message: `{"error":{"type":"usage_limit_reached"}}`}
}

func TestSubscriptionRecoveryMatchesCodexLimit(t *testing.T) {
	for _, tc := range []struct {
		name, activeLimit         string
		reading                   map[string]bool
		wantModel, wantCredential bool
	}{
		{"additional limit still out", "codex_bengalfox", codexSparkOut, false, false},
		{"additional limit back", "codex_bengalfox", codexSparkBack, true, true},
		{"additional limit recorded by name", "GPT-5.3-Codex-Spark", codexSparkBack, true, true},
		{"additional limit back while the plan is out", "codex_bengalfox", codexPlanOut, true, false},
		{"additional limit missing from the reading", "codex_bengalfox", codexPlanOnly, false, false},
		{"plan back while an additional limit is out", "premium", codexSparkOut, true, true},
		{"plan under its default name", "codex", codexSparkOut, true, true},
		{"plan still out", "premium", codexPlanOut, false, false},
		{"unrecorded limit with one still out", "", codexSparkOut, false, false},
		{"unrecorded limit with the plan out", "", codexPlanOut, false, false},
		{"unrecorded limit with all back", "", codexSparkBack, true, true},
		{"unrecorded limit on a plan without additional limits", "", codexPlanOnly, true, true},
	} {
		for scope, want := range map[string]bool{"model": tc.wantModel, "credential": tc.wantCredential} {
			t.Run(tc.name+"/"+scope, func(t *testing.T) {
				manager := newCodexRecoveryManager(t, nil)
				markCodexResponse(manager, codexSparkModel, tc.activeLimit, codexUsageLimit(), scope == "credential")
				if got := codexAvailableAfterUsage(t, manager, codexSparkModel, tc.reading); got != want {
					t.Fatalf("available after usage reading = %t, want %t", got, want)
				}
			})
		}
	}
}

// Responses that were in flight when the credential started cooling replace its
// snapshot, so the models it rejected decide which limits have to be back.
func TestSubscriptionRecoveryFollowsRejectedCodexModels(t *testing.T) {
	type response struct {
		model, activeLimit string
		rejected           bool
	}
	spark, sparkRejected := response{codexSparkModel, "codex_bengalfox", false}, response{codexSparkModel, "codex_bengalfox", true}
	plan, planRejected := response{"gpt-5.5", "premium", false}, response{"gpt-5.5", "premium", true}
	image := response{"gpt-image-2", "imagegen_premium", false}
	for _, tc := range []struct {
		name      string
		responses []response
		reading   map[string]bool
		want      bool
	}{
		{"additional limit out behind a plan response", []response{sparkRejected, plan}, codexSparkOut, false},
		{"additional limit back behind a plan response", []response{sparkRejected, plan}, codexSparkBack, true},
		{"plan out behind an additional response", []response{planRejected, spark}, codexPlanOut, false},
		{"plan back behind an unreported limit", []response{planRejected, image}, codexPlanOnly, true},
		{"both rejected and the first still out", []response{sparkRejected, planRejected}, codexSparkOut, false},
		{"both rejected and the last still out", []response{planRejected, sparkRejected}, codexSparkOut, false},
		{"both rejected and back", []response{planRejected, sparkRejected}, codexSparkBack, true},
		{"rejected without a model and still out", []response{{"", "codex_bengalfox", true}, plan}, codexSparkOut, false},
		{"rejected without a model and back", []response{{"", "codex_bengalfox", true}, plan}, codexSparkBack, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := newCodexRecoveryManager(t, nil)
			for _, r := range tc.responses {
				var failure *Error
				if r.rejected {
					failure = codexUsageLimit()
				}
				markCodexResponse(manager, r.model, r.activeLimit, failure, true)
			}
			if got := codexAvailableAfterUsage(t, manager, tc.responses[0].model, tc.reading); got != tc.want {
				t.Fatalf("available after usage reading = %t, want %t", got, tc.want)
			}
		})
	}
}

// The store keeps the cooldown but not the limit behind it, so a restored
// cooldown must wait for every reported limit.
func TestSubscriptionRecoveryOfRestoredCodexCooldown(t *testing.T) {
	for _, credentialScope := range []bool{false, true} {
		store := &recordingCooldownStateStore{}
		markCodexResponse(newCodexRecoveryManager(t, store), codexSparkModel, "codex_bengalfox", codexUsageLimit(), credentialScope)
		restarted := newCodexRecoveryManager(t, &recordingCooldownStateStore{load: store.savedRecords()})
		if errRestore := restarted.RestoreCooldownStates(context.Background()); errRestore != nil {
			t.Fatal(errRestore)
		}
		if codexAvailableAfterUsage(t, restarted, codexSparkModel, codexSparkOut) {
			t.Fatalf("credential scope %t: restored cooldown ended while a reported limit was out", credentialScope)
		}
		if !codexAvailableAfterUsage(t, restarted, codexSparkModel, codexSparkBack) {
			t.Fatalf("credential scope %t: restored cooldown survived with every limit back", credentialScope)
		}
	}
}

func TestSubscriptionRecoveryRecognizesCodexUsageLimit(t *testing.T) {
	for _, tc := range []struct {
		name, code, message string
		want                bool
	}{
		{"nested type", "", `{"error":{"type":"usage_limit_reached"}}`, true},
		{"top-level type", "", `{"type":"usage_limit_reached","resets_in_seconds":3600}`, true},
		{"body type", "", `{"body":{"error":{"type":"usage_limit_reached"}}}`, true},
		{"nested code", "", `{"error":{"code":"usage_limit_reached"}}`, true},
		{"top-level code", "", `{"code":"usage_limit_reached"}`, true},
		{"body code", "", `{"body":{"error":{"code":"usage_limit_reached"}}}`, true},
		{"classified code", " Usage_Limit_Reached ", "limit reached", true},
		{"padded mixed-case type", "", `{"type":" Usage_Limit_Reached "}`, true},
		{"request rate limit", "", `{"type":"rate_limit_error","message":"usage_limit_reached"}`, false},
	} {
		for _, scope := range []string{"model", "credential"} {
			t.Run(tc.name+"/"+scope, func(t *testing.T) {
				manager := newCodexRecoveryManager(t, nil)
				failure := &Error{HTTPStatus: http.StatusTooManyRequests, Code: tc.code, Message: tc.message}
				markCodexResponse(manager, "gpt-5.5", "premium", failure, scope == "credential")
				if got := codexAvailableAfterUsage(t, manager, "gpt-5.5", codexPlanOnly); got != tc.want {
					t.Fatalf("available after usage reading = %t, want %t", got, tc.want)
				}
			})
		}
	}
}
