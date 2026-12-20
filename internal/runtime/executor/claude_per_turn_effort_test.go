package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

// perTurnEffortConversation builds a Claude Code gateway-mode body after the
// given number of completed turns: user, system, then per turn assistant
// (with thinking), user, system. The newest system message carries the cache
// marker as a block array; older ones are plain strings, as Claude Code sends.
func perTurnEffortConversation(model, effort string, completedTurns int) []byte {
	messages := []string{`{"role":"user","content":[{"type":"text","text":"first prompt N-1"}]}`}
	systemCount := completedTurns + 1
	for i := 0; i < systemCount; i++ {
		text := fmt.Sprintf("turn %d reminder", i)
		if i == systemCount-1 {
			messages = append(messages, fmt.Sprintf(`{"role":"system","content":[{"type":"text","text":%q,"cache_control":{"type":"ephemeral","ttl":"1h"}}]}`, text))
		} else {
			messages = append(messages, fmt.Sprintf(`{"role":"system","content":%q}`, text))
		}
		if i < completedTurns {
			messages = append(messages,
				fmt.Sprintf(`{"role":"assistant","content":[{"type":"thinking","thinking":"t%d","signature":"s%d"},{"type":"text","text":"a%d"}]}`, i, i, i),
				fmt.Sprintf(`{"role":"user","content":[{"type":"text","text":"prompt %d"}]}`, i+1))
		}
	}
	return []byte(fmt.Sprintf(`{"model":%q,"metadata":{"user_id":"session-a"},"thinking":{"type":"adaptive"},"output_config":{"effort":%q},"messages":[%s]}`,
		model, effort, strings.Join(messages, ",")))
}

func perTurnEffortDirectives(body []byte) map[int]string {
	out := map[int]string{}
	for i, msg := range gjson.GetBytes(body, "messages").Array() {
		if effort := msg.Get("output_config.effort"); effort.Exists() {
			out[i] = effort.String()
		}
	}
	return out
}

func assertPerTurnEffortDirectives(t *testing.T, body []byte, want map[int]string) {
	t.Helper()
	got := perTurnEffortDirectives(body)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("directives = %v, want %v", got, want)
	}
	if top := gjson.GetBytes(body, "output_config.effort").String(); len(want) > 0 {
		last, lastIndex := "", -1
		for i, effort := range want {
			if i > lastIndex {
				last, lastIndex = effort, i
			}
		}
		if last != top {
			t.Fatalf("latest directive %q differs from top-level effort %q", last, top)
		}
	}
}

func TestApplyClaudePerTurnEffort_MatchesNativeGatewayOffPlacement(t *testing.T) {
	store := newClaudePerTurnEffortStore(time.Now)
	model := "claude-haiku-5-5"
	// Native Claude Code 2.1.325 with CLAUDE_CODE_USE_GATEWAY=0, efforts H,H,H,M,H,H,M:
	// directives at 1:H, then only where the effort changes.
	steps := []struct {
		effort string
		want   map[int]string
	}{
		{"high", map[int]string{1: "high"}},
		{"high", map[int]string{1: "high"}},
		{"high", map[int]string{1: "high"}},
		{"medium", map[int]string{1: "high", 10: "medium"}},
		{"high", map[int]string{1: "high", 10: "medium", 13: "high"}},
		{"high", map[int]string{1: "high", 10: "medium", 13: "high"}},
		{"medium", map[int]string{1: "high", 10: "medium", 13: "high", 19: "medium"}},
	}
	for turn, step := range steps {
		out := applyClaudePerTurnEffort(store, "session-a", perTurnEffortConversation(model, step.effort, turn))
		assertPerTurnEffortDirectives(t, out, step.want)
		if got := gjson.GetBytes(out, "output_config.effort").String(); got != step.effort {
			t.Fatalf("turn %d top-level effort = %q, want unchanged %q", turn, got, step.effort)
		}
	}
}

