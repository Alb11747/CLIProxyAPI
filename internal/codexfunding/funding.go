package codexfunding

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const RouterID = "quota-router-observe"

var ErrDenied = errors.New("codex funding authorization unavailable")

// The process policy is independent of plugin configuration. Reload cannot
// silently downgrade a strict host to the plan-only compatibility bridge.
func Required() bool { return os.Getenv("CLIPROXY_CODEX_FUNDING_REQUIRED") != "" }
func Compatible(id string, p pluginapi.Plugin) bool {
	c := p.Capabilities
	if id != RouterID {
		return !c.SchedulerCodexFundingV1
	}
	return c.Scheduler != nil && c.SchedulerCodexFundingV1 == Required() && (!Required() || (os.Getenv("CLIPROXY_CODEX_FUNDING_REQUIRED") == "1" && p.SchemaVersion >= 16 && p.Metadata.Name == RouterID))
}

type key struct{}
type lifecycleKey struct{}
type turnKey struct{}

// NewTurn scopes the spend fence to one downstream response.create. A
// websocket connection spans many turns and each turn may create multiple
// handler lifecycles (for example, when switching a pinned credential).
func NewTurn(ctx context.Context) context.Context {
	if !Required() {
		return ctx
	}
	return context.WithValue(ctx, turnKey{}, &atomic.Bool{})
}

func Spent(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	if spent, _ := ctx.Value(turnKey{}).(*atomic.Bool); spent != nil {
		return spent.Load()
	}
	spent, _ := ctx.Value(lifecycleKey{}).(*atomic.Bool)
	return spent != nil && spent.Load()
}

// NewLifecycle fences the whole request, including stream bootstrap retries
// which may re-enter credential selection from a sibling context.
func NewLifecycle(ctx context.Context) context.Context {
	if !Required() {
		return ctx
	}
	ctx = context.WithValue(ctx, key{}, (*selection)(nil))
	spent, _ := ctx.Value(turnKey{}).(*atomic.Bool)
	if spent == nil {
		spent = &atomic.Bool{}
	}
	return context.WithValue(ctx, lifecycleKey{}, spent)
}

type selection struct {
	spent *atomic.Bool
	nonce string
	proof atomic.Pointer[grant]
}
type grant struct {
	authID      string
	reservation string
	expires     int64
	sent        atomic.Bool
}

func NewSelection(ctx context.Context) context.Context {
	var token [16]byte
	if Required() {
		rand.Read(token[:])
		spent, _ := ctx.Value(lifecycleKey{}).(*atomic.Bool)
		if spent == nil {
			ctx = NewLifecycle(ctx)
			spent = ctx.Value(lifecycleKey{}).(*atomic.Bool)
		}
		return context.WithValue(ctx, key{}, &selection{spent: spent, nonce: hex.EncodeToString(token[:])})
	}
	return ctx
}
func current(ctx context.Context) *selection {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(key{}).(*selection)
	return s
}
func SendID(ctx context.Context) string {
	if s := current(ctx); s != nil {
		return s.nonce
	}
	return ""
}

func creditIntent(h http.Header) bool {
	allow := false
	for k, v := range h {
		if strings.EqualFold(k, "X-T3-Plan-Only") {
			for _, value := range v {
				if strings.TrimSpace(value) != "" && strings.TrimSpace(value) != "0" {
					return false
				}
			}
		}
		if strings.EqualFold(k, "X-T3-Allow-Credits") {
			if allow || len(v) != 1 || v[0] != "1" {
				return false
			}
			allow = true
		}
	}
	return allow
}

// Bind receives only the authenticated scheduler result, never fields from
// headers, model metadata, or a client-supplied execution identifier.
func Bind(ctx context.Context, req pluginapi.SchedulerPickRequest, resp pluginapi.SchedulerPickResponse, authID, provider string, h http.Header) error {
	if provider != "codex" {
		return nil
	}
	marker := resp.CodexCreditReservation
	if !Required() {
		if marker != nil || (resp.CodexFunding != "" && resp.CodexFunding != "plan") {
			return ErrDenied
		}
		return nil
	}
	s := current(ctx)
	if s == nil || s.nonce != req.CodexSendID || !resp.Handled || resp.Reject || resp.AuthID != authID || authID == "" {
		return ErrDenied
	}
	g := &grant{authID: authID}
	switch resp.CodexFunding {
	case "plan":
		if marker != nil {
			return ErrDenied
		}
	case "credit":
		if !creditIntent(h) || marker == nil || req.RequestID == "" || req.Attempt <= 0 || marker.RequestID != req.RequestID || marker.Attempt != req.Attempt || marker.AuthID != authID || marker.Provider != provider || strings.TrimSpace(resp.CodexWindowID) == "" || marker.WindowID != resp.CodexWindowID || marker.SendID != s.nonce || strings.TrimSpace(marker.ReservationID) == "" || marker.ExpiresAtUnix <= time.Now().Unix() {
			return ErrDenied
		}
		g.reservation, g.expires = marker.ReservationID, marker.ExpiresAtUnix
	default:
		return ErrDenied
	}
	if !s.proof.CompareAndSwap(nil, g) {
		return ErrDenied
	}
	return nil
}

func Check(ctx context.Context, id string) (bool, error) {
	if !Required() {
		return false, nil
	}
	s := current(ctx)
	if s == nil {
		return false, ErrDenied
	}
	g := s.proof.Load()
	if g == nil || g.authID != id || g.sent.Load() || s.spent.Load() {
		return false, ErrDenied
	}
	if g.reservation == "" {
		return false, nil
	}
	if g.expires <= time.Now().Unix() {
		return false, ErrDenied
	}
	return true, nil
}

// Consume before transport ownership, including failures before headers. The
// host nonce prevents reusing a captured response after a process restart.
// Durable reservation uniqueness remains the router ledger's responsibility.
var used = struct {
	sync.Mutex
	ids map[string]int64
}{ids: make(map[string]int64)}

func Consume(ctx context.Context, id string) (bool, error) {
	credit, err := Check(ctx, id)
	if err != nil || !credit {
		return false, err
	}
	g := current(ctx).proof.Load()
	if !g.sent.CompareAndSwap(false, true) || !current(ctx).spent.CompareAndSwap(false, true) {
		return false, ErrDenied
	}
	used.Lock()
	defer used.Unlock()
	now := time.Now().Unix()
	for key, until := range used.ids {
		if until <= now {
			delete(used.ids, key)
		}
	}
	if _, exists := used.ids[g.reservation]; exists || g.expires <= now {
		return false, ErrDenied
	}
	used.ids[g.reservation] = g.expires
	return true, nil
}
