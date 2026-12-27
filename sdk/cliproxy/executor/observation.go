package executor

import (
	"context"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexfunding"
	"sync/atomic"
)

type requestExecutionIDKey struct{}
type selectionAttemptCounterKey struct{}
type selectionAttemptKey struct{}

// WithRequestExecutionID attaches the host lifecycle ID, independently of usage
// reporter IDs and long-lived execution session IDs. A new lifecycle starts its
// own selection counter even when it inherits a parent execution context.
func WithRequestExecutionID(ctx context.Context, requestID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(codexfunding.NewLifecycle(ctx), selectionAttemptCounterKey{}, &atomic.Int64{})
	ctx = context.WithValue(ctx, selectionAttemptKey{}, 0)
	return context.WithValue(ctx, requestExecutionIDKey{}, requestID)
}

// RequestExecutionID returns the lifecycle ID, or empty for callers without one.
func RequestExecutionID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(requestExecutionIDKey{}).(string)
	return id
}

// WithSelectionAttemptTracker shares an ordinal across credential selections,
// including retry rounds. Existing trackers survive stream bootstrap retries.
func WithSelectionAttemptTracker(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(selectionAttemptCounterKey{}).(*atomic.Int64); ok {
		return ctx
	}
	return context.WithValue(codexfunding.NewLifecycle(ctx), selectionAttemptCounterKey{}, &atomic.Int64{})
}

// NextSelectionAttempt snapshots a one-based credential-selection ordinal.
// Transport retries and model fallbacks within that selection retain the ordinal.
func NextSelectionAttempt(ctx context.Context) context.Context {
	ctx = WithSelectionAttemptTracker(ctx)
	counter := ctx.Value(selectionAttemptCounterKey{}).(*atomic.Int64)
	return codexfunding.NewSelection(context.WithValue(ctx, selectionAttemptKey{}, int(counter.Add(1))))
}

// SelectionAttempt returns zero when no credential selection has been observed.
func SelectionAttempt(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	attempt, _ := ctx.Value(selectionAttemptKey{}).(int)
	return attempt
}
