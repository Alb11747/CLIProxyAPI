package auth

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
)

const (
	subscriptionRetryFromKey = "cliproxy_subscription_retry_from"
	waitWhenOutHeader        = "X-T3-Wait-When-Out"
)

type subscriptionQuotaKey struct{}
type subscriptionRetryKey struct{}

type subscriptionRetry struct {
	auth, provider string
	cause          error
}

type subscriptionQuota struct {
	output      atomic.Uint32
	mu          sync.Mutex
	counts      map[string]map[string]uint64
	lastFailure subscriptionRetry
	from        subscriptionRetry
	to          string
	session     string
}

const (
	outputUnwritten uint32 = iota
	outputWriting
	outputCommitted
	outputUncertain
)

// WithSubscriptionQuotaTracking starts a new turn with a downstream writer.
func WithSubscriptionQuotaTracking(ctx context.Context) context.Context {
	return context.WithValue(ctx, subscriptionQuotaKey{}, &subscriptionQuota{})
}

func quotaTracking(ctx context.Context) *subscriptionQuota {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(subscriptionQuotaKey{}).(*subscriptionQuota)
	return state
}

// BeginSubscriptionOutput marks the first downstream commit attempt. A
// concurrent error sees unknown while the write is in flight or if it fails.
func BeginSubscriptionOutput(ctx context.Context) func(bool) {
	if state := quotaTracking(ctx); state != nil && state.output.CompareAndSwap(outputUnwritten, outputWriting) {
		return func(committed bool) {
			if committed {
				state.output.Store(outputCommitted)
			} else {
				state.output.Store(outputUncertain)
			}
		}
	}
	return func(bool) {}
}

func isSubscriptionQuotaError(provider string, err error) bool {
	if err == nil || statusCodeFromError(err) != http.StatusTooManyRequests {
		return false
	}
	switch provider {
	case "claude":
		var typed interface{ IsSubscriptionQuota() bool }
		return errors.As(err, &typed) && typed.IsSubscriptionQuota()
	case "codex":
		detail := gjson.Parse(err.Error())
		for _, field := range []string{"error", "body.error", "response.error", "@this"} {
			value := detail.Get(field)
			if value.Get("type").String() == "usage_limit_reached" || value.Get("code").String() == "usage_limit_reached" {
				return true
			}
		}
	}
	return false
}

func recordSubscriptionQuota(ctx context.Context, provider, authID string, err error) {
	if state := quotaTracking(ctx); state != nil && isSubscriptionQuotaError(provider, err) {
		phase := "unknown"
		switch state.output.Load() {
		case outputUnwritten:
			phase = "before_output"
		case outputCommitted:
			phase = "after_output"
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.counts == nil {
			state.counts = make(map[string]map[string]uint64)
		}
		if state.counts[provider] == nil {
			state.counts[provider] = make(map[string]uint64)
		}
		state.counts[provider][phase]++
		state.lastFailure = subscriptionRetry{auth: authID, provider: provider, cause: err}
	}
}

func quotaRetryFromContext(ctx context.Context) subscriptionRetry {
	if ctx == nil {
		return subscriptionRetry{}
	}
	retry, _ := ctx.Value(subscriptionRetryKey{}).(subscriptionRetry)
	return retry
}

func (m *Manager) subscriptionRetryEnabled(provider string) bool {
	// A Codex continuity scheduler owns pre-output recovery. Starting the
	// separate subscription retry here would bypass its terminal decision.
	if provider == "codex" && m.snapshotSchedulerContinuity() != nil {
		return false
	}
	return !m.HomeEnabled() && m.hasPluginScheduler()
}

func (m *Manager) beginSubscriptionRetry(ctx context.Context, provider, authID string, opts cliproxyexecutor.Options, err error) (context.Context, error) {
	state := quotaTracking(ctx)
	if state == nil || !isSubscriptionQuotaError(provider, err) || !m.subscriptionRetryEnabled(provider) {
		return ctx, nil
	}
	if state.output.Load() != outputUnwritten || pinnedAuthIDFromMetadata(opts.Metadata) != "" ||
		strings.TrimSpace(opts.Headers.Get(waitWhenOutHeader)) == "1" ||
		strings.TrimSpace(gjson.GetBytes(opts.OriginalRequest, "previous_response_id").String()) != "" {
		return ctx, wrapRequestStopError(err)
	}
	if cliproxyexecutor.IsUpstreamWebsocketTurnError(err) {
		return ctx, wrapRequestStopError(err)
	}
	retry := subscriptionRetry{auth: authID, provider: provider, cause: err}
	if first := quotaRetryFromContext(ctx); first.auth != "" {
		retry = first
	}
	return context.WithValue(ctx, subscriptionRetryKey{}, retry), nil
}

// SubscriptionStreamRetry checks an error from the pre-delivery stream reader,
// which may have dropped upstream frames before it found the first usable one.
func (m *Manager) SubscriptionStreamRetry(ctx context.Context, opts cliproxyexecutor.Options, err error) (retryCtx context.Context, quotaError, allowed bool) {
	state := quotaTracking(ctx)
	if state == nil {
		return ctx, false, false
	}
	state.mu.Lock()
	failure := state.lastFailure
	state.mu.Unlock()
	if !isSubscriptionQuotaError(failure.provider, err) {
		return ctx, false, false
	}
	if quotaRetryFromContext(ctx).cause != nil {
		return ctx, true, false
	}
	next, stop := m.beginSubscriptionRetry(ctx, failure.provider, failure.auth, opts, err)
	return next, stop != nil || next != ctx, stop == nil && next != ctx
}

func recordSubscriptionReplacement(ctx context.Context, provider, authID string) {
	retry := quotaRetryFromContext(ctx)
	if state := quotaTracking(ctx); state != nil && retry.auth != "" && retry.auth != authID && retry.provider == provider {
		state.mu.Lock()
		state.from, state.to = retry, authID
		state.session = logging.GetClientRequestMetadata(ctx).SessionID
		state.mu.Unlock()
	}
}

// SubscriptionQuotaMetadata returns trusted completion metadata for the plugin.
func SubscriptionQuotaMetadata(ctx context.Context, metadata map[string]any, succeeded bool) map[string]any {
	delete(metadata, "cliproxy_subscription_quota")
	delete(metadata, "cliproxy_subscription_switch")
	state := quotaTracking(ctx)
	if state == nil {
		return metadata
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if metadata == nil {
		metadata = make(map[string]any)
	}
	counts := make(map[string]map[string]uint64, len(state.counts))
	for provider, phases := range state.counts {
		counts[provider] = maps.Clone(phases)
	}
	metadata["cliproxy_subscription_quota"] = counts
	if succeeded && state.to != "" {
		metadata["cliproxy_subscription_switch"] = map[string]string{
			"provider": state.from.provider,
			"from":     state.from.auth,
			"to":       state.to,
			"session":  state.session,
		}
	}
	return metadata
}

func subscriptionRetryProviders(ctx context.Context, providers []string) []string {
	if retry := quotaRetryFromContext(ctx); retry.provider != "" {
		return []string{retry.provider}
	}
	return providers
}
