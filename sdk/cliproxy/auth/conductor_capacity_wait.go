package auth

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

const minCodexCapacityRetryDelay = time.Second
const minClaudeCapacityRetryDelay = time.Second

// Codex 0.171.0 waits five minutes for a stream event by default. T3 gives
// turn/start two minutes to acknowledge. Leave room for connection and upstream
// work by handing longer cooldowns back to the client before either deadline.
const codexCapacityWaitBudget = 20 * time.Second
const claudeCapacityWaitBudget = 20 * time.Second

type capacityWaitKey struct{}
type claudeKeepAliveKey struct{}

type claudeKeepAlive struct {
	// Until routing is resolved, preserve the response status in case this
	// is a local Claude generation. Scheduler holds can need keepalives.
	allowOrdinary  atomic.Bool
	schedulerSince atomic.Pointer[time.Time]
}

// ClaudeCapacityEnabled reports whether local Claude overload retries are opted in.
func (m *Manager) ClaudeCapacityEnabled() bool {
	if m == nil || m.HomeEnabled() {
		return false
	}
	cfg := m.runtimeConfigSnapshot()
	return cfg != nil && cfg.Claude.WaitForModelCapacity
}

// WithClaudeCapacityKeepAlive tracks the phase visible to the HTTP handler.
func WithClaudeCapacityKeepAlive(ctx context.Context) context.Context {
	return context.WithValue(ctx, claudeKeepAliveKey{}, new(claudeKeepAlive))
}

// AllowOrdinaryClaudeKeepAlive resolves the route outside local Claude retries.
func AllowOrdinaryClaudeKeepAlive(ctx context.Context) {
	if ctx == nil {
		return
	}
	if state, _ := ctx.Value(claudeKeepAliveKey{}).(*claudeKeepAlive); state != nil {
		state.allowOrdinary.Store(true)
	}
}

// AllowClaudeCapacityKeepAlive permits the ordinary keepalive for other routes
// and the long-hold keepalive for local Claude scheduling.
func AllowClaudeCapacityKeepAlive(ctx context.Context) bool {
	if ctx == nil {
		return true
	}
	state, _ := ctx.Value(claudeKeepAliveKey{}).(*claudeKeepAlive)
	if state == nil || state.allowOrdinary.Load() {
		return true
	}
	since := state.schedulerSince.Load()
	return since != nil && time.Since(*since) >= claudeCapacityWaitBudget
}

// Only the synchronous pre-output path updates this request's retry state.
type capacityWait struct {
	provider     string
	waiting      bool
	model        string
	requestModel string
	retryAt      map[string]time.Time
	deadline     time.Time
	attempt      int
	refreshed    map[string]bool
}

// WaitsForCodexCapacity reports whether a resolved route uses local capacity retries.
func (m *Manager) WaitsForCodexCapacity(providers []string, format sdktranslator.Format) bool {
	if m == nil || len(providers) != 1 || providers[0] != "codex" {
		return false
	}
	if format != "" && format != sdktranslator.FormatOpenAIResponse {
		return false
	}
	cfg := m.runtimeConfigSnapshot()
	return cfg != nil && cfg.Codex.WaitForModelCapacity && !m.HomeEnabled()
}

func (m *Manager) withCapacityWait(ctx context.Context, providers []string, format sdktranslator.Format) (context.Context, *capacityWait) {
	var provider string
	budget := codexCapacityWaitBudget
	if m.WaitsForCodexCapacity(providers, format) {
		provider = "codex"
	} else if len(providers) == 1 && providers[0] == "claude" && format == sdktranslator.FormatClaude && m.ClaudeCapacityEnabled() {
		provider = "claude"
		budget = claudeCapacityWaitBudget
	}
	if provider != "claude" {
		AllowOrdinaryClaudeKeepAlive(ctx)
	}
	if provider == "" {
		return ctx, nil
	}
	wait := &capacityWait{provider: provider, retryAt: make(map[string]time.Time), deadline: time.Now().Add(budget)}
	return context.WithValue(ctx, capacityWaitKey{}, wait), wait
}

