package handlers

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/httpwire"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type subscriptionResponseWriter struct {
	gin.ResponseWriter
	ctx context.Context
}

func (w *subscriptionResponseWriter) Write(data []byte) (int, error) {
	finish := coreauth.BeginSubscriptionOutput(w.ctx)
	n, err := w.ResponseWriter.Write(data)
	finish(n > 0 || err == nil && w.ResponseWriter.Written())
	return n, err
}

func (w *subscriptionResponseWriter) WriteString(data string) (int, error) {
	finish := coreauth.BeginSubscriptionOutput(w.ctx)
	n, err := w.ResponseWriter.WriteString(data)
	finish(n > 0 || err == nil && w.ResponseWriter.Written())
	return n, err
}

func (w *subscriptionResponseWriter) WriteHeaderNow() {
	finish := coreauth.BeginSubscriptionOutput(w.ctx)
	w.ResponseWriter.WriteHeaderNow()
	finish(w.ResponseWriter.Written())
}

func (w *subscriptionResponseWriter) Flush() {
	finish := coreauth.BeginSubscriptionOutput(w.ctx)
	w.ResponseWriter.Flush()
	finish(w.ResponseWriter.Written())
}

func (w *subscriptionResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *subscriptionResponseWriter) FlushError() error {
	finish := coreauth.BeginSubscriptionOutput(w.ctx)
	err := httpwire.FlushResponse(w.ResponseWriter)
	finish(err == nil && w.ResponseWriter.Written())
	return err
}

func withSubscriptionOutput(ctx context.Context, c *gin.Context) context.Context {
	ctx = coreauth.WithSubscriptionQuotaTracking(ctx)
	if c.Writer == nil || strings.EqualFold(c.GetHeader("Upgrade"), "websocket") {
		return ctx
	}
	writer := c.Writer
	if previous, ok := writer.(*subscriptionResponseWriter); ok {
		writer = previous.ResponseWriter
	}
	if writer.Written() {
		coreauth.BeginSubscriptionOutput(ctx)(true)
	}
	c.Writer = &subscriptionResponseWriter{ResponseWriter: writer, ctx: ctx}
	return ctx
}