func TestApplyClaudePerTurnEffort_RetryWithChangedEffortReplacesLatestMark(t *testing.T) {
	store := newClaudePerTurnEffortStore(time.Now)
	applyClaudePerTurnEffort(store, "s", perTurnEffortConversation("claude-opus-5-5", "high", 0))
	applyClaudePerTurnEffort(store, "s", perTurnEffortConversation("claude-opus-5-5", "high", 1))
	out := applyClaudePerTurnEffort(store, "s", perTurnEffortConversation("claude-opus-5-5", "medium", 1))
	assertPerTurnEffortDirectives(t, out, map[int]string{1: "high", 4: "medium"})
	out = applyClaudePerTurnEffort(store, "s", perTurnEffortConversation("claude-opus-5-5", "high", 1))
	assertPerTurnEffortDirectives(t, out, map[int]string{1: "high", 4: "high"})
}

func TestApplyClaudePerTurnEffort_RewrittenHistoryDropsStaleMarks(t *testing.T) {
	store := newClaudePerTurnEffortStore(time.Now)
	applyClaudePerTurnEffort(store, "s", perTurnEffortConversation("claude-haiku-5-5", "high", 0))
	applyClaudePerTurnEffort(store, "s", perTurnEffortConversation("claude-haiku-5-5", "medium", 1))
	// The conversation is rewound and the reminder that carried the medium mark
	// now differs, so the mark moves to the latest system message.
	body := perTurnEffortConversation("claude-haiku-5-5", "medium", 2)
	body = []byte(strings.Replace(string(body), "turn 1 reminder", "edited reminder", 1))
	out := applyClaudePerTurnEffort(store, "s", body)
	assertPerTurnEffortDirectives(t, out, map[int]string{1: "high", 7: "medium"})
}

func TestApplyClaudePerTurnEffort_LostStateRestartsAtLatestSystemMessage(t *testing.T) {
	store := newClaudePerTurnEffortStore(time.Now)
	out := applyClaudePerTurnEffort(store, "s", perTurnEffortConversation("claude-sonnet-5-5", "medium", 2))
	assertPerTurnEffortDirectives(t, out, map[int]string{7: "medium"})
}

func TestApplyClaudePerTurnEffort_ConversationsAreIsolated(t *testing.T) {
	store := newClaudePerTurnEffortStore(time.Now)
	applyClaudePerTurnEffort(store, "session-a", perTurnEffortConversation("claude-haiku-5-5", "high", 0))
	out := applyClaudePerTurnEffort(store, "session-b", perTurnEffortConversation("claude-haiku-5-5", "medium", 1))
	assertPerTurnEffortDirectives(t, out, map[int]string{4: "medium"})
}

func TestApplyClaudePerTurnEffort_ExpiredStateIsForgotten(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	store := newClaudePerTurnEffortStore(func() time.Time { return now })
	applyClaudePerTurnEffort(store, "s", perTurnEffortConversation("claude-haiku-5-5", "high", 0))
	now = now.Add(claudePerTurnEffortTTL)
	out := applyClaudePerTurnEffort(store, "s", perTurnEffortConversation("claude-haiku-5-5", "medium", 1))
	assertPerTurnEffortDirectives(t, out, map[int]string{4: "medium"})
}

func TestApplyClaudePerTurnEffort_LeavesIneligibleBodiesUnchanged(t *testing.T) {
	cases := map[string][]byte{
		"unverified model": perTurnEffortConversation("claude-sonnet-4-6", "high", 0),
		"no effort":        []byte(`{"model":"claude-haiku-5-5","messages":[{"role":"user","content":"x"},{"role":"system","content":"r"}]}`),
		"no system":        []byte(`{"model":"claude-haiku-5-5","output_config":{"effort":"high"},"messages":[{"role":"user","content":"x"}]}`),
		"caller-owned":     []byte(`{"model":"claude-haiku-5-5","output_config":{"effort":"medium"},"messages":[{"role":"user","content":"x"},{"role":"system","content":"r","output_config":{"effort":"high"}}]}`),
	}
	for name, body := range cases {
		store := newClaudePerTurnEffortStore(time.Now)
		if out := applyClaudePerTurnEffort(store, "s", body); string(out) != string(body) {
			t.Fatalf("%s: body changed\n got: %s\nwant: %s", name, out, body)
		}
		if len(store.entries) != 0 {
			t.Fatalf("%s: stored state for an ineligible body", name)
		}
	}
}

