package helps

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodexSharedPromptCacheKeyBoundaries(t *testing.T) {
	keyFor := func(apiKey, scope, userAgent string, from sdktranslator.Format, contextHeaders bool) string {
		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ginCtx.Set("userApiKey", apiKey)
		ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		ginCtx.Request.Header = http.Header{
			"x-cpa-codex-cache-scope": []string{scope},
			"user-agent":              []string{userAgent},
		}
		ctx := context.WithValue(context.Background(), "gin", ginCtx)
		headers := ginCtx.Request.Header
		if contextHeaders {
			headers = nil
		}
		return CodexSharedPromptCacheKey(ctx, from, headers)
	}
	baseline := keyFor("client-a", "workspace", "T3 Code/0.167.0", sdktranslator.FormatOpenAIResponse, false)
	if _, err := uuid.Parse(baseline); err != nil {
		t.Fatalf("shared key is not a UUID: %v", err)
	}
	for _, test := range []struct {
		name           string
		apiKey         string
		scope          string
		userAgent      string
		from           sdktranslator.Format
		contextHeaders bool
		want           string
	}{
		{"context header fallback", "client-a", "workspace", "T3 Code/0.167.0", sdktranslator.FormatOpenAIResponse, true, baseline},
		{"native Codex source", "client-a", " workspace ", "codex_cli_rs/0.167.0", sdktranslator.FormatCodex, false, baseline},
		{"different client", "client-b", "workspace", "T3 Code/0.167.0", sdktranslator.FormatOpenAIResponse, false, "different"},
		{"different scope", "client-a", "another", "T3 Code/0.167.0", sdktranslator.FormatOpenAIResponse, false, "different"},
		{"missing client", "", "workspace", "T3 Code/0.167.0", sdktranslator.FormatOpenAIResponse, false, ""},
		{"missing scope", "client-a", "", "T3 Code/0.167.0", sdktranslator.FormatOpenAIResponse, false, ""},
		{"non-Codex client", "client-a", "workspace", "curl/8.0", sdktranslator.FormatOpenAIResponse, false, ""},
		{"chat completions", "client-a", "workspace", "T3 Code/0.167.0", sdktranslator.FormatOpenAI, false, ""},
		{"Claude source", "client-a", "workspace", "T3 Code/0.167.0", sdktranslator.FormatClaude, false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := keyFor(test.apiKey, test.scope, test.userAgent, test.from, test.contextHeaders)
			if test.want == "different" {
				if got == "" || got == baseline {
					t.Fatalf("scope was not separated: %q", got)
				}
			} else if got != test.want {
				t.Fatalf("key = %q, want %q", got, test.want)
			}
		})
	}
}
