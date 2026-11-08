package helps

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const CodexCacheScopeHeader = "X-CPA-Codex-Cache-Scope"

// CodexSharedPromptCacheKey changes only upstream cache affinity. Callers must
// retain the inbound conversation and execution-session identities.
func CodexSharedPromptCacheKey(ctx context.Context, from sdktranslator.Format, headers http.Header) string {
	if !strings.EqualFold(from.String(), sdktranslator.FormatOpenAIResponse.String()) &&
		!strings.EqualFold(from.String(), sdktranslator.FormatCodex.String()) {
		return ""
	}
	if !cliproxyauth.IsCodexClientRequest(ctx, headers) {
		return ""
	}
	scope := HeaderValueCaseInsensitive(headers, CodexCacheScopeHeader)
	if scope == "" && ctx != nil {
		if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
			scope = HeaderValueCaseInsensitive(ginCtx.Request.Header, CodexCacheScopeHeader)
		}
	}
	apiKey := strings.TrimSpace(APIKeyFromContext(ctx))
	if scope == "" || apiKey == "" {
		return ""
	}
	namespace := uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api:codex:cache-scope:"+apiKey))
	return uuid.NewSHA1(namespace, []byte(scope)).String()
}
