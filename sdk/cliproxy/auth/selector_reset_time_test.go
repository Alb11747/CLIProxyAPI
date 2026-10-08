package auth

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

func TestModelCooldownErrorReportsEarliestClaudeReset(t *testing.T) {
	t.Parallel()
	now := time.Now()
	const model = "claude-opus-5-5"
	auths := []*Auth{}
	for _, delay := range []time.Duration{3 * time.Hour, 20 * time.Minute} {
		next := now.Add(delay)
		auths = append(auths, &Auth{
			Provider: "claude",
			ModelStates: map[string]*ModelState{
				model: {
					Unavailable:    true,
					NextRetryAfter: next,
					Quota:          QuotaState{Exceeded: true, NextRecoverAt: next},
				},
			},
		})
	}
	_, err := getAvailableAuths(auths, "claude", model, now)
	var cooldown *modelCooldownError
	if !errors.As(err, &cooldown) {
		t.Fatalf("error = %v, want model cooldown", err)
	}
	if cooldown.resetIn != 20*time.Minute {
		t.Fatalf("reset delay = %s, want 20m", cooldown.resetIn)
	}
	body := cooldown.Error()
	resetAt, errParse := time.Parse(time.RFC3339, gjson.Get(body, "error.reset_at").String())
	if errParse != nil {
		t.Fatal(errParse)
	}
	if delta := resetAt.Sub(now.Add(20 * time.Minute)); delta < -time.Second || delta > time.Second {
		t.Fatalf("reset timestamp = %s, want earliest account reset %s", resetAt, now.Add(20*time.Minute))
	}
	message := gjson.Get(body, "error.message").String()
	if !strings.Contains(message, "earliest reset at "+cooldown.resetAt.Local().Format("2006-01-02 15:04:05 MST")) || !strings.Contains(message, "(in 20m0s)") {
		t.Fatalf("visible message omits reset: %s", message)
	}
	if got := cooldown.Headers().Get("Retry-After"); got != "1200" {
		t.Fatalf("Retry-After = %s, want 1200", got)
	}
}

func TestModelCooldownResetSurvivesRenderingAndModelRestore(t *testing.T) {
	t.Parallel()
	cause := errors.New("rate_limit_error: account limit reached")
	err := newModelCooldownErrorWithCause("", "claude", time.Hour, cause)
	err.resetAt = time.Date(2026, time.October, 8, 10, 20, 0, 0, time.UTC)
	first := err.Error()
	if got := err.Error(); got != first {
		t.Fatalf("repeated rendering changed reset: %s != %s", got, first)
	}
	restored := restoreModelCooldownErrorModel(err, "claude-opus-5-5").(*modelCooldownError)
	if !restored.resetAt.Equal(err.resetAt) || !errors.Is(restored, cause) {
		t.Fatal("restoring model changed reset timestamp or lost upstream cause")
	}
	if gjson.Get(restored.Error(), "error.reset_at").String() != "2026-10-08T10:20:00Z" {
		t.Fatalf("restored reset = %s", restored.Error())
	}
}
