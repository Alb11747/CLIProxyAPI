package auth

import (
	"fmt"
	"net/http"
	"time"
)

// SubscriptionEndMetadataKey is owned by the quota router's explicit end declarations.
const SubscriptionEndMetadataKey = "quota_router_subscription_ends_at"

// SubscriptionEnd reads a declared subscription deadline, not an OAuth token expiry.
func SubscriptionEnd(auth *Auth) time.Time {
	if auth == nil {
		return time.Time{}
	}
	raw, _ := auth.Metadata[SubscriptionEndMetadataKey].(string)
	end, _ := time.Parse(time.RFC3339Nano, raw)
	return end
}

// Exclude ended subscriptions before counting the active pool's quota cooldowns.
func subscriptionEligibleAuths(auths []*Auth, now time.Time) ([]*Auth, error) {
	var active []*Auth
	var endedAt time.Time
	for index, candidate := range auths {
		end := SubscriptionEnd(candidate)
		if !end.IsZero() && !end.After(now) {
			if active == nil {
				active = append(make([]*Auth, 0, len(auths)), auths[:index]...)
			}
			if endedAt.IsZero() || end.Before(endedAt) {
				endedAt = end
			}
			continue
		}
		if active != nil {
			active = append(active, candidate)
		}
	}
	if endedAt.IsZero() {
		return auths, nil
	}
	if len(active) == 0 {
		return nil, &Error{Code: "subscription_ended", HTTPStatus: http.StatusForbidden,
			Message: fmt.Sprintf("All eligible subscription accounts ended; subscription ended at %s", endedAt.UTC().Format(time.RFC3339))}
	}
	return active, nil
}

func cooldownSubscriptionEnd(auths []*Auth, resetAt time.Time) time.Time {
	for _, candidate := range auths {
		if end := SubscriptionEnd(candidate); !end.IsZero() && end.Equal(resetAt) {
			return end
		}
	}
	return time.Time{}
}