func capacityWaitFromContext(ctx context.Context) *capacityWait {
	if ctx == nil {
		return nil
	}
	wait, _ := ctx.Value(capacityWaitKey{}).(*capacityWait)
	return wait
}

func (w *capacityWait) active() bool {
	return w != nil && w.waiting
}

var errClaudeCapacityRefreshRepick = errors.New("repick after refreshing Claude credentials during capacity retry")

func (w *capacityWait) refreshedOnRetry(authID string) bool {
	return w.active() && w.provider == "claude" && w.refreshed[authID]
}

// A refreshed credential must go back through scheduler admission during a
// Claude capacity retry. Remember the refresh across subsequent selections.
func (w *capacityWait) repickAfterRefresh(authID string) bool {
	if w == nil || w.provider != "claude" {
		return false
	}
	if w.refreshed == nil {
		w.refreshed = make(map[string]bool)
	}
	w.refreshed[authID] = true
	return w.active()
}

func (w *capacityWait) matchesModel(model string) bool {
	return w == nil || w.model == "" || w.model == model
}

func (w *capacityWait) matchesRequestModel(model string) bool {
	return w == nil || w.requestModel == "" || w.requestModel == model
}

func (w *capacityWait) filterModels(models []string) []string {
	if w == nil || w.model == "" {
		return models
	}
	for _, model := range models {
		if w.matchesModel(model) {
			return []string{model}
		}
	}
	return nil
}

func (w *capacityWait) checkDispatchBudget(ctx context.Context, routeModel string) error {
	if !w.active() || time.Now().Before(w.deadline) {
		return nil
	}
	now := time.Now()
	var earliest time.Time
	for _, until := range w.retryAt {
		if until.After(now) && (earliest.IsZero() || until.Before(earliest)) {
			earliest = until
		}
	}
	return w.wait(ctx, routeModel, max(earliest.Sub(now), minCodexCapacityRetryDelay))
}

