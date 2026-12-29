// Package codexappsmcp exposes the ChatGPT-hosted Codex Apps MCP server
// (the "codex_apps" server Codex itself connects to) to non-Codex MCP clients.
//
// Codex connects to https://chatgpt.com/backend-api/ps/mcp with the account's
// ChatGPT OAuth token and ChatGPT-Account-ID (codex-rs/codex-mcp/src/mcp/mod.rs
// codex_apps_mcp_server_config; codex-rs/model-provider/src/auth.rs). This
// gateway reuses the proxy's Codex OAuth credentials for that, under a policy
// that fails closed:
//
//   - Each client API key must have an explicit binding to exactly one Codex
//     OAuth auth and the ChatGPT account in it. The auth ID is only a file
//     name, so the access token sent must also belong to the bound account.
//     Routing, pins, fallback and reinitialization never select a different
//     identity.
//   - Sessions are proxy-owned, bound to caller and auth, idle-limited and
//     capped per caller. Every request rechecks the binding and the auth.
//   - Only initialize, ping, tools/list, tools/call and two notifications are
//     forwarded, re-encoded from strictly parsed input. Client capabilities
//     are cleared so the server cannot ask the client for anything.
//   - A tool is usable only if the binding lists it and the caller and account's
//     tools/list showed it with readOnlyHint=true. Write tools are not
//     supported because there is no approval channel through the proxy.
//   - Upstream URL and headers are fixed, redirects are never followed, and
//     only the JSON-RPC response for the forwarded request is returned, always
//     as application/json (an SSE upstream body is collapsed to that response).
//
// Request and response bodies are never logged.
package codexappsmcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

const (
	// UpstreamURL is the Codex Apps MCP endpoint (see package comment).
	UpstreamURL = "https://chatgpt.com/backend-api/ps/mcp"

	maxRequestBytes      = 1 << 20
	maxResponseBytes     = 8 << 20
	maxSessionsPerCaller = 64
	sessionIdleTTL       = 30 * time.Minute
	listingTTL           = 30 * time.Minute
	// upstreamTimeout bounds one upstream exchange, including reading an SSE
	// body that never ends. Tool calls can be slow, so it is generous.
	upstreamTimeout = 2 * time.Minute
	sessionHeader   = "Mcp-Session-Id"
	protocolHeader  = "Mcp-Protocol-Version"
)

// Upstream is the credential-injecting transport. Do must add the auth's
// credentials and must not follow redirects.
type Upstream interface {
	Lookup(authID string) (*cliproxyauth.Auth, bool)
	Do(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error)
}

// ManagerUpstream adapts the auth manager. It resolves the manager per call
// because the server can swap handlers at runtime.
type ManagerUpstream struct {
	Manager func() *cliproxyauth.Manager
}

// Lookup returns the current auth by ID.
func (m ManagerUpstream) Lookup(authID string) (*cliproxyauth.Auth, bool) {
	manager := m.Manager()
	if manager == nil {
		return nil, false
	}
	return manager.GetByID(authID)
}

// Do injects the auth's credentials and executes req without redirects.
func (m ManagerUpstream) Do(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	manager := m.Manager()
	if manager == nil {
		return nil, errors.New("auth manager unavailable")
	}
	ctx = context.WithValue(cliproxyexecutor.WithRedirectsDisabled(ctx), gatewayRequest{}, req)
	return manager.HttpRequest(ctx, auth, req.WithContext(ctx))
}

type gatewayRequest struct{}

// IsGatewayRequest identifies only the fixed, non-inference transport above.
func IsGatewayRequest(ctx context.Context, req *http.Request) bool {
	original, _ := ctx.Value(gatewayRequest{}).(*http.Request)
	return original != nil && original.URL == req.URL && req.URL != nil && req.URL.String() == UpstreamURL &&
		req.Host == "chatgpt.com" && (req.Method == http.MethodPost || req.Method == http.MethodDelete) &&
		cliproxyexecutor.RedirectsDisabled(ctx)
}

type session struct {
	callerHash string
	identity   string
	upstreamID string
	lastUsed   time.Time
}

type listing struct {
	verifiedAt time.Time
	tools      map[string]struct{}
}

type toolOwner struct{ callerHash, identity string }

// Handler serves the gateway route.
type Handler struct {
	config      func() config.CodexAppsMCPConfig
	upstream    Upstream
	now         func() time.Time
	upstreamURL string

	mu       sync.Mutex
	sessions map[string]*session
	verified map[toolOwner]listing
}

