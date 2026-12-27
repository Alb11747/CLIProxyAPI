package openai

import (
	"encoding/json"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
)

// Codex needs both usage_limit_reached and native quota headers to report a
// terminal usageLimitExceeded with a reset snapshot to its app-server clients.
func codexPooledCooldownMessage(msg *interfaces.ErrorMessage) *interfaces.ErrorMessage {
	if msg == nil || msg.StatusCode != http.StatusTooManyRequests {
		return msg
	}
	headers := coreauth.CodexRateLimitHeaders(msg.Error)
	if len(headers) == 0 {
		return msg
	}
	message := gjson.Get(responsesStreamErrorText(msg, msg.StatusCode), "error.message").String()
	if message == "" {
		message = responsesStreamErrorText(msg, msg.StatusCode)
	}
	// This object contains only strings and a trusted integer, so marshaling cannot fail.
	delay := coreauth.SafeResponseHeaders(msg.Error).Get("Retry-After")
	if delay == "" {
		delay = "0"
	}
	body, _ := json.Marshal(map[string]any{"error": map[string]any{
		"type": "usage_limit_reached", "code": "model_cooldown", "reset_seconds": json.Number(delay),
		"message":           message,
		"resets_at":         json.Number(headers.Get("X-Codex-Primary-Reset-At")),
		"resets_in_seconds": json.Number(delay),
	}})
	native := *msg
	native.Error = &responsesStreamSanitizedError{message: string(body), cause: msg.Error}
	native.DirectResponse = false
	native.Body = nil
	native.Addon = msg.Addon.Clone()
	if native.Addon == nil {
		native.Addon = make(http.Header)
	}
	removeCodexQuotaHeaders(native.Addon)
	for key, values := range headers {
		native.Addon[key] = values
	}
	// Trusted retry timing must also take precedence over passthrough account headers.
	for key, values := range coreauth.SafeResponseHeaders(msg.Error) {
		native.Addon[key] = values
	}
	return &native
}

func removeCodexQuotaHeaders(headers http.Header) {
	for key := range headers {
		if coreauth.IsCodexQuotaHeader(key) {
			delete(headers, key)
		}
	}
}

func (h *OpenAIResponsesAPIHandler) WriteErrorResponse(c *gin.Context, msg *interfaces.ErrorMessage) {
	if isCodexResponsesClientRequest(c) {
		native := codexPooledCooldownMessage(msg)
		if native != msg {
			removeCodexQuotaHeaders(c.Writer.Header())
			for key, values := range coreauth.CodexRateLimitHeaders(native.Error) {
				c.Writer.Header()[key] = values
			}
			msg = native
		}
	}
	h.BaseAPIHandler.WriteErrorResponse(c, msg)
}
