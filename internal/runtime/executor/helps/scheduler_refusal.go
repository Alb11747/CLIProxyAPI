package helps

import (
	"context"
	"net/http"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// RefusalRetryError replaces a refusal for the subscription when the scheduler plugin
// wants the client to repeat the request. It doesn't wrap the refusal: no cooldown for
// the credential, no other credential and no Retry-After, because Claude Code would
// wait for that long.
type RefusalRetryError struct{}

func (RefusalRetryError) Error() string {
	return "the usage limit of this account may be reset right now, retry the request"
}

// StatusCode returns the status that Claude Code retries by itself for some minutes.
func (RefusalRetryError) StatusCode() int { return http.StatusServiceUnavailable }

// IsRequestScoped keeps the credential free of a cooldown.
func (RefusalRetryError) IsRequestScoped() bool { return true }

// IsRequestStop keeps the request from going to another credential.
func (RefusalRetryError) IsRequestStop() bool { return true }

// ClaudeRefusalRetry asks the scheduler plugin about a Claude response that refuses the
// request because a usage window of the subscription is used up. It returns nil for any
// other response and if the refusal stands.
func ClaudeRefusalRetry(ctx context.Context, auth *cliproxyauth.Auth, opts cliproxyexecutor.Options, status int, limits http.Header) error {
	if auth == nil || opts.RetryRefusal == nil || status != http.StatusTooManyRequests || !ClaudeHeadersIndicateUnifiedRateLimitRejection(limits) {
		return nil
	}
	if !opts.RetryRefusal(ctx, pluginapi.SchedulerRefusalRequest{
		Provider:  auth.Provider,
		AuthID:    auth.ID,
		RequestID: cliproxyexecutor.RequestExecutionID(ctx),
		Attempt:   cliproxyexecutor.SelectionAttempt(ctx),
		Headers:   limits,
	}) {
		return nil
	}
	return RefusalRetryError{}
}