// New returns a Handler. cfg is read on every request so hot reloads apply.
func New(cfg func() config.CodexAppsMCPConfig, upstream Upstream) *Handler {
	return &Handler{
		config:      cfg,
		upstream:    upstream,
		now:         time.Now,
		upstreamURL: UpstreamURL,
		sessions:    make(map[string]*session),
		verified:    make(map[toolOwner]listing),
	}
}

// Register mounts the route on a group that already runs client auth.
func (h *Handler) Register(group gin.IRoutes) {
	group.POST("/apps/mcp", h.serve)
	group.DELETE("/apps/mcp", h.serve)
	group.GET("/apps/mcp", h.serve)
}

// CallerHash returns the binding hash for a client API key.
func CallerHash(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:])
}

func (h *Handler) serve(c *gin.Context) {
	cfg := h.config()
	if !cfg.Enabled {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	principal := c.GetString("userApiKey")
	if principal == "" {
		writeHTTPError(c, http.StatusUnauthorized, "client authentication required")
		return
	}
	callerHash := CallerHash(principal)
	binding, ok := findBinding(cfg, callerHash)
	if !ok {
		writeHTTPError(c, http.StatusForbidden, "caller has no Codex Apps binding")
		return
	}
	switch c.Request.Method {
	case http.MethodPost:
		h.handlePost(c, callerHash, binding)
	case http.MethodDelete:
		h.handleDelete(c, callerHash, binding)
	default:
		// The optional server-initiated SSE stream is not offered.
		c.Header("Allow", "POST, DELETE")
		c.AbortWithStatus(http.StatusMethodNotAllowed)
	}
}

// findBinding returns the single well-formed binding for callerHash. Malformed
// or duplicate bindings fail closed.
func findBinding(cfg config.CodexAppsMCPConfig, callerHash string) (config.CodexAppsMCPBinding, bool) {
	var found config.CodexAppsMCPBinding
	matches := 0
	for _, b := range cfg.Bindings {
		hash := strings.ToLower(strings.TrimSpace(b.CallerSHA256))
		if !isSHA256Hex(hash) || hash != callerHash {
			continue
		}
		// Count every entry for this caller, including malformed ones, so a
		// broken duplicate denies access instead of being skipped.
		found = b
		matches++
	}
	if matches == 1 && (strings.TrimSpace(found.AuthID) == "" || strings.TrimSpace(found.AccountUserID) == "") {
		log.Warn("codex apps mcp: binding without auth-id or account-user-id; denying")
		return config.CodexAppsMCPBinding{}, false
	}
	if matches != 1 {
		if matches > 1 {
			log.Warn("codex apps mcp: duplicate bindings for one caller; denying")
		}
		return config.CodexAppsMCPBinding{}, false
	}
	found.AuthID = strings.TrimSpace(found.AuthID)
	found.AccountUserID = strings.TrimSpace(found.AccountUserID)
	return found, true
}

// identityOf keys sessions and listings, so that rebinding a caller to another
// auth or to another account in the same auth file ends them.
func identityOf(b config.CodexAppsMCPBinding) string {
	return b.AuthID + "\n" + b.AccountUserID
}

func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// usableAuth rechecks that the bound auth is a present, enabled Codex OAuth
// auth that still holds the bound account. Another account's sign-in can land
// under the same file name.
func (h *Handler) usableAuth(binding config.CodexAppsMCPBinding) (*cliproxyauth.Auth, bool) {
	auth, ok := h.upstream.Lookup(binding.AuthID)
	if !ok || auth == nil || auth.Disabled || auth.Status == cliproxyauth.StatusDisabled {
		return nil, false
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") || auth.AuthKind() != cliproxyauth.AuthKindOAuth {
		return nil, false
	}
	if !holdsAccount(auth, binding.AccountUserID) {
		log.Warn("codex apps mcp: credential does not hold the bound account; denying")
		return nil, false
	}
	return auth, true
}

// holdsAccount reads the claims of the access token that will be sent, because
// file name, email and other metadata can disagree with it. The signature is
// not checked: the token comes from the proxy's own credential store.
func holdsAccount(auth *cliproxyauth.Auth, accountUserID string) bool {
	// The executor would send these in place of the token or account checked here.
	if auth.Attributes["api_key"] != "" {
		return false
	}
	for key := range auth.Attributes {
		if name, custom := strings.CutPrefix(key, "header:"); custom {
			name = strings.TrimSpace(name)
			if strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "Chatgpt-Account-Id") {
				return false
			}
		}
	}
	token, _ := auth.Metadata["access_token"].(string)
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return false
	}
	var claims struct {
		Auth struct {
			AccountID     string `json:"chatgpt_account_id"`
			AccountUserID string `json:"chatgpt_account_user_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return false
	}
	// send puts the metadata account in the Chatgpt-Account-Id header.
	accountID, _ := auth.Metadata["account_id"].(string)
	return claims.Auth.AccountUserID != "" && claims.Auth.AccountUserID == accountUserID &&
		claims.Auth.AccountID == strings.TrimSpace(accountID)
}

func (h *Handler) handlePost(c *gin.Context, callerHash string, binding config.CodexAppsMCPBinding) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxRequestBytes+1))
	if err != nil {
		writeHTTPError(c, http.StatusBadRequest, "failed to read request")
		return
	}
	if len(body) > maxRequestBytes {
		writeHTTPError(c, http.StatusRequestEntityTooLarge, "request too large")
		return
	}
	msg, err := parseClientMessage(body)
	if err != nil {
		writeRPCError(c, http.StatusBadRequest, "", -32600, err.Error())
		return
	}
	if !allowedMethods[msg.method] {
		if msg.isRequest() {
			writeRPCError(c, http.StatusOK, msg.id, -32601, "method not available through this gateway")
			return
		}
		writeHTTPError(c, http.StatusBadRequest, "notification not available through this gateway")
		return
	}

	var sess *session
	sessionID := ""
	if msg.method != "initialize" {
		sessionID = strings.TrimSpace(c.GetHeader(sessionHeader))
		if sessionID == "" {
			writeHTTPError(c, http.StatusBadRequest, "Mcp-Session-Id header required")
			return
		}
		sess = h.session(sessionID, callerHash, identityOf(binding))
		if sess == nil {
			writeHTTPError(c, http.StatusNotFound, "session not found")
			return
		}
	}
	auth, ok := h.usableAuth(binding)
	if !ok {
		if sessionID != "" {
			h.dropSession(sessionID)
		}
		writeHTTPError(c, http.StatusForbidden, "bound Codex credential is unavailable")
		return
	}

	forward, err := msg.reencode()
	if err != nil {
		writeRPCError(c, http.StatusBadRequest, msg.id, -32602, err.Error())
		return
	}

	upstreamSessionID := ""
	if sess != nil {
		upstreamSessionID = sess.upstreamID
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), upstreamTimeout)
	defer cancel()
	owner := toolOwner{callerHash, identityOf(binding)}
	if msg.method == "tools/call" {
		name := msg.params.Get("name").String()
		listed, permitted := h.toolPermitted(owner, name)
		if !listed && contains(binding.AllowedTools, name) {
			if !h.discover(c, ctx, auth, sess, sessionID, binding.AllowedTools) {
				return
			}
			_, permitted = h.toolPermitted(owner, name)
		}
		// Reading the body or discovering tools may span a config reload.
		cfg := h.config()
		current, bound := findBinding(cfg, callerHash)
		if !cfg.Enabled || !bound || identityOf(current) != identityOf(binding) {
			h.dropSession(sessionID)
			writeHTTPError(c, http.StatusForbidden, "Codex Apps binding unavailable")
			return
		}
		if auth, ok = h.usableAuth(current); !ok {
			h.dropSession(sessionID)
			writeHTTPError(c, http.StatusForbidden, "bound Codex credential is unavailable")
			return
		}
		if !permitted || !contains(current.AllowedTools, name) {
			writeRPCError(c, http.StatusOK, msg.id, -32602, "tool not permitted through this gateway")
			return
		}
	}
	resp, err := h.send(ctx, auth, http.MethodPost, forward, upstreamSessionID, c.GetHeader(protocolHeader))
	if err != nil {
		log.WithField("auth_id", binding.AuthID).WithError(err).Warn("codex apps mcp: upstream request failed")
		writeHTTPError(c, http.StatusBadGateway, "upstream request failed")
		return
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Debug("codex apps mcp: close upstream body")
		}
	}()

	if !h.upstreamStatusOK(c, resp, sessionID, msg.method == "initialize") {
		return
	}
	if !msg.isRequest() {
		// Notifications have no response; the spec answers them with 202.
		c.Status(http.StatusAccepted)
		return
	}

	raw, err := readResponseMessage(resp, msg.id)
	if err != nil {
		log.WithField("auth_id", binding.AuthID).WithError(err).Warn("codex apps mcp: invalid upstream response")
		writeHTTPError(c, http.StatusBadGateway, "invalid upstream response")
		return
	}

	var out []byte
	switch msg.method {
	case "initialize":
		out, err = filterInitialize(raw)
		if err == nil && ojson.ParseBytes(raw).Get("result").Exists() {
			newID, errSession := h.createSession(callerHash, identityOf(binding), resp.Header.Get(sessionHeader))
			if errSession != nil {
				writeHTTPError(c, http.StatusInternalServerError, "failed to create session")
				return
			}
			c.Header(sessionHeader, newID)
		}
	case "tools/list":
		var readOnly []string
		out, readOnly, err = filterToolsList(raw, binding.AllowedTools)
		if err == nil && ojson.ParseBytes(raw).Get("result").Exists() {
			h.recordTools(owner, readOnly, msg.params.Get("cursor").String() != "")
		}
	default:
		out, err = rebuildResponse(raw)
	}
	if err != nil {
		writeHTTPError(c, http.StatusBadGateway, "invalid upstream response")
		return
	}
	c.Data(http.StatusOK, "application/json", out)
}

func (h *Handler) handleDelete(c *gin.Context, callerHash string, binding config.CodexAppsMCPBinding) {
	sessionID := strings.TrimSpace(c.GetHeader(sessionHeader))
	if sessionID == "" {
		writeHTTPError(c, http.StatusBadRequest, "Mcp-Session-Id header required")
		return
	}
	sess := h.session(sessionID, callerHash, identityOf(binding))
	if sess == nil {
		writeHTTPError(c, http.StatusNotFound, "session not found")
		return
	}
	h.dropSession(sessionID)
	if sess.upstreamID != "" {
		if auth, ok := h.usableAuth(binding); ok {
			ctx, cancel := context.WithTimeout(c.Request.Context(), upstreamTimeout)
			defer cancel()
			resp, err := h.send(ctx, auth, http.MethodDelete, nil, sess.upstreamID, c.GetHeader(protocolHeader))
			if err == nil {
				_ = resp.Body.Close()
			}
		}
	}
	c.Status(http.StatusNoContent)
}

// send builds the upstream request from fixed values only. The caller's
// Authorization and other headers are never copied.
func (h *Handler) send(ctx context.Context, auth *cliproxyauth.Auth, method string, body []byte, upstreamSessionID, protocolVersion string) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.upstreamURL, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("X-OpenAI-Product-Sku", "codex")
	req.Header.Set("Originator", "codex_cli_rs")
	if accountID, ok := auth.Metadata["account_id"].(string); ok && strings.TrimSpace(accountID) != "" {
		req.Header.Set("Chatgpt-Account-Id", strings.TrimSpace(accountID))
	}
	if upstreamSessionID != "" {
		req.Header.Set(sessionHeader, upstreamSessionID)
	}
	if isProtocolVersion(protocolVersion) {
		req.Header.Set(protocolHeader, protocolVersion)
	}
	return h.upstream.Do(ctx, auth, req)
}

// isProtocolVersion accepts only the YYYY-MM-DD MCP version format.
func isProtocolVersion(v string) bool {
	if len(v) != 10 || v[4] != '-' || v[7] != '-' {
		return false
	}
	for i, r := range v {
		if i == 4 || i == 7 {
			continue
		}
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// upstreamStatusOK maps non-success statuses and reports whether the body
// should be processed. It never passes Location or upstream bodies through.
func (h *Handler) upstreamStatusOK(c *gin.Context, resp *http.Response, sessionID string, initialize bool) bool {
	status := resp.StatusCode
	switch {
	case status >= 300 && status < 400:
		writeHTTPError(c, http.StatusBadGateway, "upstream redirect rejected")
		return false
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		if sessionID != "" {
			h.dropSession(sessionID)
		}
		writeHTTPError(c, http.StatusBadGateway, "upstream rejected the Codex sign-in")
		return false
	case status == http.StatusNotFound && !initialize:
		h.dropSession(sessionID)
		writeHTTPError(c, http.StatusNotFound, "session not found")
		return false
	case status == http.StatusTooManyRequests:
		if retry := resp.Header.Get("Retry-After"); retry != "" {
			c.Header("Retry-After", retry)
		}
		writeHTTPError(c, status, "upstream rate limited")
		return false
	case status < 200 || status >= 300:
		writeHTTPError(c, http.StatusBadGateway, "upstream error")
		return false
	}
	return true
}

func (h *Handler) session(id, callerHash, identity string) *session {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sweepLocked()
	sess := h.sessions[id]
	if sess == nil {
		return nil
	}
	if sess.callerHash != callerHash || sess.identity != identity {
		// A session never changes caller or identity. A binding moved to
		// another auth or account also ends the session.
		if sess.identity != identity && sess.callerHash == callerHash {
			delete(h.sessions, id)
		}
		return nil
	}
	sess.lastUsed = h.now()
	return sess
}

func (h *Handler) dropSession(id string) {
	if id == "" {
		return
	}
	h.mu.Lock()
	delete(h.sessions, id)
	h.mu.Unlock()
}

func (h *Handler) sweepLocked() {
	now := h.now()
	for owner, list := range h.verified {
		if now.Sub(list.verifiedAt) >= listingTTL {
			delete(h.verified, owner)
		}
	}
	for id, sess := range h.sessions {
		if now.Sub(sess.lastUsed) > sessionIdleTTL {
			delete(h.sessions, id)
		}
	}
}

func (h *Handler) createSession(callerHash, identity, upstreamID string) (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	id := hex.EncodeToString(buf)
	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sweepLocked()
	var owned []string
	for sid, sess := range h.sessions {
		if sess.callerHash == callerHash {
			owned = append(owned, sid)
		}
	}
	for len(owned) >= maxSessionsPerCaller {
		oldest := 0
		for i := range owned {
			if h.sessions[owned[i]].lastUsed.Before(h.sessions[owned[oldest]].lastUsed) {
				oldest = i
			}
		}
		delete(h.sessions, owned[oldest])
		owned = append(owned[:oldest], owned[oldest+1:]...)
	}
	h.sessions[id] = &session{
		callerHash: callerHash,
		identity:   identity,
		upstreamID: strings.TrimSpace(upstreamID),
		lastUsed:   now,
	}
	return id, nil
}

// Discover once on a cold cache using the same upstream session and filters
// as an explicit list. A failed lookup never authorizes the pending call.
func (h *Handler) discover(c *gin.Context, ctx context.Context, auth *cliproxyauth.Auth, sess *session, sessionID string, allowed []string) bool {
	const list = `{"jsonrpc":"2.0","id":"gateway-list","method":"tools/list"}`
	resp, err := h.send(ctx, auth, http.MethodPost, []byte(list), sess.upstreamID, c.GetHeader(protocolHeader))
	if err != nil {
		writeHTTPError(c, http.StatusBadGateway, "tool discovery failed")
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if !h.upstreamStatusOK(c, resp, sessionID, false) {
		return false
	}
	raw, err := readResponseMessage(resp, `"gateway-list"`)
	if err == nil && ojson.ParseBytes(raw).Get("result").Exists() {
		if _, names, errFilter := filterToolsList(raw, allowed); errFilter == nil {
			h.recordTools(toolOwner{sess.callerHash, sess.identity}, names, false)
			return true
		}
	}
	writeHTTPError(c, http.StatusBadGateway, "tool discovery failed")
	return false
}

// Replace on the first page, merge subsequent pages across sessions.
func (h *Handler) recordTools(owner toolOwner, readOnly []string, merge bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	list := h.verified[owner]
	// Later pages must not extend the lifetime of earlier permissions.
	if !merge || list.tools == nil || h.now().Sub(list.verifiedAt) >= listingTTL {
		list = listing{h.now(), map[string]struct{}{}}
		h.verified[owner] = list
	}
	for _, name := range readOnly {
		list.tools[name] = struct{}{}
	}
}

func (h *Handler) toolPermitted(owner toolOwner, name string) (listed, permitted bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	list, listed := h.verified[owner]
	if !listed || h.now().Sub(list.verifiedAt) >= listingTTL {
		return false, false
	}
	_, permitted = list.tools[name]
	return listed, permitted
}

func contains(list []string, name string) bool {
	for _, item := range list {
		if item == name {
			return true
		}
	}
	return false
}

func writeHTTPError(c *gin.Context, status int, message string) {
	c.AbortWithStatusJSON(status, gin.H{"error": message})
}

func writeRPCError(c *gin.Context, status int, id string, code int, message string) {
	doc := ojson.NewDocString(`{"jsonrpc":"2.0","id":null,"error":{}}`)
	if id != "" {
		_ = doc.SetRaw("id", id)
	}
	_ = doc.Set("error.code", code)
	_ = doc.Set("error.message", message)
	c.Data(status, "application/json", doc.Bytes())
	c.Abort()
}
