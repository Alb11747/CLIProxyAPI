package management

import (
	"encoding/json"
	"fmt"
)

// A renewed session window cannot restore access while the account's weekly
// quota is exhausted. Report the effective session availability and reset.
func constrainClaudeSessionUsage(body string) (string, error) {
	var usage map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &usage); err != nil {
		return "", fmt.Errorf("invalid Claude usage response: %w", err)
	}
	if len(usage["seven_day"]) == 0 || len(usage["five_hour"]) == 0 {
		return body, nil
	}
	var weekly struct {
		Utilization float64         `json:"utilization"`
		ResetsAt    json.RawMessage `json:"resets_at"`
	}
	if err := json.Unmarshal(usage["seven_day"], &weekly); err != nil {
		return "", fmt.Errorf("invalid Claude weekly usage: %w", err)
	}
	if weekly.Utilization < 100 {
		return body, nil
	}
	var session map[string]json.RawMessage
	if err := json.Unmarshal(usage["five_hour"], &session); err != nil {
		return "", fmt.Errorf("invalid Claude session usage: %w", err)
	}
	if session == nil {
		return body, nil
	}
	reset := weekly.ResetsAt
	if len(reset) == 0 {
		reset = json.RawMessage(`null`)
	}
	session["utilization"] = json.RawMessage(`100`)
	session["resets_at"] = reset
	var err error
	usage["five_hour"], err = json.Marshal(session)
	if err != nil {
		return "", fmt.Errorf("encode effective Claude session usage: %w", err)
	}
	if raw := usage["limits"]; len(raw) != 0 {
		var limits []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &limits); err != nil {
			return "", fmt.Errorf("invalid Claude usage limits: %w", err)
		}
		for _, limit := range limits {
			if string(limit["kind"]) == `"session"` {
				limit["percent"] = json.RawMessage(`100`)
				limit["resets_at"] = reset
				limit["severity"] = json.RawMessage(`"critical"`)
				limit["is_active"] = json.RawMessage(`true`)
			}
		}
		usage["limits"], err = json.Marshal(limits)
		if err != nil {
			return "", fmt.Errorf("encode effective Claude usage limits: %w", err)
		}
	}
	encoded, err := json.Marshal(usage)
	if err != nil {
		return "", fmt.Errorf("encode effective Claude usage: %w", err)
	}
	return string(encoded), nil
}
