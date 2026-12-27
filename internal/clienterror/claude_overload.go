package clienterror

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// IsClaudeOverload recognizes Anthropic's dedicated overload status or the
// native error type on a server error. Rate-limit responses have their own policy.
func IsClaudeOverload(status int, body string) bool {
	return status == 529 || (status >= 500 && status < 600 && gjson.Valid(body) &&
		gjson.Get(body, "error.type").String() == "overloaded_error")
}

// ClaudeOverloadRetryAfter reads only one valid HTTP Retry-After value.
func ClaudeOverloadRetryAfter(headers http.Header, now time.Time) *time.Duration {
	var raw string
	var found bool
	for name, values := range headers {
		if !strings.EqualFold(name, "Retry-After") {
			continue
		}
		if found || len(values) != 1 {
			return nil
		}
		raw, found = strings.TrimSpace(values[0]), true
	}
	if seconds, err := strconv.ParseUint(raw, 10, 64); err == nil {
		delay := time.Duration(min(seconds, uint64(math.MaxInt64/int64(time.Second)))) * time.Second
		return &delay
	}
	if deadline, err := http.ParseTime(raw); err == nil {
		delay := max(0, deadline.Sub(now))
		return &delay
	}
	return nil
}
