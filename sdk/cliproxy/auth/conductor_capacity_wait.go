package auth

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

const minCodexCapacityRetryDelay = time.Second

// Codex 0.171.0 waits five minutes for a stream event by default. T3 gives
// turn/start two minutes to acknowledge. Leave room for connection and upstream
// work by handing longer cooldowns back to the client before either deadline.
const codexCapacityWaitBudget = 20 * time.Second

type codexCapacityWaitKey struct{}

// Only the synchronous pre-output path updates this request's retry state.
type codexCapacityWait struct {
	waiting      bool
	model        string
	requestModel string
	retryAt      map[string]time.Time
	deadline     time.Time
	attempt      int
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

func (m *Manager) withCodexCapacityWait(ctx context.Context, providers []string, format sdktranslator.Format) (context.Context, *codexCapacityWait) {
	if !m.WaitsForCodexCapacity(providers, format) {
		return ctx, nil
	}
	wait := &codexCapacityWait{retryAt: make(map[string]time.Time), deadline: time.Now().Add(codexCapacityWaitBudget)}
	return context.WithValue(ctx, codexCapacityWaitKey{}, wait), wait
}

func codexCapacityWaitFromContext(ctx context.Context) *codexCapacityWait {
	if ctx == nil {
		return nil
	}
	wait, _ := ctx.Value(codexCapacityWaitKey{}).(*codexCapacityWait)
	return wait
}

func (w *codexCapacityWait) active() bool {
	return w != nil && w.waiting
}

func (w *codexCapacityWait) matchesModel(model string) bool {
	return w == nil || w.model == "" || w.model == model
}

func (w *codexCapacityWait) matchesRequestModel(model string) bool {
	return w == nil || w.requestModel == "" || w.requestModel == model
}

func (w *codexCapacityWait) filterModels(models []string) []string {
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

func (w *codexCapacityWait) checkDispatchBudget(ctx context.Context, routeModel string) error {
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

func (w *codexCapacityWait) wait(ctx context.Context, routeModel string, delay time.Duration) error {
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
	if delay > remaining {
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
	wait := jitteredCooldownWait(delay, remaining)
	entry.WithField("wait", wait.String()).Info("Waiting for Codex model capacity")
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

type codexCapacityRejection struct{ error }

func (e *codexCapacityRejection) Unwrap() error { return e.error }

type codexCapacityCooldown struct {
	until time.Time
	model string
}

func (*codexCapacityCooldown) Error() string { return "scheduled Codex credential is at capacity" }

func (w *codexCapacityWait) record(ctx context.Context, provider, model, requestModel string, err error, headers http.Header, result *Result) bool {
	if w == nil || provider != "codex" || !hasUpstreamExecutionAttempt(err) ||
		isRequestTerminatedError(err) || result.CredentialScope || !isCodexCapacityFailure(result.Error) {
		return false
	}
	w.waiting = true
	w.model = model
	w.requestModel = requestModel
	if result.RetryAfter == nil {
		// HTTP 503 and buffered HTTP 200 rejections may only expose the hint
		// in the wire headers. The holder is isolated to this attempt.
		if headers == nil {
			headers = logging.GetResponseHeaders(ctx)
		}
		var errorHeaders interface{ Headers() http.Header }
		now := time.Now()
		if errors.As(err, &errorHeaders) {
			result.RetryAfter = codexCapacityRetryAfter(errorHeaders.Headers().Get("Retry-After"), now)
		}
		if result.RetryAfter == nil {
			result.RetryAfter = codexCapacityRetryAfter(headers.Get("Retry-After"), now)
		}
	}
	// A buffered HTTP 200 response.failed can carry the only retry hint in
	// its error object. Never cut a longer upstream hint short.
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
	delay := minCodexCapacityRetryDelay
	if result.RetryAfter != nil {
		delay = max(delay, *result.RetryAfter)
	}
	w.retryAt[result.AuthID] = time.Now().Add(delay)
	return true
}

func (w *codexCapacityWait) excludeCoolingAuths(tried map[string]struct{}) {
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

func (m *Manager) codexCapacityRetryDelay(w *codexCapacityWait, ctx context.Context, routeModel string, opts cliproxyexecutor.Options, err error) (time.Duration, bool) {
	if w == nil {
		return 0, false
	}
	var cooldown codexCapacityCooldown
	switch err := err.(type) {
	case *codexCapacityCooldown:
		cooldown = *err
	case *authUnavailableError, *modelCooldownError:
		cooldown = m.codexCapacityCooldown(ctx, w, routeModel, opts)
	case *Error:
		if err.Code != "auth_not_found" {
			return 0, false
		}
		cooldown = m.codexCapacityCooldown(ctx, w, routeModel, opts)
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
	return max(time.Until(cooldown.until), minCodexCapacityRetryDelay), true
}

func (m *Manager) codexCapacityCooldown(ctx context.Context, w *codexCapacityWait, routeModel string, opts cliproxyexecutor.Options) codexCapacityCooldown {
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
	reg := registry.GetGlobalRegistry()
	now := time.Now()
	var earliest codexCapacityCooldown
	for _, auth := range m.List() {
		if auth == nil || executorKeyFromAuth(auth) != "codex" ||
			(pinnedAuthID != "" && auth.ID != pinnedAuthID) || !eligibility.allows(auth) ||
			!m.authSupportsRouteModel(reg, auth, routeModel) {
			continue
		}
		cooldown := m.codexAuthCapacityCooldown(w, auth, routeModel, now)
		if !cooldown.until.IsZero() && (earliest.until.IsZero() || cooldown.until.Before(earliest.until)) {
			earliest = cooldown
		}
	}
	return earliest
}

// codexAuthCapacityCooldown only describes capacity cooldowns. A quota, auth
// or unrelated model failure always keeps its ordinary admission behavior.
func (m *Manager) codexAuthCapacityCooldown(w *codexCapacityWait, auth *Auth, routeModel string, now time.Time) codexCapacityCooldown {
	models, pooled, _, _ := m.resolveExecutionModels(auth, routeModel, false)
	var earliest codexCapacityCooldown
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
		if state != nil && isCodexCapacityFailure(state.LastError) {
			if next.After(deadline) {
				deadline = next
			}
		} else if blocked {
			// A newer unrelated failure superseded the capacity cooldown.
			continue
		}
		if !deadline.IsZero() && (earliest.until.IsZero() || deadline.Before(earliest.until)) {
			earliest = codexCapacityCooldown{until: deadline, model: model}
		}
	}
	return earliest
}
