package openai

import (
	"net/http"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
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
	text := responsesStreamErrorText(msg, msg.StatusCode)
	// Preserve sanitized native fields such as plan_type. Generic local
	// cooldowns need a Codex envelope. Both paths use the pool's timing.
	doc := ojson.NewDocString(text)
	if doc.Get("error.type").String() != "usage_limit_reached" {
		message := doc.Get("error.message").String()
		if message == "" {
			message = text
		}
		doc = ojson.NewDocString(`{"error":{"type":"usage_limit_reached","code":"model_cooldown"}}`)
		if err := doc.Set("error.message", message); err != nil {
			return msg
		}
	}
	delay := coreauth.SafeResponseHeaders(msg.Error).Get("Retry-After")
	if delay == "" {
		delay = "0"
	}
	if doc.SetRawBytes("error.resets_at", []byte(headers.Get("X-Codex-Primary-Reset-At"))) != nil ||
		doc.SetRawBytes("error.resets_in_seconds", []byte(delay)) != nil ||
		doc.SetRawBytes("error.reset_seconds", []byte(delay)) != nil {
		return msg
	}
	native := *msg
	native.Error = &responsesStreamSanitizedError{message: doc.String(), cause: msg.Error}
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
