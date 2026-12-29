package auth

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
)

// RecoverSubscriptionQuota applies a fresh provider usage reading to the
// exact credential snapshot used by the probe. Other runtime blocks survive.
// available maps each limit in the reading to whether it can be used again.
func (m *Manager) RecoverSubscriptionQuota(ctx context.Context, probed *Auth, available map[string]bool) error {
	if m == nil || probed == nil || len(available) == 0 {
		return nil
	}
	now := time.Now()
	releaseMutation := m.lockAuthMutation(probed.ID)
	defer releaseMutation()
	m.mu.Lock()
	current := m.auths[probed.ID]
	if ctx.Err() != nil || current == nil || current.Generation != probed.Generation || current.RegistrationEpoch != probed.RegistrationEpoch ||
		current.Disabled || current.Status == StatusDisabled || hasUnauthorizedAuthFailure(current) {
		m.mu.Unlock()
		return nil
	}
	before := current.Clone()
	if !recoverSubscriptionQuota(current, before, available, now) {
		m.mu.Unlock()
		return nil
	}
	current.Generation++
	current.UpdatedAt = now
	snapshot := current.Clone()
	persistCooldown := m.cooldownStore != nil
	errPersist := m.persistLocked(ctx, current)
	m.mu.Unlock()
	releaseMutation()
	m.applyAuthRegistryProjections(snapshot, now)
	if m.scheduler != nil {
		m.scheduler.upsertAuth(snapshot)
	}
	if persistCooldown {
		m.persistCooldownStates(context.Background())
	}
	return errPersist
}

func recoverSubscriptionQuota(auth, before *Auth, available map[string]bool, now time.Time) bool {
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	changed := false
	if auth.Quota.Reason == "credential_quota" && !effectiveCredQuotaForceUntil(auth).After(now) &&
		credentialQuotaRestored(provider, auth, available, now) {
		releaseCredentialQuota(auth, before, now, false)
		changed = true
	}
	for _, state := range auth.ModelStates {
		if state == nil || state.Status == StatusDisabled || state.credentialQuotaPropagated ||
			state.Quota.Reason != "quota" || effectiveModelForceUntil(state).After(now) ||
			state.nonQuotaCooldownUntil.After(now) || state.NextRetryAfter.After(state.Quota.NextRecoverAt) ||
			!subscriptionQuotaRestored(provider, state.Quota, state.LastError, available, now) {
			continue
		}
		resetModelState(state, now)
		changed = true
	}
	if changed && len(auth.ModelStates) > 0 {
		if auth.Quota.Reason != "credential_quota" {
			applyCooldownFields(&auth.Quota, QuotaState{})
		}
		updateAggregatedAvailability(auth, now)
		if !auth.Unavailable && auth.Status == StatusError {
			auth.Status, auth.LastError, auth.StatusMessage = StatusActive, nil, ""
		}
	}
	return changed
}

// credentialQuotaRestored reports whether the reading frees a cooldown of the
// whole credential. Any later Codex response replaces the limit recorded on the
// credential, so only the rejected models tell which limits must be back. The
// plan must be back too, because the release also frees the models that use it.
func credentialQuotaRestored(provider string, auth *Auth, available map[string]bool, now time.Time) bool {
	quota := auth.Quota
	if provider == "codex" {
		if !available["plan"] {
			return false
		}
		quota.Signals = nil
		for _, state := range auth.ModelStates {
			if state == nil || !codexUsageLimitReached(state.LastError) {
				continue
			}
			if !codexLimitAvailable(state.Quota, available) {
				return false
			}
			quota.Signals = state.Quota.Signals
		}
	}
	return subscriptionQuotaRestored(provider, quota, auth.LastError, available, now)
}

func subscriptionQuotaRestored(provider string, quota QuotaState, lastError *Error, available map[string]bool, now time.Time) bool {
	if !quota.Exceeded || !quota.NextRecoverAt.After(now) {
		return false
	}
	switch provider {
	case "codex":
		return codexUsageLimitReached(lastError) && codexLimitAvailable(quota, available)
	case "claude":
		_, signals := claudeSignalsFromEvaluatedQuota(quota)
		matched := false
		for name, value := range signals {
			window, scoped := claudeUnifiedWindowName(name)
			if scoped && strings.EqualFold(strings.TrimSpace(value), "rejected") {
				if !available[window] {
					return false
				}
				matched = true
			}
		}
		return matched
	}
	return false
}

// codexUsageLimitReached recognizes a usage limit by its error code or by any of
// the envelopes that the Codex executor turns into a quota cooldown.
func codexUsageLimitReached(err *Error) bool {
	if err == nil || err.HTTPStatus != http.StatusTooManyRequests {
		return false
	}
	body := ojson.Parse(err.Message)
	for _, value := range []string{
		err.Code,
		body.Get("error.type").String(), body.Get("type").String(), body.Get("body.error.type").String(),
		body.Get("error.code").String(), body.Get("code").String(), body.Get("body.error.code").String(),
	} {
		if strings.EqualFold(strings.TrimSpace(value), "usage_limit_reached") {
			return true
		}
	}
	return false
}

// codexLimitAvailable reports whether the reading frees the limit recorded with a
// Codex cooldown. Without a recorded limit, any of them may be the cause, so all
// must be available.
func codexLimitAvailable(quota QuotaState, available map[string]bool) bool {
	limit := strings.ToLower(strings.TrimSpace(quota.Signals["X-Codex-Active-Limit"]))
	switch limit {
	case "codex", "premium":
		limit = "plan"
	case "":
		for _, ok := range available {
			if !ok {
				return false
			}
		}
		limit = "plan"
	}
	return available[limit]
}
