package auth

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/tidwall/gjson"
)

// RecoverSubscriptionQuota applies a fresh provider usage reading to the
// exact credential snapshot used by the probe. Other runtime blocks survive.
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
	if !recoverSubscriptionQuota(current, available, now) {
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
	reg := registry.GetGlobalRegistry()
	models, regEpoch := reg.GetModelsAndEpochForClient(snapshot.ID)
	projections := make([]registry.ClientModelProjection, 0, len(models))
	for _, model := range models {
		if model != nil && model.ID != "" {
			projections = append(projections, m.clientModelProjectionForAuth(snapshot, model.ID, now))
		}
	}
	reg.ApplyClientModelProjections(snapshot.ID, regEpoch, snapshot.Generation, projections)
	if m.scheduler != nil {
		m.scheduler.upsertAuth(snapshot)
	}
	if persistCooldown {
		m.persistCooldownStates(context.Background())
	}
	return errPersist
}

func recoverSubscriptionQuota(auth *Auth, available map[string]bool, now time.Time) bool {
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	changed := false
	if auth.Quota.Reason == "credential_quota" && !auth.NextRetryAfter.After(auth.Quota.NextRecoverAt) &&
		subscriptionQuotaRestored(provider, auth.Quota, auth.LastError, available, now) {
		applyCooldownFields(&auth.Quota, QuotaState{})
		auth.NextRetryAfter, auth.Unavailable = time.Time{}, false
		auth.Status, auth.LastError, auth.StatusMessage = StatusActive, nil, ""
		for _, state := range auth.ModelStates {
			if state == nil || state.Status == StatusDisabled ||
				(!state.credentialQuotaPropagated && state.Quota.Reason != "credential_quota") {
				continue
			}
			if shadow := state.credentialQuotaShadow; shadow != nil && isModelStateActiveCooldown(shadow, now) {
				*state = *shadow.cloneShallow()
				state.UpdatedAt = now
			} else {
				resetModelState(state, now)
			}
		}
		changed = true
	}
	for _, state := range auth.ModelStates {
		if state == nil || state.Status == StatusDisabled || state.credentialQuotaPropagated ||
			state.Quota.Reason != "quota" || state.NextRetryAfter.After(state.Quota.NextRecoverAt) ||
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
		} else if auth.Unavailable && auth.Status == StatusActive {
			auth.Status = StatusError
		}
	}
	return changed
}

func subscriptionQuotaRestored(provider string, quota QuotaState, lastError *Error, available map[string]bool, now time.Time) bool {
	if !quota.Exceeded || !quota.NextRecoverAt.After(now) || lastError == nil ||
		lastError.HTTPStatus != http.StatusTooManyRequests || lastError.Code == ErrorCodeForceCooldown {
		return false
	}
	switch provider {
	case "codex":
		if !available["plan"] {
			return false
		}
		detail := gjson.Parse(lastError.Message).Get("error")
		return lastError.Code == "usage_limit_reached" || detail.Get("type").String() == "usage_limit_reached" ||
			detail.Get("code").String() == "usage_limit_reached"
	case "claude":
		const prefix = "anthropic-ratelimit-unified-"
		headers := http.Header{}
		for name, value := range quota.Signals {
			headers.Set(name, value)
		}
		matched := false
		for name, value := range quota.Signals {
			suffix, unified := strings.CutPrefix(strings.ToLower(name), prefix)
			window, scoped := strings.CutSuffix(suffix, "-status")
			if unified && scoped && window != "" && window != "overage" && strings.EqualFold(strings.TrimSpace(value), "rejected") {
				if !available[window] {
					return false
				}
				matched = matched || matchesClaudeCooldown(headers.Get(prefix+window+"-reset"), quota.NextRecoverAt)
			}
		}
		return matched
	}
	return false
}

func matchesClaudeCooldown(raw string, deadline time.Time) bool {
	raw = strings.TrimSpace(raw)
	reset, errTime := time.Parse(time.RFC3339Nano, raw)
	if errTime != nil {
		seconds, errSeconds := strconv.ParseInt(raw, 10, 64)
		if errSeconds != nil {
			return false
		}
		reset = time.Unix(seconds, 0)
	}
	// This host keeps passive headers. Match their reset to the active cooldown,
	// allowing the executor's 1–30s jitter and up to 5s to record the result.
	lag := deadline.Sub(reset)
	return lag >= 0 && lag <= 35*time.Second
}
