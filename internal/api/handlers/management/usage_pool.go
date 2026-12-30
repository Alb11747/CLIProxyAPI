package management

import (
	"crypto/sha256"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// A credential slot can be reused after sign-in. Bind the entry to the
// resolved bearer without retaining it. Rotation simply causes a miss.
type usageKey struct {
	id, provider, address, workspace string
	identity                         [32]byte
}

func usageIdentity(req *http.Request, auth *coreauth.Auth, own bool, token string) (usageKey, bool) {
	if auth == nil || auth.ID == "" || !own || token == "" || req.Header.Get("Authorization") != "Bearer "+token || req.Method != "GET" || req.Body != nil || req.Host != req.URL.Host {
		return usageKey{}, false
	}
	k := usageKey{id: auth.ID, provider: strings.ToLower(auth.Provider), address: req.URL.String(), identity: sha256.Sum256([]byte(token))}
	switch k.address {
	case "https://api.anthropic.com/api/oauth/usage", "https://api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1":
		return k, k.provider == "claude"
	case "https://chatgpt.com/backend-api/wham/usage":
		k.workspace, _ = auth.Metadata["account_id"].(string)
		if raw, _ := auth.Metadata["id_token"].(string); raw != "" {
			if claims, err := codex.ParseJWTToken(raw); err == nil && claims != nil && claims.GetAccountID() != "" {
				if k.workspace != "" && k.workspace != claims.GetAccountID() {
					return usageKey{}, false
				}
				k.workspace = claims.GetAccountID()
			}
		}
		return k, k.provider == "codex" && k.workspace != "" && req.Header.Get("Chatgpt-Account-Id") == k.workspace
	}
	return usageKey{}, false
}

type usagePool struct {
	mu      sync.Mutex
	entries map[usageKey]*usageSlot
	dropped atomic.Uint64
}

type usageSlot struct {
	taken    time.Time
	response apiCallResponse
}

// Removing the slot also invalidates outstanding reads holding its pointer.
func (p *usagePool) invalidate(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k := range p.entries {
		if k.id == id {
			delete(p.entries, k)
		}
	}
}

func (p *usagePool) begin(k usageKey, req apiCallRequest, lookup bool, now time.Time) (*usageSlot, apiCallResponse) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.entries == nil {
		p.entries = make(map[usageKey]*usageSlot)
	}
	for key, s := range p.entries {
		if !s.taken.IsZero() && now.Sub(s.taken) > time.Hour {
			delete(p.entries, key)
		}
	}
	s := p.entries[k]
	if s == nil {
		if len(p.entries) >= usageCheckCacheLimit {
			for key := range p.entries {
				delete(p.entries, key)
				break
			}
		}
		s = &usageSlot{}
		p.entries[k] = s
	}
	if lookup && !s.taken.IsZero() && (req.TakenAfter == nil || s.taken.After(*req.TakenAfter)) &&
		(req.MaxAge == nil || *req.MaxAge >= time.Hour.Milliseconds() || now.Sub(s.taken) <= time.Duration(*req.MaxAge)*time.Millisecond) {
		out := s.response
		taken, hit := s.taken, true
		out.TakenAt = &taken
		out.FromPool = &hit
		return s, out
	}
	return s, apiCallResponse{}
}

func (p *usagePool) save(k usageKey, s *usageSlot, at time.Time, out apiCallResponse) {
	if !smallUsageCheckResponse(out) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// Independent requests can complete out of order.
	if p.entries[k] == s && at.After(s.taken) {
		s.taken = at
		s.response = out
	}
}

func (h *Handler) submitReading(k usageKey, started, ended time.Time, body []byte) {
	host := h.pluginHostSnapshot()
	if host == nil || len(body) > usageCheckResponseLimit {
		h.readings.dropped.Add(1)
		return
	}
	host.SubmitUsageReading(pluginapi.UsageReading{AuthID: k.id, Provider: k.provider, Address: k.address, TakenAt: started, CompletedAt: ended, Body: string(body)})
}
