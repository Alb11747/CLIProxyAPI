package helps

import (
	"bytes"
	"net/http"
	"sort"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const (
	// claudeAnthropicVersion is the only Anthropic-Version Claude Code sends.
	claudeAnthropicVersion = "2023-06-01"
	// claudeDefaultStainlessTimeout is the X-Stainless-Timeout every measured
	// native helper sends. It is deliberately NOT read from
	// claude-header-defaults.timeout: applyClaudeHeaders routes a confirmed client
	// through misc.EnsureHeader, which prefers the incoming header and only falls
	// back to the configured value when the caller sent none. A confirmed helper
	// therefore always forwards its own 600, so comparing against the operator
	// value would make any non-600 configuration reject every genuine helper.
	claudeDefaultStainlessTimeout = "600"
)

var claudeCodeUserAgentPattern = regexp.MustCompile(`(?i)^claude-cli/`)

var claudeCodeSubclientByEntrypoint = map[string]string{
	"cli":                       "claude-code-cli",
	"mcp":                       "claude-code-mcp",
	"bench":                     "claude-code-bench",
	"sdk-cli":                   "claude-code-cli-sdk",
	"sdk-ts":                    "claude-code-sdk-ts",
	"t3-code":                   "claude-code-t3",
	"sdk-py":                    "claude-code-sdk-py",
	"claude-vscode":             "claude-code-vscode",
	"claude-code-github-action": "claude-code-gh-action",
	"local-agent":               "claude-local-agent",
	"local_agent":               "claude-local-agent",
	"claude-desktop":            "claude-desktop",
	"claude-desktop-3p":         "claude-desktop-3p",
	"remote":                    "claude-remote",
	"remote_baku":               "claude-remote-baku",
	"remote_cowork":             "claude-remote-cowork",
	"remote_trigger":            "claude-remote-trigger",
	"remote_desktop":            "claude-remote-desktop",
	"remote_mobile":             "claude-remote-mobile",
	"claude_in_slack":           "claude-in-slack",
	"claude-in-slack":           "claude-in-slack",
	"claude-in-teams":           "claude-in-teams",
	"claude-security":           "claude-security",
	"ssh-remote":                "claude-ssh-remote",
	"claude-coworker":           "claude-coworker",
	"claude-coworker-terminal":  "claude-coworker-terminal",
}

// Only product surfaces with verified 2.1.220+ wire behavior are eligible for
// pass-through by default. Other first-party-looking entrypoints are cloaked
// until their CPA-reachable request shape has been captured and reviewed, or
// until they are allowlisted in header-defaults.native-entrypoints.
var nativeClaudeEntrypoints = map[string]bool{
	"cli":     true,
	"sdk-cli": true,
	"sdk-ts":  true,
	// CLI 2.1.316 / Agent SDK 0.3.276 captured locally with T3's accurate entrypoint.
	"t3-code":       true,
	"claude-vscode": true,
}

func isNativeClaudeEntrypoint(entrypoint string, cfg *config.Config) bool {
	entrypoint = strings.ToLower(strings.TrimSpace(entrypoint))
	if entrypoint == "" {
		return false
	}
	if nativeClaudeEntrypoints[entrypoint] {
		return true
	}
	if cfg == nil {
		return false
	}
	for _, candidate := range cfg.ClaudeHeaderDefaults.NativeEntrypoints {
		if strings.EqualFold(strings.TrimSpace(candidate), entrypoint) {
			return true
		}
	}
	return false
}

func claudeSubclientForEntrypoint(entrypoint string, cfg *config.Config) string {
	entrypoint = strings.ToLower(strings.TrimSpace(entrypoint))
	if subclient := claudeCodeSubclientByEntrypoint[entrypoint]; subclient != "" {
		return subclient
	}
	if isNativeClaudeEntrypoint(entrypoint, cfg) {
		return "claude-code-" + entrypoint
	}
	return ""
}

type claudeCodeHelperShape uint8

const (
	claudeCodeHelperShapeNone claudeCodeHelperShape = iota
	claudeCodeHelperShapeMinimal
	claudeCodeHelperShapeStructured
	claudeCodeHelperShapeTitle280

	claudeCodeHelperModel = "claude-haiku-4-5-20251001"
)

// These are the exact beta sequences observed on markerless native Haiku
// helper requests. The first six are Claude Code 2.1.220. The last is the
// 2.1.280 title helper captured 2026-09-23: structured output, then
// server-side fallback, fallback credit, and cache diagnosis. Keeping the
// allowlist exact avoids turning the helper exception into a generic
// no-claude-code-beta bypass.
var measuredClaudeCodeHelperBetaProfiles = map[string]claudeCodeHelperShape{
	claudeCodeHelperBetaProfile(true):  claudeCodeHelperShapeMinimal,
	claudeCodeHelperBetaProfile(false): claudeCodeHelperShapeMinimal,
	claudeCodeHelperBetaProfile(true,
		"advisor-tool-2026-03-01",
		"structured-outputs-2025-12-15",
		"cache-diagnosis-2026-04-07",
	): claudeCodeHelperShapeStructured,
	claudeCodeHelperBetaProfile(true,
		"structured-outputs-2025-12-15",
		"fallback-credit-2026-06-01",
	): claudeCodeHelperShapeStructured,
	claudeCodeHelperBetaProfile(true,
		"structured-outputs-2025-12-15",
	): claudeCodeHelperShapeStructured,
	claudeCodeHelperBetaProfile(false,
		"structured-outputs-2025-12-15",
	): claudeCodeHelperShapeStructured,
	claudeCodeHelperBetaProfile(true,
		"structured-outputs-2025-12-15",
		"server-side-fallback-2026-06-01",
		"fallback-credit-2026-06-01",
		"cache-diagnosis-2026-04-07",
	): claudeCodeHelperShapeTitle280,
}

// ClaudeCodeRequestDetection records the strong signals and first-party
// subclient identity used to distinguish an official Claude Code request from
// a client that only copied its User-Agent.
type ClaudeCodeRequestDetection struct {
	Confirmed       bool
	ConfirmedShape  bool
	StrongSignals   bool
	NativeClient    bool
	XAppCLI         bool
	UserAgent       bool
	BetasPresent    bool
	MetadataUserID  bool
	HelperProfile   bool
	Entrypoint      string
	Subclient       string
	AgentSDKVersion string
}

// DetectClaudeCodeRequest first mirrors CCH's strong-signal contract, then
// applies CPA's native-client policy. Standard Messages requests require all
// four strong signals; count_tokens omits metadata.user_id. A separate narrow
// profile recognizes measured native Haiku helper requests that intentionally
// omit claude-code-20250219. Unverified entrypoints (such as generic sdk-py)
// remain unconfirmed by default and receive CLI cloaking unless cloak_mode is
// never or the entrypoint is allowlisted in header-defaults.native-entrypoints.
func DetectClaudeCodeRequest(headers http.Header, payload []byte, countTokens bool, configs ...*config.Config) ClaudeCodeRequestDetection {
	var cfg *config.Config
	if len(configs) > 0 {
		cfg = configs[0]
	}
	userAgent, validUserAgent := parseClaudeCodeUserAgent(headerValue(headers, "User-Agent"))
	entrypoint := userAgent.entrypoint
	subclient := claudeSubclientForEntrypoint(entrypoint, cfg)
	detection := ClaudeCodeRequestDetection{
		XAppCLI:         isNativeClaudeXApp(headerValue(headers, "X-App")),
		UserAgent:       validUserAgent && plausibleNativeClaudeVersion(userAgent.version, entrypoint, cfg),
		BetasPresent:    headerContainsClaudeCodeBeta(headers),
		Entrypoint:      entrypoint,
		Subclient:       subclient,
		AgentSDKVersion: userAgent.agentSDKVersion,
	}

	metadataUserID := ojson.GetBytesNoCopy(payload, "metadata.user_id")
	detection.MetadataUserID = metadataUserID.Exists() && metadataUserID.Type == ojson.String && isValidUserID(metadataUserID.String())
	detection.NativeClient = isNativeClaudeEntrypoint(entrypoint, cfg)
	standardSignals := detection.XAppCLI && detection.UserAgent && detection.BetasPresent && (countTokens || detection.MetadataUserID)
	// T3 has separately captured title, compaction and WebFetch profiles; other helpers stay restricted.
	measuredHelperEntrypoint := entrypoint != "t3-code"
	detection.HelperProfile = detection.NativeClient && matchesMeasuredClaudeCodeHelperProfile(headers, payload, countTokens, detection, cfg)
	detection.StrongSignals = standardSignals || detection.HelperProfile
	detection.Confirmed = detection.StrongSignals && detection.NativeClient
	detection.ConfirmedShape = detection.StrongSignals ||
		(measuredHelperEntrypoint && !countTokens && detection.XAppCLI && detection.UserAgent && detection.MetadataUserID &&
			subclient != "" &&
			measuredClaudeCodeHaiku55HelperSessionMatches(headers, payload) &&
			measuredClaudeCodeBillingAndIdentityMatch(payload, entrypoint))
	return detection
}

func matchesMeasuredClaudeCodeT3Helper317(headers http.Header, payload []byte, cfg *config.Config) bool {
	timeout := headerValue(headers, "X-Stainless-Timeout")
	if (timeout != claudeDefaultStainlessTimeout && timeout != "3600") ||
		!measuredClaudeCodeHelperTransportMatches(headers, cfg, timeout) ||
		!measuredClaudeCodeHaiku55HelperSessionMatches(headers, payload) ||
		!measuredClaudeCodeBillingAndIdentityMatch(payload, "t3-code") {
		return false
	}
	beta := normalizedClaudeBetaHeader(headers)
	if measuredClaudeCodeT3WebFetch353(payload, beta) {
		return true
	}
	if ojson.GetBytes(payload, "thinking").Exists() {
		switch beta {
		case "interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,thinking-token-count-2026-05-13,effort-2025-11-24":
			return measuredClaudeCodeT3CompactionBody317(payload, true)
		case "interleaved-thinking-2025-05-14,thinking-token-count-2026-05-13,effort-2025-11-24",
			"interleaved-thinking-2025-05-14,thinking-token-count-2026-05-13,tool-search-tool-2025-10-19,effort-2025-11-24",
			"interleaved-thinking-2025-05-14,per-turn-control-2026-07-01,thinking-token-count-2026-05-13,effort-2025-11-24",
			"interleaved-thinking-2025-05-14,per-turn-control-2026-07-01,thinking-token-count-2026-05-13,tool-search-tool-2025-10-19,effort-2025-11-24":
			return measuredClaudeCodeT3CompactionBody317(payload, false)
		default:
			return false
		}
	}
	switch beta {
	case "":
		if ojson.GetBytes(payload, "model").String() != claudeCodeHelperModel {
			return false
		}
	case "interleaved-thinking-2025-05-14,effort-2025-11-24",
		"interleaved-thinking-2025-05-14,thinking-token-count-2026-05-13,effort-2025-11-24",
		"interleaved-thinking-2025-05-14,per-turn-control-2026-07-01,thinking-token-count-2026-05-13,effort-2025-11-24",
		"interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,effort-2025-11-24,structured-outputs-2025-12-15",
		"interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,thinking-token-count-2026-05-13,effort-2025-11-24,structured-outputs-2025-12-15":
	default:
		return false
	}
	system := ojson.GetBytes(payload, "system")
	if len(system.Array()) != 3 || !strings.HasPrefix(system.Get("2.text").String(), "You are naming a coding session so the user can pick it out of a long list of sessions.") {
		return false
	}
	for _, block := range system.Array() {
		if !claudeJSONObjectHasKeys([]byte(block.Raw), []string{"type", "text"}) || block.Get("type").String() != "text" {
			return false
		}
	}
	messages := ojson.GetBytes(payload, "messages")
	content := messages.Get("0.content")
	if !messages.IsArray() || len(messages.Array()) != 1 || messages.Get("0.role").String() != "user" ||
		!content.IsArray() || len(content.Array()) != 1 || content.Get("0.type").String() != "text" ||
		!strings.HasPrefix(content.Get("0.text").String(), "<session>\n") || !strings.Contains(content.Get("0.text").String(), "\n</session>\n\n") {
		return false
	}
	if tools := ojson.GetBytes(payload, "tools"); !tools.IsArray() || len(tools.Array()) != 0 {
		return false
	}
	if ojson.GetBytes(payload, "stream").Type != ojson.True {
		return false
	}
	keys := []string{"model", "messages", "system", "tools", "metadata", "max_tokens"}
	switch ojson.GetBytes(payload, "model").String() {
	case "claude-haiku-5-5":
		output := ojson.GetBytes(payload, "output_config")
		if ojson.GetBytes(payload, "max_tokens").Raw != "128000" || output.Get("effort").String() != "medium" {
			return false
		}
		if format := output.Get("format"); format.Exists() {
			if !claudeJSONObjectHasKeys([]byte(output.Raw), []string{"effort", "format"}) ||
				!measuredClaudeCodeHaiku55HelperBodyMatches(payload, "t3-code") {
				return false
			}
		} else if !claudeJSONObjectHasKeys([]byte(output.Raw), []string{"effort"}) {
			return false
		}
		keys = append(keys, "output_config", "stream")
	case claudeCodeHelperModel:
		if ojson.GetBytes(payload, "max_tokens").Raw != "32000" || ojson.GetBytes(payload, "temperature").Raw != "1" {
			return false
		}
		keys = append(keys, "temperature", "stream")
	default:
		return false
	}
	return claudeJSONObjectHasKeys(payload, keys)
}

// measuredClaudeCodeT3WebFetch353 recognizes the request in which WebFetch has
// Haiku 5.5 answer from a fetched page, captured from Claude Code 2.1.353 on
// 2026-12-22. The client repeats a refused request with fewer betas, so all four
// beta sequences are native. The body must equal the captured one except for the
// page text, and for the metadata and system texts, which the caller checks.
func measuredClaudeCodeT3WebFetch353(payload []byte, beta string) bool {
	switch beta {
	case "interleaved-thinking-2025-05-14,effort-2025-11-24",
		"interleaved-thinking-2025-05-14,per-turn-control-2026-07-01,effort-2025-11-24",
		"interleaved-thinking-2025-05-14,thinking-token-count-2026-05-13,effort-2025-11-24",
		"interleaved-thinking-2025-05-14,per-turn-control-2026-07-01,thinking-token-count-2026-05-13,effort-2025-11-24":
	default:
		return false
	}
	raw := func(path string) string { return ojson.GetBytes(payload, path).Raw }
	page, ok := strings.CutPrefix(ojson.GetBytes(payload, "messages.0.content.0.text").String(), "\nWeb page content:\n---\n")
	return ok && strings.Contains(page, "\n---\n\n") && json.Valid(payload) &&
		string(payload) == `{"model":"claude-haiku-5-5","messages":[{"role":"user","content":[{"type":"text","text":`+raw("messages.0.content.0.text")+
			`}]}],"system":[{"type":"text","text":`+raw("system.0.text")+`},{"type":"text","text":`+raw("system.1.text")+
			`}],"tools":[],"metadata":`+raw("metadata")+`,"max_tokens":128000,"output_config":{"effort":"medium"},"stream":true}`
}

func measuredClaudeCodeT3CompactionBody317(payload []byte, withContextManagement bool) bool {
	keys := []string{"model", "messages", "system", "tools", "metadata", "max_tokens", "thinking"}
	if withContextManagement {
		keys = append(keys, "context_management")
		edit := ojson.GetBytes(payload, "context_management.edits")
		if !edit.IsArray() || len(edit.Array()) != 1 || edit.Get("0.type").String() != "clear_thinking_20251015" || edit.Get("0.keep").String() != "all" {
			return false
		}
	}
	if !claudeJSONObjectHasKeys(payload, append(keys, "output_config", "stream")) ||
		ojson.GetBytes(payload, "model").String() != "claude-haiku-5-5" || ojson.GetBytes(payload, "max_tokens").Raw != "128000" ||
		ojson.GetBytes(payload, "stream").Type != ojson.True || !ojson.GetBytes(payload, "tools").IsArray() {
		return false
	}
	thinking := ojson.GetBytes(payload, "thinking")
	display := thinking.Get("display").String()
	output := ojson.GetBytes(payload, "output_config")
	if !claudeJSONObjectHasKeys([]byte(thinking.Raw), []string{"type", "display"}) || thinking.Get("type").String() != "adaptive" ||
		(display != "summarized" && display != "omitted") ||
		!claudeJSONObjectHasKeys([]byte(output.Raw), []string{"effort"}) {
		return false
	}
	switch output.Get("effort").String() { // the thread's own effort
	case "low", "medium", "high", "xhigh", "max":
	default:
		return false
	}
	messages := ojson.GetBytes(payload, "messages").Array()
	// 2.1.353 can add a system message after the prompt, such as the token budget or a changed effort.
	if n := len(messages); n > 0 && messages[n-1].Get("role").String() == "system" {
		messages = messages[:n-1]
	}
	if len(messages) < 3 {
		return false
	}
	last := messages[len(messages)-1]
	content := last.Get("content")
	if content.IsArray() {
		// Claude Code merges the prompt, as the last block, into a user message without an answer:
		// tool results, or a turn that failed or was interrupted.
		blocks := content.Array()
		if len(blocks) == 0 {
			return false
		}
		block := blocks[len(blocks)-1]
		blockKeys := []string{"type", "text"}
		if block.Get("cache_control").Exists() {
			blockKeys = append(blockKeys, "cache_control")
		}
		if block.Get("type").String() != "text" ||
			!claudeJSONObjectHasKeys([]byte(block.Raw), blockKeys) {
			return false
		}
		content = block.Get("text")
	}
	return last.Get("role").String() == "user" && content.Type == ojson.String &&
		strings.HasPrefix(content.String(), "CRITICAL: Respond with TEXT ONLY. Do NOT call any tools.\n\n") &&
		strings.Contains(content.String(), "Your task is to create a detailed summary") &&
		(strings.Contains(content.String(), "<analysis> block followed by a <summary> block.") ||
			strings.Contains(content.String(), "Your entire response must be plain text: a <summary> block.")) // 2.1.353 wording
}
func isNativeClaudeXApp(value string) bool {
	switch value {
	case "cli", "cli-bg":
		return true
	default:
		return false
	}
}

func claudeCodeHelperBetaProfile(redactThinking bool, trailing ...string) string {
	betas := []string{"oauth-2025-04-20", "interleaved-thinking-2025-05-14"}
	if redactThinking {
		betas = append(betas, "redact-thinking-2026-02-12")
	}
	betas = append(betas,
		"thinking-token-count-2026-05-13",
		"context-management-2025-06-27",
		"prompt-caching-scope-2026-01-05",
	)
	betas = append(betas, trailing...)
	return strings.Join(betas, ",")
}

func matchesMeasuredClaudeCodeHelperProfile(
	headers http.Header,
	payload []byte,
	countTokens bool,
	detection ClaudeCodeRequestDetection,
	cfg *config.Config,
) bool {
	if countTokens ||
		detection.BetasPresent ||
		!detection.XAppCLI ||
		!detection.UserAgent ||
		!detection.MetadataUserID {
		return false
	}

	if detection.Entrypoint == "t3-code" && matchesMeasuredClaudeCodeT3Helper317(headers, payload, cfg) {
		return true
	}
	if detection.Entrypoint == "cli" {
		shape := measuredClaudeCodeHelperBetaProfiles[normalizedClaudeBetaHeader(headers)]
		if shape != claudeCodeHelperShapeNone &&
			measuredClaudeCodeHelperBodyShape(payload) == shape &&
			measuredClaudeCodeHelperHeadersMatch(headers, cfg, shape) &&
			measuredClaudeCodeHelperSessionMatches(headers, payload) {
			return true
		}
	}
	return matchesMeasuredClaudeCodeHaiku55HelperProfile(headers, payload, detection, cfg)
}

func matchesMeasuredClaudeCodeHaiku55HelperProfile(
	headers http.Header,
	payload []byte,
	detection ClaudeCodeRequestDetection,
	cfg *config.Config,
) bool {
	if !detection.NativeClient || ojson.GetBytesNoCopy(payload, "model").String() != "claude-haiku-5-5" {
		return false
	}
	if !measuredClaudeCodeHaiku55HelperHeadersMatch(headers, cfg) {
		return false
	}
	if !measuredClaudeCodeHaiku55HelperSessionMatches(headers, payload) {
		return false
	}
	return measuredClaudeCodeHaiku55HelperBodyMatches(payload, detection.Entrypoint)
}

func measuredClaudeCodeHaiku55HelperHeadersMatch(headers http.Header, cfg *config.Config) bool {
	if !measuredClaudeCodeHelperTransportMatches(headers, cfg, claudeDefaultStainlessTimeout) {
		return false
	}
	betaHeader := normalizedClaudeBetaHeader(headers)
	return strings.Contains(betaHeader, "interleaved-thinking-2025-05-14") &&
		strings.Contains(betaHeader, "thinking-token-count-2026-05-13") &&
		strings.Contains(betaHeader, "context-management-2025-06-27")
}

func measuredClaudeCodeHelperTransportMatches(headers http.Header, cfg *config.Config, timeout string) bool {
	profile := defaultClaudeDeviceProfile(cfg)
	expected := map[string]string{
		"Accept":                  "application/json",
		"Content-Type":            "application/json",
		"X-Stainless-Lang":        "js",
		"X-Stainless-Runtime":     "node",
		"X-Stainless-Retry-Count": "0",
		"X-Stainless-Timeout":     timeout,
		"Anthropic-Version":       claudeAnthropicVersion,
		"Anthropic-Dangerous-Direct-Browser-Access": "true",
	}
	for name, want := range expected {
		if headerValue(headers, name) != want {
			return false
		}
	}
	for _, name := range []string{
		"X-Stainless-Package-Version",
		"X-Stainless-Runtime-Version",
		"X-Stainless-OS",
		"X-Stainless-Arch",
	} {
		if headerValue(headers, name) == "" {
			return false
		}
	}
	if !plausibleClaudeCodeUserAgent(headerValue(headers, "User-Agent"), cfg) ||
		!plausibleClaudePackageVersion(headerValue(headers, "X-Stainless-Package-Version"), profile.PackageVersion) ||
		!plausibleClaudeRuntimeVersion(headerValue(headers, "X-Stainless-Runtime-Version"), profile.RuntimeVersion) {
		return false
	}
	if headerValue(headers, "X-Stainless-Async") != "" {
		return false
	}
	if headerValue(headers, "Accept-Encoding") != "gzip, deflate, br, zstd" {
		return false
	}
	if requestID := headerValue(headers, "X-Client-Request-Id"); requestID != "" {
		if _, errRequestID := uuid.Parse(requestID); errRequestID != nil {
			return false
		}
	}
	return true
}

func measuredClaudeCodeHaiku55HelperSessionMatches(headers http.Header, payload []byte) bool {
	metadata := ojson.GetBytesNoCopy(payload, "metadata")
	if !metadata.IsObject() || !claudeJSONObjectHasKeys([]byte(metadata.Raw), []string{"user_id"}) {
		return false
	}
	userID := metadata.Get("user_id")
	if userID.Type != ojson.String || !isValidUserID(userID.String()) {
		return false
	}
	var identityMap map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal([]byte(userID.String()), &identityMap); errUnmarshal != nil {
		return false
	}
	for key, raw := range identityMap {
		switch key {
		case "device_id", "account_uuid", "session_id", "parent_session_id", "cc_entrypoint":
			if key == "cc_entrypoint" {
				var entrypoint string
				if errUnmarshal := json.Unmarshal(raw, &entrypoint); errUnmarshal != nil || entrypoint == "" {
					return false
				}
				uaEntrypoint, _ := parseClaudeCodeUserAgentDetails(headerValue(headers, "User-Agent"))
				if entrypoint != uaEntrypoint {
					return false
				}
			}
		default:
			return false
		}
	}
	if len(identityMap) < 3 {
		return false
	}
	return headerValue(headers, ClaudeCodeSessionHeader) == ojson.GetBytesNoCopy([]byte(userID.String()), "session_id").String()
}

func measuredClaudeCodeHaiku55HelperBodyMatches(payload []byte, entrypoint string) bool {
	if ojson.GetBytesNoCopy(payload, "max_tokens").Type != ojson.Number {
		return false
	}
	messages := ojson.GetBytesNoCopy(payload, "messages")
	if !messages.IsArray() || len(messages.Array()) != 1 || messages.Get("0.role").String() != "user" {
		return false
	}
	if !measuredClaudeCodeBillingAndIdentityMatch(payload, entrypoint) {
		return false
	}
	tools := ojson.GetBytesNoCopy(payload, "tools")
	if !tools.IsArray() {
		return false
	}
	toolItems := tools.Array()
	if len(toolItems) == 0 {
		format := ojson.GetBytesNoCopy(payload, "output_config.format")
		required := format.Get("schema.required")
		return format.Get("type").String() == "json_schema" &&
			format.Get("schema.type").String() == "object" &&
			format.Get("schema.properties.title.type").String() == "string" &&
			required.IsArray() && len(required.Array()) == 1 && required.Get("0").String() == "title" &&
			format.Get("schema.additionalProperties").Type == ojson.False
	}
	if len(toolItems) == 1 {
		return toolItems[0].Get("name").String() == "web_search" &&
			strings.HasPrefix(toolItems[0].Get("type").String(), "web_search_")
	}
	return false
}

func measuredClaudeCodeBillingAndIdentityMatch(payload []byte, entrypoint string) bool {
	system := ojson.GetBytesNoCopy(payload, "system")
	if !system.IsArray() || len(system.Array()) < 2 {
		return false
	}
	billing := system.Get("0.text").String()
	if !strings.HasPrefix(billing, "x-anthropic-billing-header:") || !strings.Contains(billing, "cc_version=") {
		return false
	}
	if entrypoint != "" && !strings.Contains(billing, "cc_entrypoint="+entrypoint) {
		return false
	}
	if strings.Contains(billing, " cch=") && !measuredClaudeBillingCCH(billing) {
		return false
	}
	identity := strings.TrimSpace(system.Get("1.text").String())
	return identity == "You are Claude Code, Anthropic's official CLI for Claude." ||
		identity == "You are Claude Code, Anthropic's official CLI for Claude, running within the Claude Agent SDK." ||
		identity == "You are a Claude agent, built on Anthropic's Claude Agent SDK."
}

// normalizedClaudeBetaHeader joins every Anthropic-Beta value in wire order.
// Values() is tried first so canonical headers keep a deterministic order; the
// case-insensitive fallback only exists for hand-built header maps that store a
// non-canonical key, where ranging the map alone would be order-dependent.
func normalizedClaudeBetaHeader(headers http.Header) string {
	if headers == nil {
		return ""
	}
	values := headers.Values("Anthropic-Beta")
	if len(values) == 0 {
		keys := make([]string, 0, 2)
		for key := range headers {
			if strings.EqualFold(key, "Anthropic-Beta") {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		for _, key := range keys {
			values = append(values, headers[key]...)
		}
	}
	betas := make([]string, 0, 12)
	for _, value := range values {
		for _, beta := range strings.Split(value, ",") {
			if beta = strings.TrimSpace(beta); beta != "" {
				betas = append(betas, beta)
			}
		}
	}
	return strings.Join(betas, ",")
}

// measuredClaudeCodeHelperHeadersMatch validates the helper transport envelope.
//
// Platform and software-version headers are deliberately NOT compared for
// equality. The device-profile pipeline this detector feeds already pins OS/Arch
// to the configured baseline and replaces a non-baseline software tuple instead
// of rejecting it, so demanding equality here would classify a genuine Claude
// Code helper from Windows/Linux, or from a different Node or SDK build, as a
// foreign client and cloak it. Values that carry real discriminating power - the
// exact beta allowlist, the body shape, the billing CCH and the session binding -
// stay strict.
func measuredClaudeCodeHelperHeadersMatch(headers http.Header, cfg *config.Config, shape claudeCodeHelperShape) bool {
	profile := defaultClaudeDeviceProfile(cfg)
	expected := map[string]string{
		"Accept":                  "application/json",
		"Content-Type":            "application/json",
		"X-Stainless-Lang":        "js",
		"X-Stainless-Runtime":     "node",
		"X-Stainless-Retry-Count": "0",
		"X-Stainless-Timeout":     claudeDefaultStainlessTimeout,
		"Anthropic-Version":       claudeAnthropicVersion,
		"Anthropic-Dangerous-Direct-Browser-Access": "true",
	}
	for name, want := range expected {
		if headerValue(headers, name) != want {
			return false
		}
	}
	// Presence is still required: the native SDK always sends these.
	for _, name := range []string{
		"X-Stainless-Package-Version",
		"X-Stainless-Runtime-Version",
		"X-Stainless-OS",
		"X-Stainless-Arch",
	} {
		if headerValue(headers, name) == "" {
			return false
		}
	}
	candidate := ClaudeDeviceProfile{
		UserAgent:      headerValue(headers, "User-Agent"),
		PackageVersion: headerValue(headers, "X-Stainless-Package-Version"),
		RuntimeVersion: headerValue(headers, "X-Stainless-Runtime-Version"),
	}
	if version, ok := parseClaudeCLIVersion(candidate.UserAgent); ok {
		candidate.version = version
		candidate.hasVersion = true
	}
	if candidate.PackageVersion != profile.PackageVersion ||
		candidate.RuntimeVersion != profile.RuntimeVersion ||
		!plausibleClaudeCodeVersion(candidate.version, cfg) {
		return false
	}
	// Claude Code 2.1.258 (@anthropic-ai/sdk 0.112.1), measured 2026-09-02 on the
	// quota probe and the session-title helper: X-Stainless-Async is never sent
	// and both shapes offer the full compression set. x-client-request-id is
	// attached only when the client's base URL is api.anthropic.com, so a client
	// pointed at CPA through ANTHROPIC_BASE_URL sends none while one that reaches
	// CPA through a transparent proxy still carries the UUID; both are accepted.
	if headerValue(headers, "X-Stainless-Async") != "" {
		return false
	}
	if headerValue(headers, "Accept-Encoding") != "gzip, deflate, br, zstd" {
		return false
	}
	if requestID := headerValue(headers, "X-Client-Request-Id"); requestID != "" {
		if _, errRequestID := uuid.Parse(requestID); errRequestID != nil {
			return false
		}
	}
	return true
}

func measuredClaudeCodeHelperSessionMatches(headers http.Header, payload []byte) bool {
	metadata := ojson.GetBytesNoCopy(payload, "metadata")
	if !metadata.IsObject() || !claudeJSONObjectHasKeys([]byte(metadata.Raw), []string{"user_id"}) {
		return false
	}
	userID := metadata.Get("user_id")
	if userID.Type != ojson.String || !isValidUserID(userID.String()) {
		return false
	}
	// The native metadata builder is
	//	{...extraMetadata, device_id, account_uuid, session_id, ...parentSessionId && {parent_session_id}}
	// in 2.1.220, 2.1.221 and 2.1.227 alike, so parent_session_id is a legitimate
	// optional trailing key for sub-agent and forked sessions. Rejecting it would
	// cloak the helper requests those sessions issue.
	identityRaw := []byte(userID.String())
	if identityEntrypoint := ojson.GetBytesNoCopy(identityRaw, "cc_entrypoint"); identityEntrypoint.Exists() {
		uaEntrypoint, _ := parseClaudeCodeUserAgentDetails(headerValue(headers, "User-Agent"))
		if identityEntrypoint.Type != ojson.String || identityEntrypoint.String() == "" || identityEntrypoint.String() != uaEntrypoint {
			return false
		}
	}
	if !claudeJSONObjectHasKeys(identityRaw, []string{"device_id", "account_uuid", "session_id"}) &&
		!claudeJSONObjectHasKeys(identityRaw, []string{"device_id", "account_uuid", "session_id", "parent_session_id"}) &&
		!claudeJSONObjectHasKeys(identityRaw, []string{"device_id", "account_uuid", "session_id", "cc_entrypoint"}) &&
		!claudeJSONObjectHasKeys(identityRaw, []string{"device_id", "account_uuid", "session_id", "parent_session_id", "cc_entrypoint"}) {
		return false
	}
	return headerValue(headers, ClaudeCodeSessionHeader) == ojson.GetBytesNoCopy(identityRaw, "session_id").String()
}

func measuredClaudeCodeHelperBodyShape(payload []byte) claudeCodeHelperShape {
	minimalKeys := []string{"model", "max_tokens", "messages", "metadata"}
	structuredKeys := []string{"model", "messages", "system", "tools", "metadata", "max_tokens", "thinking", "temperature", "output_config", "stream"}
	structuredTitle280Keys := []string{"model", "max_tokens", "messages", "metadata", "output_config"}
	shape := claudeCodeHelperShapeNone
	isTitle280 := false
	switch {
	case claudeJSONObjectHasKeys(payload, minimalKeys):
		shape = claudeCodeHelperShapeMinimal
	case claudeJSONObjectHasKeys(payload, structuredKeys):
		shape = claudeCodeHelperShapeStructured
	case claudeJSONObjectHasKeys(payload, structuredTitle280Keys):
		shape = claudeCodeHelperShapeTitle280
		isTitle280 = true
	default:
		return claudeCodeHelperShapeNone
	}

	maxTokens := ojson.GetBytesNoCopy(payload, "max_tokens")
	if ojson.GetBytesNoCopy(payload, "model").String() != claudeCodeHelperModel ||
		maxTokens.Type != ojson.Number {
		return claudeCodeHelperShapeNone
	}
	messages := ojson.GetBytesNoCopy(payload, "messages")
	if !messages.IsArray() || len(messages.Array()) != 1 {
		return claudeCodeHelperShapeNone
	}
	message := messages.Get("0")
	if !claudeJSONObjectHasKeys([]byte(message.Raw), []string{"role", "content"}) ||
		message.Get("role").String() != "user" {
		return claudeCodeHelperShapeNone
	}

	if shape == claudeCodeHelperShapeMinimal {
		if maxTokens.Raw != "1" || message.Get("content").Type != ojson.String {
			return claudeCodeHelperShapeNone
		}
		return shape
	}

	if isTitle280 {
		outputConfig := ojson.GetBytesNoCopy(payload, "output_config")
		format := outputConfig.Get("format")
		schema := format.Get("schema")
		if maxTokens.Raw != "80" ||
			message.Get("content").Type != ojson.String ||
			!claudeJSONObjectHasKeys([]byte(outputConfig.Raw), []string{"format"}) ||
			!claudeJSONObjectHasKeys([]byte(format.Raw), []string{"type", "schema"}) ||
			format.Get("type").String() != "json_schema" ||
			!claudeJSONObjectHasKeys([]byte(schema.Raw), []string{"type"}) ||
			schema.Get("type").String() != "object" {
			return claudeCodeHelperShapeNone
		}
		return shape
	}

	content := message.Get("content")
	if !content.IsArray() || len(content.Array()) != 1 {
		return claudeCodeHelperShapeNone
	}
	contentBlock := content.Get("0")
	if !claudeJSONObjectHasKeys([]byte(contentBlock.Raw), []string{"type", "text"}) ||
		contentBlock.Get("type").String() != "text" {
		return claudeCodeHelperShapeNone
	}
	if !measuredClaudeCodeHelperSystemMatches(ojson.GetBytesNoCopy(payload, "system")) {
		return claudeCodeHelperShapeNone
	}
	if tools := ojson.GetBytesNoCopy(payload, "tools"); !tools.IsArray() || len(tools.Array()) != 0 {
		return claudeCodeHelperShapeNone
	}
	thinking := ojson.GetBytesNoCopy(payload, "thinking")
	outputConfig := ojson.GetBytesNoCopy(payload, "output_config")
	if !claudeJSONObjectHasKeys([]byte(thinking.Raw), []string{"type"}) ||
		thinking.Get("type").String() != "disabled" {
		return claudeCodeHelperShapeNone
	}
	format := outputConfig.Get("format")
	schema := format.Get("schema")
	properties := schema.Get("properties")
	titleProperty := properties.Get("title")
	required := schema.Get("required")
	additionalProperties := schema.Get("additionalProperties")
	if !claudeJSONObjectHasKeys([]byte(outputConfig.Raw), []string{"format"}) ||
		!claudeJSONObjectHasKeys([]byte(format.Raw), []string{"type", "schema"}) ||
		format.Get("type").String() != "json_schema" ||
		!claudeJSONObjectHasKeys([]byte(schema.Raw), []string{"type", "properties", "required", "additionalProperties"}) ||
		schema.Get("type").String() != "object" ||
		!claudeJSONObjectHasKeys([]byte(properties.Raw), []string{"title"}) ||
		!claudeJSONObjectHasKeys([]byte(titleProperty.Raw), []string{"type"}) ||
		titleProperty.Get("type").String() != "string" ||
		!required.IsArray() || len(required.Array()) != 1 || required.Get("0").String() != "title" ||
		additionalProperties.Type != ojson.False {
		return claudeCodeHelperShapeNone
	}
	temperature := ojson.GetBytesNoCopy(payload, "temperature")
	if maxTokens.Raw != "32000" ||
		temperature.Raw != "1" ||
		ojson.GetBytesNoCopy(payload, "stream").Type != ojson.True {
		return claudeCodeHelperShapeNone
	}
	return shape
}

func measuredClaudeCodeHelperSystemMatches(system ojson.Result) bool {
	if !system.IsArray() || len(system.Array()) != 3 {
		return false
	}
	for _, block := range system.Array() {
		if !claudeJSONObjectHasKeys([]byte(block.Raw), []string{"type", "text"}) || block.Get("type").String() != "text" {
			return false
		}
	}
	billing := system.Get("0.text").String()
	identity := system.Get("1.text").String()
	return strings.HasPrefix(billing, "x-anthropic-billing-header:") && measuredClaudeBillingCCH(billing) && strings.HasPrefix(identity, "You are Claude Code")
}

// measuredClaudeBillingCCH validates the five lowercase hexadecimal characters the
// native billing header carries. It duplicates isLowerHex in
// internal/runtime/executor/claude_signing.go because the signing side lives in the
// package that imports this one; keep the two definitions in step.
func measuredClaudeBillingCCH(billing string) bool {
	marker := strings.Index(billing, " cch=")
	if marker < 0 {
		return false
	}
	valueStart := marker + len(" cch=")
	valueEnd := valueStart + 5
	if valueEnd >= len(billing) || billing[valueEnd] != ';' {
		return false
	}
	for _, character := range billing[valueStart:valueEnd] {
		decimal := character >= '0' && character <= '9'
		lowerHex := character >= 'a' && character <= 'f'
		if !decimal && !lowerHex {
			return false
		}
	}
	return true
}

func claudeJSONObjectHasKeys(raw []byte, want []string) bool {
	if !json.Valid(raw) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	opening, errOpening := decoder.Token()
	if errOpening != nil || opening != json.Delim('{') {
		return false
	}
	keyIndex := 0
	for decoder.More() {
		token, errToken := decoder.Token()
		if errToken != nil {
			return false
		}
		key, okKey := token.(string)
		if !okKey || keyIndex >= len(want) || key != want[keyIndex] {
			return false
		}
		keyIndex++
		var value json.RawMessage
		if errValue := decoder.Decode(&value); errValue != nil {
			return false
		}
	}
	closing, errClosing := decoder.Token()
	return errClosing == nil && closing == json.Delim('}') && keyIndex == len(want)
}

// IsClaudeCodeUserAgent reports whether userAgent identifies a Claude Code CLI client.
func IsClaudeCodeUserAgent(userAgent string) bool {
	return claudeCodeUserAgentPattern.MatchString(strings.TrimSpace(userAgent))
}

func plausibleClaudeCodeUserAgent(userAgent string, cfg *config.Config) bool {
	parsed, ok := parseClaudeCodeUserAgent(userAgent)
	entrypoint, _ := parseClaudeCodeUserAgentDetails(userAgent)
	return ok && plausibleNativeClaudeVersion(parsed.version, entrypoint, cfg)
}

// Keep the measured T3 title and compaction clients independent of newer default CLI profiles.
func plausibleNativeClaudeVersion(v claudeCLIVersion, entrypoint string, cfg *config.Config) bool {
	return plausibleClaudeCodeVersion(v, cfg) || (entrypoint == "t3-code" && v.major == 2 && v.minor == 1 && (v.patch == 316 || v.patch == 317))
}
func plausibleClaudeCodeVersion(candidate claudeCLIVersion, cfg *config.Config) bool {
	baseline, okBaseline := parseClaudeCLIVersion(defaultClaudeDeviceProfile(cfg).UserAgent)
	if !okBaseline {
		return false
	}
	if baseline == (claudeCLIVersion{major: 2, minor: 1, patch: 351}) {
		baseline.patch = 321
	}
	return plausibleClaudeCLIVersion(candidate, baseline)
}

func parseClaudeCodeUserAgentDetails(userAgent string) (entrypoint, agentSDKVersion string) {
	parsed, _ := parseClaudeCodeUserAgent(userAgent)
	return parsed.entrypoint, parsed.agentSDKVersion
}

func headerValue(headers http.Header, name string) string {
	if headers == nil {
		return ""
	}
	if value := headers.Get(name); value != "" {
		return value
	}
	for key, values := range headers {
		if !strings.EqualFold(key, name) || len(values) == 0 {
			continue
		}
		return values[0]
	}
	return ""
}

func headerContainsClaudeCodeBeta(headers http.Header) bool {
	if headers == nil {
		return false
	}
	for key, values := range headers {
		if !strings.EqualFold(key, "Anthropic-Beta") {
			continue
		}
		for _, value := range values {
			for _, beta := range strings.Split(value, ",") {
				if strings.TrimSpace(beta) == "claude-code-20250219" {
					return true
				}
			}
		}
	}
	return false
}
