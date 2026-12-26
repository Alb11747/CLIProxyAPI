# Codex Apps MCP gateway

`POST|DELETE /backend-api/codex/apps/mcp` exposes the ChatGPT-hosted Codex Apps MCP server to MCP clients that are not Codex, such as Claude Code. Codex Apps is the `codex_apps` server Codex itself uses. Codex reaches it over streamable HTTP at `https://chatgpt.com/backend-api/ps/mcp` with the account's ChatGPT OAuth token and `ChatGPT-Account-ID` (`codex-rs/codex-mcp/src/mcp/mod.rs`, `codex_apps_mcp_server_config`). The gateway reuses the proxy's Codex OAuth credentials for the same call. The implementation is in `internal/codexappsmcp`.

## Configuration

```yaml
oauth:
  providers:
    codex:
      apps-mcp:
        enabled: true
        bindings:
          - caller-sha256: "<lowercase hex sha256 of the client API key>"
            auth-id: "codex-user@example.com.json"
            account-user-id: "<chatgpt_account_user_id claim of its access token>"
            allowed-tools: ["<exact upstream tool name>"]
```

Compute a hash without echoing the key, for example `printf %s "$KEY" | sha256sum`. Configuration is hot-reloaded and checked on every request. Tool calls recheck the binding and the credential after upload and any discovery, immediately before forwarding. After changing a binding, list the tools again in running clients, because they keep the old list.

`account-user-id` names the one ChatGPT user and account the caller may reach. It is the claim `chatgpt_account_user_id` under `https://api.openai.com/auth` in the credential's access token, and refreshing the token keeps it.

## Client setup

Configure a streamable-HTTP MCP server with URL `http://<proxy>/backend-api/codex/apps/mcp` and header `Authorization: Bearer <client API key>`.

## Policy (fails closed)

- **Identity.** A caller with no binding, a duplicate binding or a malformed binding gets 403. Each binding names exactly one Codex OAuth auth and the account in it. The auth ID is only a file name, so every request checks that the access token about to be sent belongs to that account. A credential whose attributes replace the token or the account header (`api_key`, or a custom `Authorization` or `Chatgpt-Account-Id` header) is refused. If another account's sign-in lands under the same file name, running and new sessions get 403. API-key Codex credentials are refused. Routing, account pins, fallback and reinitialization never pick another identity. A disabled or removed auth returns 403 and ends the session.
- **Sessions.** The proxy issues its own `Mcp-Session-Id`, bound to the caller and the auth. It never exposes the upstream session ID. Sessions expire after 30 idle minutes, and each caller can have at most 64. Opening another evicts the least recently used session. Sessions live in memory. Unknown or ended sessions return 404 so clients can reinitialize. If the binding moves to another auth or account, or upstream answers 404 or 401/403, the session ends. Upstream 401 and 403 return 502 identifying the Codex sign-in.
- **Methods.** Only `initialize`, `ping`, `tools/list`, `tools/call`, `notifications/initialized` and `notifications/cancelled` are forwarded. Batches, client responses, duplicate or case-variant keys, and unknown members are rejected. The upstream body is re-encoded from strictly parsed fields. Client capabilities and clientInfo are replaced, so the server cannot send elicitation, sampling or roots requests. `GET` (the server-initiated stream) returns 405.
- **Tools.** `tools/list` returns only tools that the binding lists and that upstream annotates `readOnlyHint: true`. `tools/call` additionally requires that a verified listing for this caller and account showed the tool. The gateway fetches one upstream page before a call if no listing exists or it is at least 30 minutes old. Later pages do not extend that lifetime. Clients can list further pages explicitly. Write tools are not supported.
- **Responses.** Only the JSON-RPC response to the forwarded request is returned, always as `application/json`. An SSE upstream body is reduced to that response, and server requests and notifications are dropped. Upstream bodies on errors are not passed through.
- **Upstream.** The URL and headers are fixed. The gateway’s POST and DELETE requests to this endpoint use no model quota and remain available under `CLIPROXY_CODEX_FUNDING_REQUIRED`. The caller's `Authorization` and other headers are never forwarded. Redirects are never followed, because the executor client runs with `WithRedirectsDisabled`, and a 3xx returns 502 without `Location`.
- **Logging.** The path is excluded from request-body logging.

## Deferred

- **Write tools.** These need an approval channel the proxy can enforce, such as per-call user confirmation. Revisit if a user needs a specific write tool.
- **Plugin form.** CPA plugins cannot register client-authenticated routes. Their routes are management or resource routes behind the management key. They also cannot select an auth without receiving raw tokens. A plugin version needs new ABI for both. Revisit if the ABI gains client routes.
- **Server-initiated stream (`GET`) and progress notifications.** These were dropped to keep the filter simple. Revisit if a client needs `listChanged` or progress.
- **CLIProxyAPIHome.** Home-dispatched auths that are not in the local manager fail closed (403).