func (w *capacityWait) wait(ctx context.Context, routeModel string, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w.attempt++
	model := w.model
	if model == "" {
		model = routeModel
	}
	entry := logEntryWithRequestID(ctx).WithField("model", model).WithField("attempt", w.attempt)
	remaining := time.Until(w.deadline)
	if w.provider == "claude" {
		if delay > remaining {
			entry.WithField("retry_after", delay.String()).Info("Claude model capacity wait deferred to client")
			return withTrustedRetryAfter(&Error{
				Message:    `{"type":"error","error":{"type":"overloaded_error","message":"The requested Claude model is temporarily at capacity."}}`,
				HTTPStatus: 529,
				Retryable:  true,
			}, &delay)
		}
	} else if delay > remaining {
		entry.WithField("retry_after", delay.String()).Info("Codex model capacity wait deferred to client")
		hint := safeRetryAfterHeader(delay)
		return withTrustedRetryAfter(&codexCapacityDeferredError{cause: &Error{
			// HTTP headers may already have been flushed by an SSE keepalive.
			// The Codex SSE parser also reads Retry-After from the error body.
			Message: fmt.Sprintf(`{"error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"The requested Codex model is temporarily at capacity.","headers":{"Retry-After":%q}}}`,
				hint.Get("Retry-After")),
			HTTPStatus: http.StatusServiceUnavailable,
			Retryable:  true,
		}}, &delay)
	}
	wait := delay
	if w.provider == "codex" {
		wait = jitteredCooldownWait(delay, remaining)
		entry.WithField("wait", wait.String()).Info("Waiting for Codex model capacity")
	} else {
		entry.WithField("wait", wait.String()).Info("Waiting for Claude model capacity")
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

type codexCapacityDeferredError struct {
	cause *Error
}

func (e *codexCapacityDeferredError) Error() string { return e.cause.Error() }
func (e *codexCapacityDeferredError) Unwrap() error { return e.cause }

// IsCodexCapacityDeferred reports a capacity wait the proxy handed back to Codex.
func IsCodexCapacityDeferred(err error) bool {
	var deferred *codexCapacityDeferredError
	return errors.As(err, &deferred)
}

type capacityRejection struct{ error }

func (e *capacityRejection) Unwrap() error { return e.error }

type capacityCooldown struct {
	until time.Time
	model string
}

func (*capacityCooldown) Error() string { return "scheduled credential is at model capacity" }

func (w *capacityWait) record(ctx context.Context, provider, model, requestModel string, err error, headers http.Header, result *Result) bool {
	if w == nil || provider != w.provider || !hasUpstreamExecutionAttempt(err) ||
		isRequestTerminatedError(err) || result.CredentialScope || !isCapacityFailure(provider, result.Error) {
		return false
	}
	w.waiting = true
	w.model = model
	w.requestModel = requestModel
	if result.RetryAfter == nil {
		// HTTP and buffered SSE rejections may only expose the hint
		// in the wire headers. The holder is isolated to this attempt.
		if headers == nil {
			headers = logging.GetResponseHeaders(ctx)
		}
		var errorHeaders interface{ Headers() http.Header }
		now := time.Now()
		if provider == "codex" && errors.As(err, &errorHeaders) {
			result.RetryAfter = codexCapacityRetryAfter(errorHeaders.Headers().Get("Retry-After"), now)
		}
		if result.RetryAfter == nil {
			if provider == "claude" {
				result.RetryAfter = clienterror.ClaudeOverloadRetryAfter(headers, now)
			} else {
				result.RetryAfter = codexCapacityRetryAfter(headers.Get("Retry-After"), now)
			}
		}
	}
	// A buffered HTTP 200 response.failed can carry the only retry hint in
	// its error object. Never cut a longer upstream hint short.
	if provider == "codex" {
		embedded := gjson.Get(result.Error.Message, "error.headers").Map()
		for name, value := range embedded {
			if !strings.EqualFold(name, "Retry-After") {
				continue
			}
			if hint := codexCapacityRetryAfter(value.String(), time.Now()); hint != nil &&
				(result.RetryAfter == nil || *hint > *result.RetryAfter) {
				result.RetryAfter = hint
			}
		}
	}
	delay := minCodexCapacityRetryDelay
	if result.RetryAfter != nil {
		delay = max(delay, *result.RetryAfter)
	}
	w.retryAt[result.AuthID] = time.Now().Add(delay)
	return true
}

func (w *capacityWait) excludeCoolingAuths(tried map[string]struct{}) {
	if w == nil {
		return
	}
	now := time.Now()
	for id, deadline := range w.retryAt {
		if deadline.After(now) {
			tried[id] = struct{}{}
		} else {
			delete(w.retryAt, id)
		}
	}
}

func codexCapacityRetryAfter(raw string, now time.Time) *time.Duration {
	raw = strings.TrimSpace(raw)
	if seconds, err := strconv.ParseUint(raw, 10, 64); err == nil {
		// Saturate hints larger than time.Duration can represent.
		wait := time.Duration(min(seconds, uint64(math.MaxInt64/int64(time.Second)))) * time.Second
		return &wait
	}
	if deadline, err := http.ParseTime(raw); err == nil {
		wait := max(0, deadline.Sub(now))
		return &wait
	}
	return nil
}

func isCapacityFailure(provider string, err *Error) bool {
	if provider == "claude" {
		return err != nil && clienterror.IsClaudeOverload(err.HTTPStatus, err.Message)
	}
	return provider == "codex" && isCodexCapacityFailure(err)
}

func isCodexCapacityFailure(err *Error) bool {
	if err == nil {
		return false
	}
	body := gjson.Parse(err.Message)
	for _, path := range []string{"error.type", "type", "body.error.type"} {
		if body.Get(path).String() == "usage_limit_reached" {
			return false
		}
	}
	code := ""
	for _, path := range []string{"error.code", "code", "body.error.code"} {
		if code = body.Get(path).String(); code != "" {
			break
		}
	}
	switch err.HTTPStatus {
	case http.StatusTooManyRequests:
		switch code {
		case "model_at_capacity", "model_is_at_capacity":
			return true
		case "", "turn_rate_limit_exceeded":
			if !isTransientRateLimitResultError(err) {
				return false
			}
			message := strings.ToLower(err.Message)
			return strings.Contains(message, "codex is at capacity") ||
				(strings.Contains(message, "model") && strings.Contains(message, "at capacity"))
		}
	case http.StatusServiceUnavailable:
		return code == "server_is_overloaded" && gjson.Valid(err.Message)
	}
	return false
}

func (m *Manager) capacityRetryDelay(w *capacityWait, ctx context.Context, routeModel string, opts cliproxyexecutor.Options, err error) (time.Duration, bool) {
	if w == nil {
		return 0, false
	}
	var cooldown capacityCooldown
	switch err := err.(type) {
	case *capacityCooldown:
		cooldown = *err
	case *authUnavailableError, *modelCooldownError:
		cooldown = m.capacityCooldown(ctx, w, routeModel, opts)
	case *Error:
		if err.Code != "auth_not_found" {
			return 0, false
		}
		cooldown = m.capacityCooldown(ctx, w, routeModel, opts)
	default:
		return 0, false
	}

	// A request can arrive during another request's cooldown. Wait only for
	// eligible live capacity state or a Retry-After observed by this request.
	if cooldown.until.IsZero() {
		return 0, false
	}
	w.waiting = true
	w.model = cooldown.model
	if w.provider == "claude" {
		return max(0, time.Until(cooldown.until)), true
	}
	return max(time.Until(cooldown.until), minCodexCapacityRetryDelay), true
}

func (w *capacityWait) matchesClaudeCandidate(m *Manager, auth *Auth, routeModel string) bool {
	if !w.active() || w.provider != "claude" {
		return true
	}
	models, _, _, _ := m.resolveExecutionModels(auth, routeModel, false)
	for _, model := range models {
		if w.matchesModel(model) {
			return true
		}
	}
	return false
}

func (m *Manager) capacityCooldown(ctx context.Context, w *capacityWait, routeModel string, opts cliproxyexecutor.Options) capacityCooldown {
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
	reg := registry.GetGlobalRegistry()
	now := time.Now()
	var earliest capacityCooldown
	for _, auth := range m.List() {
		if auth == nil || executorKeyFromAuth(auth) != w.provider ||
			(pinnedAuthID != "" && auth.ID != pinnedAuthID) || !eligibility.allows(auth, routeModel) ||
			!m.authSupportsRouteModel(reg, auth, routeModel) {
			continue
		}
		cooldown := m.authCapacityCooldown(w, auth, routeModel, now)
		if !cooldown.until.IsZero() && (earliest.until.IsZero() || cooldown.until.Before(earliest.until)) {
			earliest = cooldown
		}
	}
	return earliest
}

// authCapacityCooldown only describes capacity cooldowns. A quota, auth
// or unrelated model failure always keeps its ordinary admission behavior.
func (m *Manager) authCapacityCooldown(w *capacityWait, auth *Auth, routeModel string, now time.Time) capacityCooldown {
	models, pooled, _, _ := m.resolveExecutionModels(auth, routeModel, false)
	var earliest capacityCooldown
	for _, model := range models {
		if !w.matchesModel(model) {
			continue
		}
		stateModel := m.stateModelForExecution(auth, routeModel, model, pooled)
		state := existingModelState(auth, stateModel)
		blocked, reason, next := isAuthBlockedForModel(auth, stateModel, now)
		if hasLiveQuotaCooldown(auth, stateModel, now) || (blocked && (reason != blockReasonOther || !next.After(now))) {
			continue
		}
		deadline := w.retryAt[auth.ID]
		if state != nil && isCapacityFailure(w.provider, state.LastError) {
			if next.After(deadline) {
				deadline = next
			}
		} else if blocked {
			// A newer unrelated failure superseded the capacity cooldown.
			continue
		}
		if !deadline.IsZero() && (earliest.until.IsZero() || deadline.Before(earliest.until)) {
			earliest = capacityCooldown{until: deadline, model: model}
		}
	}
	return earliest
}