func TestClaudePerTurnEffortStore_BoundsEntries(t *testing.T) {
	store := newClaudePerTurnEffortStore(time.Now)
	for i := 0; i < claudePerTurnEffortMaxEntries+10; i++ {
		store.store(fmt.Sprint(i), []claudePerTurnEffortMark{{index: 1, effort: "high"}})
	}
	if n := len(store.entries); n > claudePerTurnEffortMaxEntries {
		t.Fatalf("store holds %d entries, want at most %d", n, claudePerTurnEffortMaxEntries)
	}
}

// End to end through the executor on api.anthropic.com: the toggle controls the
// directives, the top-level effort is unchanged, and per-turn-control travels.
func TestClaudeExecutor_PerTurnEffortToggle(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, enabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/enabled=%t", stream, enabled), func(t *testing.T) {
				var bodies [][]byte
				var betas []string
				transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					body, errRead := io.ReadAll(req.Body)
					if errRead != nil {
						t.Fatal(errRead)
					}
					bodies = append(bodies, body)
					betas = append(betas, strings.Join(helps.HeaderValuesCaseInsensitive(req.Header, "Anthropic-Beta"), ","))
					if stream {
						return &http.Response{StatusCode: http.StatusOK, Request: req,
							Header: http.Header{"Content-Type": []string{"text/event-stream"}},
							Body:   io.NopCloser(strings.NewReader("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))}, nil
					}
					return &http.Response{StatusCode: http.StatusOK, Request: req,
						Header: http.Header{"Content-Type": []string{"application/json"}},
						Body: io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5",` +
							`"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))}, nil
				})
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
				cfg := &config.Config{}
				cfg.Claude.PerTurnEffort = enabled
				executor := NewClaudeExecutor(cfg)
				auth := &cliproxyauth.Auth{ID: fmt.Sprintf("per-turn-%t-%t", stream, enabled),
					Attributes: map[string]string{"api_key": "sk-ant-oat-per-turn-effort"}, Metadata: claudeOAuthTestMetadata()}
				headers := http.Header{
					"User-Agent":     {"claude-cli/2.1.325 (external, sdk-ts)"},
					"X-App":          {"cli"},
					"Anthropic-Beta": {"claude-code-20250219,interleaved-thinking-2025-05-14,effort-2025-11-24"},
				}
				// A unique session per subtest keeps the shared store from leaking between runs.
				session := fmt.Sprintf("toggle-%t-%t-%d", stream, enabled, time.Now().UnixNano())
				for turn, effort := range []string{"high", "high", "medium"} {
					payload := perTurnEffortConversation("claude-haiku-5-5", effort, turn)
					payload = []byte(strings.Replace(string(payload), `"session-a"`, fmt.Sprintf("%q", session), 1))
					req := cliproxyexecutor.Request{Model: "claude-haiku-5-5", Payload: payload}
					opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Headers: headers}
					if stream {
						result, err := executor.ExecuteStream(ctx, auth, req, opts)
						if err != nil {
							t.Fatalf("ExecuteStream() error = %v", err)
						}
						for range result.Chunks {
						}
					} else if _, err := executor.Execute(ctx, auth, req, opts); err != nil {
						t.Fatalf("Execute() error = %v", err)
					}
				}
				if len(bodies) != 3 {
					t.Fatalf("upstream requests = %d, want 3", len(bodies))
				}
				final := bodies[2]
				if got := gjson.GetBytes(final, "output_config.effort").String(); got != "medium" {
					t.Fatalf("top-level effort = %q, want medium", got)
				}
				if !enabled {
					assertPerTurnEffortDirectives(t, final, map[int]string{})
					// The base CLI profile also uses this beta independently of per-message directives.
					if strings.Contains(betas[2], claudePerTurnControlBeta) != claudeIncludePerTurnControl(final, nil) {
						t.Fatalf("disabled toggle changed native %s: %q", claudePerTurnControlBeta, betas[2])
					}
					return
				}
				assertPerTurnEffortDirectives(t, bodies[0], map[int]string{1: "high"})
				assertPerTurnEffortDirectives(t, final, map[int]string{1: "high", 7: "medium"})
				for i, beta := range betas {
					if !strings.Contains(beta, claudePerTurnControlBeta) {
						t.Fatalf("request %d Anthropic-Beta = %q, want %s", i, beta, claudePerTurnControlBeta)
					}
				}
			})
		}
	}
}

func TestApplyClaudePerTurnEffort_SideRequestOnAnotherModelKeepsMainRecord(t *testing.T) {
	store := newClaudePerTurnEffortStore(time.Now)
	applyClaudePerTurnEffort(store, "s", perTurnEffortConversation("claude-opus-5-5", "high", 0))
	applyClaudePerTurnEffort(store, "s", perTurnEffortConversation("claude-haiku-5-5", "low", 1))
	out := applyClaudePerTurnEffort(store, "s", perTurnEffortConversation("claude-opus-5-5", "high", 2))
	assertPerTurnEffortDirectives(t, out, map[int]string{1: "high"})
}

func TestApplyClaudePerTurnEffort_RequiresCallerSession(t *testing.T) {
	store := newClaudePerTurnEffortStore(time.Now)
	body := perTurnEffortConversation("claude-haiku-5-5", "high", 0)
	if out := applyClaudePerTurnEffort(store, "", body); string(out) != string(body) {
		t.Fatalf("body without caller session changed: %s", out)
	}
}

func TestWithClaudePerTurnControlBeta_UsesNativeSlot(t *testing.T) {
	cases := map[string]string{
		"a," + claudeMidConvSystemBeta + "," + claudeMidConvToolChangesBeta + ",z": "a," + claudeMidConvSystemBeta + "," + claudePerTurnControlBeta + "," + claudeMidConvToolChangesBeta + ",z",
		"a," + claudeMidConvToolChangesBeta + ",z":                                 "a," + claudePerTurnControlBeta + "," + claudeMidConvToolChangesBeta + ",z",
		"a,z":                           "a,z," + claudePerTurnControlBeta,
		"":                              claudePerTurnControlBeta,
		"a," + claudePerTurnControlBeta: "a," + claudePerTurnControlBeta,
	}
	for in, want := range cases {
		if got := withClaudePerTurnControlBeta(in); got != want {
			t.Fatalf("withClaudePerTurnControlBeta(%q) = %q, want %q", in, got, want)
		}
	}
}

// With the setting off, a caller's own per-message effort keeps its exact
// header; with it on, the beta is added for that body on Anthropic.
func TestApplyClaudeHeaders_PerTurnControlFollowsSetting(t *testing.T) {
	incomingBetas := "claude-code-20250219,interleaved-thinking-2025-05-14,effort-2025-11-24"
	body := []byte(`{"model":"claude-sonnet-5-5","output_config":{"effort":"high"},"messages":[{"role":"user","content":"x"},{"role":"system","content":"r","output_config":{"effort":"high"}}]}`)
	for _, enabled := range []bool{false, true} {
		incoming := http.Header{}
		incoming.Set("Anthropic-Beta", incomingBetas)
		cfg := &config.Config{}
		cfg.Claude.PerTurnEffort = enabled
		auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "key-passthrough"}}
		req := newClaudeHeaderTestRequest(t, nil)
		if err := applyClaudeHeaders(req, auth, "key-passthrough", false, nil, body, cfg, incoming, true); err != nil {
			t.Fatalf("applyClaudeHeaders() error = %v", err)
		}
		got := strings.Join(helps.HeaderValuesCaseInsensitive(req.Header, "Anthropic-Beta"), ",")
		want := incomingBetas
		if enabled {
			want += "," + claudePerTurnControlBeta
		}
		if got != want {
			t.Fatalf("enabled=%t Anthropic-Beta = %q, want %q", enabled, got, want)
		}
	}
}
