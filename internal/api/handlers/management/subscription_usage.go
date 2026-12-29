package management

import (
	"strings"

	"github.com/MoeForge/moego/json"
)

// codexRateLimit is one limit of the Codex usage endpoint.
type codexRateLimit struct {
	Allowed      bool  `json:"allowed"`
	LimitReached *bool `json:"limit_reached"`
}

func (l codexRateLimit) available() bool {
	return l.Allowed && l.LimitReached != nil && !*l.LimitReached
}

// subscriptionUsageAvailable returns the limits that a usage reading proves
// available. Additional Codex limits without that proof are kept as false, so
// recovery can tell them from limits the reading does not mention.
func subscriptionUsageAvailable(provider, endpoint string, body []byte) map[string]bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex":
		if endpoint != "https://chatgpt.com/backend-api/wham/usage" {
			return nil
		}
		var response struct {
			RateLimit            codexRateLimit `json:"rate_limit"`
			AdditionalRateLimits []struct {
				LimitName      string         `json:"limit_name"`
				MeteredFeature string         `json:"metered_feature"`
				RateLimit      codexRateLimit `json:"rate_limit"`
			} `json:"additional_rate_limits"`
		}
		if json.Unmarshal(body, &response) != nil {
			return nil
		}
		available := make(map[string]bool)
		if response.RateLimit.available() {
			available["plan"] = true
		}
		for _, limit := range response.AdditionalRateLimits {
			// A cooldown can name its limit either way, and an unnamed limit
			// still counts for a cooldown that recorded none.
			for _, name := range []string{limit.MeteredFeature, limit.LimitName} {
				name = strings.ToLower(strings.TrimSpace(name))
				if previous, seen := available[name]; !seen || previous {
					available[name] = limit.RateLimit.available()
				}
			}
		}
		return available
	case "claude":
		if endpoint != "https://api.anthropic.com/api/oauth/usage" {
			return nil
		}
		// Unrelated payload fields can be arrays or strings on this endpoint.
		var fields map[string]json.RawMessage
		if json.Unmarshal(body, &fields) != nil {
			return nil
		}
		available := make(map[string]bool)
		for field, raw := range fields {
			window := ""
			switch {
			case field == "five_hour":
				window = "5h"
			case field == "seven_day":
				window = "7d"
			case strings.HasPrefix(field, "seven_day_"):
				window = strings.Replace(field, "seven_day_", "7d_", 1)
			}
			if window == "" {
				continue
			}
			var reading struct {
				Utilization *float64 `json:"utilization"`
			}
			if json.Unmarshal(raw, &reading) == nil && reading.Utilization != nil &&
				*reading.Utilization >= 0 && *reading.Utilization < 100 {
				available[window] = true
			}
		}
		return available
	}
	return nil
}
