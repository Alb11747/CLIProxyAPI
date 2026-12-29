package management

import (
	"context"
	"maps"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestSubscriptionUsageAvailable(t *testing.T) {
	const claude = "https://api.anthropic.com/api/oauth/usage"
	const codex = "https://chatgpt.com/backend-api/wham/usage"
	for _, tc := range []struct {
		name, provider, endpoint, body string
		want                           map[string]bool
	}{
		{"Codex refill", "codex", codex, `{"rate_limit":{"allowed":true,"limit_reached":false}}`, map[string]bool{"plan": true}},
		{"Codex still out", "codex", codex, `{"rate_limit":{"allowed":true,"limit_reached":true}}`, nil},
		{"Codex missing limit flag", "codex", codex, `{"rate_limit":{"allowed":true}}`, nil},
		{"Codex additional limit out", "codex", codex, `{"rate_limit":{"allowed":true,"limit_reached":false},"additional_rate_limits":[{"limit_name":"GPT-5.3-Codex-Spark","metered_feature":"codex_bengalfox","rate_limit":{"allowed":false,"limit_reached":true}}]}`, map[string]bool{"plan": true, "codex_bengalfox": false, "gpt-5.3-codex-spark": false}},
		{"Codex additional limit back while the plan is out", "codex", codex, `{"rate_limit":{"allowed":false,"limit_reached":true},"additional_rate_limits":[{"limit_name":"GPT-5.3-Codex-Spark","metered_feature":"codex_bengalfox","rate_limit":{"allowed":true,"limit_reached":false}}]}`, map[string]bool{"codex_bengalfox": true, "gpt-5.3-codex-spark": true}},
		{"Codex additional limit unproven", "codex", codex, `{"rate_limit":{"allowed":true,"limit_reached":false},"additional_rate_limits":[{"limit_name":"a","metered_feature":"a","rate_limit":null},{"limit_name":"b","metered_feature":"b","rate_limit":{"allowed":true}}]}`, map[string]bool{"plan": true, "a": false, "b": false}},
		{"Codex additional limit reported twice", "codex", codex, `{"rate_limit":{"allowed":true,"limit_reached":false},"additional_rate_limits":[{"limit_name":"a","metered_feature":"a","rate_limit":{"allowed":false,"limit_reached":true}},{"limit_name":"a","metered_feature":"a","rate_limit":{"allowed":true,"limit_reached":false}}]}`, map[string]bool{"plan": true, "a": false}},
		{"Codex additional limit without a name", "codex", codex, `{"rate_limit":{"allowed":true,"limit_reached":false},"additional_rate_limits":[{"rate_limit":{"allowed":false,"limit_reached":true}}]}`, map[string]bool{"plan": true, "": false}},
		{"Codex no additional limits", "codex", codex, `{"rate_limit":{"allowed":true,"limit_reached":false},"additional_rate_limits":null}`, map[string]bool{"plan": true}},
		{"Codex unreadable additional limits", "codex", codex, `{"rate_limit":{"allowed":true,"limit_reached":false},"additional_rate_limits":{"codex_bengalfox":{"limit_reached":true}}}`, nil},
		{"Claude scope", "claude", claude, `{"five_hour":{"utilization":100},"seven_day":{"utilization":40},"seven_day_opus":{"utilization":10},"seven_day_sonnet":null,"limits":[]}`, map[string]bool{"7d": true, "7d_opus": true}},
		{"Unrelated endpoint", "claude", codex, `{"seven_day":{"utilization":40}}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := subscriptionUsageAvailable(tc.provider, tc.endpoint, []byte(tc.body)); !maps.Equal(got, tc.want) {
				t.Fatalf("available scopes = %v, want %v", got, tc.want)
			}
		})
	}
}

// The names read from the usage payload have to be the ones a Codex cooldown records.
func TestSubscriptionUsageRecoversMatchingCodexLimit(t *testing.T) {
	const model = "gpt-5.3-codex-spark"
	for _, tc := range []struct {
		name, spark string
		want        bool
	}{
		{"still out", `{"allowed":false,"limit_reached":true}`, false},
		{"back", `{"allowed":true,"limit_reached":false}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := internallogging.WithResponseHeadersHolder(context.Background())
			internallogging.SetResponseHeaders(ctx, http.Header{"X-Codex-Active-Limit": {"codex_bengalfox"}})
			manager := coreauth.NewManager(nil, nil, nil)
			if _, errRegister := manager.Register(ctx, &coreauth.Auth{ID: "codex", Provider: "codex"}); errRegister != nil {
				t.Fatal(errRegister)
			}
			retry := time.Hour
			manager.MarkResult(ctx, coreauth.Result{AuthID: "codex", Provider: "codex", Model: model, RetryAfter: &retry,
				Error: &coreauth.Error{HTTPStatus: http.StatusTooManyRequests, Message: `{"type":"usage_limit_reached","resets_in_seconds":3600}`}})
			probed, _ := manager.GetByID("codex")
			if coreauth.IsAuthAvailableForModel(probed, model, time.Now()) {
				t.Fatal("429 did not cool the model")
			}
			body := `{"rate_limit":{"allowed":true,"limit_reached":false},"additional_rate_limits":[{"limit_name":"GPT-5.3-Codex-Spark","metered_feature":"codex_bengalfox","rate_limit":` + tc.spark + `}]}`
			available := subscriptionUsageAvailable("codex", "https://chatgpt.com/backend-api/wham/usage", []byte(body))
			if errRecover := manager.RecoverSubscriptionQuota(ctx, probed, available); errRecover != nil {
				t.Fatal(errRecover)
			}
			after, _ := manager.GetByID("codex")
			if got := coreauth.IsAuthAvailableForModel(after, model, time.Now()); got != tc.want {
				t.Fatalf("available after usage reading = %t, want %t", got, tc.want)
			}
		})
	}
}
