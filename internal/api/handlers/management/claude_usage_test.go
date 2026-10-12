package management

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestClaudeWeeklyExhaustionConstrainsSession(t *testing.T) {
	const body = `{"five_hour":{"utilization":0,"resets_at":null,"remaining_dollars":null},"seven_day":{"utilization":100,"resets_at":"2026-10-13T22:00:00Z"},"limits":[{"kind":"session","percent":0,"resets_at":null,"severity":"normal","is_active":false},{"kind":"weekly_all","percent":100},{"kind":"weekly_scoped","percent":25}],"extra_usage":{"is_enabled":false},"future_field":9007199254740993}`
	got, err := constrainClaudeSessionUsage(body)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Session struct {
			Utilization float64 `json:"utilization"`
			Reset       string  `json:"resets_at"`
		} `json:"five_hour"`
		Limits []struct {
			Percent  float64 `json:"percent"`
			Reset    string  `json:"resets_at"`
			Severity string  `json:"severity"`
			Active   bool    `json:"is_active"`
		} `json:"limits"`
		Future json.Number `json:"future_field"`
	}
	if err := json.Unmarshal([]byte(got), &result); err != nil {
		t.Fatal(err)
	}
	if result.Session.Utilization != 100 || result.Session.Reset != "2026-10-13T22:00:00Z" {
		t.Fatalf("session does not reflect weekly exhaustion: %+v", result.Session)
	}
	if result.Limits[0].Percent != 100 || result.Limits[0].Reset != result.Session.Reset || result.Limits[0].Severity != "critical" || !result.Limits[0].Active {
		t.Fatalf("session limit disagrees with effective window: %+v", result.Limits[0])
	}
	if result.Limits[1].Percent != 100 || result.Limits[2].Percent != 25 || result.Future.String() != "9007199254740993" {
		t.Fatal("unrelated usage fields changed")
	}
	if !strings.Contains(got, `"remaining_dollars":null`) || !strings.Contains(got, `"extra_usage":{"is_enabled":false}`) {
		t.Fatal("provider fields were lost")
	}
}

func TestClaudeSessionUsageKeepsAvailableAndUnknownWindows(t *testing.T) {
	for _, body := range []string{
		`{"five_hour":{"utilization":38,"resets_at":"session"},"seven_day":{"utilization":99.9,"resets_at":"weekly"}}`,
		`{"five_hour":{"utilization":100,"resets_at":"session"},"seven_day":{"utilization":13}}`,
		`{"five_hour":{"utilization":0},"seven_day":null}`,
		`{"five_hour":null,"seven_day":{"utilization":100}}`,
		`{"seven_day":{"utilization":100}}`,
	} {
		got, err := constrainClaudeSessionUsage(body)
		if err != nil || got != body {
			t.Fatalf("unblocked or unknown window changed: %s, %v", got, err)
		}
	}
}

func TestClaudeWeeklyExhaustionWithoutKnownReset(t *testing.T) {
	for _, weekly := range []string{`{"utilization":100}`, `{"utilization":101,"resets_at":null}`} {
		got, err := constrainClaudeSessionUsage(`{"five_hour":{"utilization":50,"resets_at":"session"},"seven_day":` + weekly + `}`)
		if err != nil || !strings.Contains(got, `"resets_at":null,"utilization":100`) {
			t.Fatalf("exhausted window should have no invented reset: %s, %v", got, err)
		}
	}
}

func TestClaudeInvalidUsageIsReported(t *testing.T) {
	if _, err := constrainClaudeSessionUsage(`{"five_hour":`); err == nil {
		t.Fatal("malformed provider response was hidden")
	}
}
