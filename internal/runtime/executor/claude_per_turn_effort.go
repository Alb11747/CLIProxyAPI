package executor

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Per-turn effort directives (upstream.claude.per-turn-effort).
//
// Claude Code in gateway mode (CLAUDE_CODE_USE_GATEWAY=1, which T3 needs for
// structured rate_limit_event quota recovery) sends an effort change only as
// the top-level output_config.effort. Once earlier assistant turns carry
// thinking, Anthropic then re-renders the conversation from the first assistant
// turn, so a High→Medium switch read ~69% instead of ~99% of the cached prefix.
// Without gateway mode, Claude Code instead marks the effort inside the
// conversation: messages[i].output_config.effort on the mid-conversation
// system message of the turn where the effort became active (the first one for
// the initial effort), plus the per-turn-control-2026-07-01 beta. Measured
// 2026-11-14 with Claude Code 2.1.325 on Haiku 5.5: native gateway=0 99.44%,
// gateway=1 85.76%, gateway=1 with these proxy-injected directives 99.45%.
//
// The proxy reproduces that shape. A directive must stay byte-stable at the
// turn where it was first sent, and the client does not resend it, so the proxy
// remembers each conversation's directive positions for the prompt-cache
// lifetime. Losing that memory (restart, expiry, eviction, toggling the setting)
// drops the earlier directives from the next request, so that one request reads
// the cache only up to the first system message; the record then restarts at
// its latest system message and later turns are cached normally again.
//
// The top-level effort is never changed. The directive in effect for the new
// turn always equals it; when that cannot be arranged the request is sent
// without any directives, exactly as before.

const (
	claudePerTurnEffortTTL        = 2 * time.Hour
	claudePerTurnEffortMaxEntries = 8192
)

type claudePerTurnEffortMark struct {
	index  int
	digest string
	effort string
}

type claudePerTurnEffortEntry struct {
	marks   []claudePerTurnEffortMark
	expires time.Time
}

type claudePerTurnEffortStore struct {
	mu      sync.Mutex
	entries map[string]claudePerTurnEffortEntry
	now     func() time.Time
}

var defaultClaudePerTurnEffortStore = newClaudePerTurnEffortStore(time.Now)

func newClaudePerTurnEffortStore(now func() time.Time) *claudePerTurnEffortStore {
	return &claudePerTurnEffortStore{entries: make(map[string]claudePerTurnEffortEntry), now: now}
}

// update plans against the stored marks and records the result atomically, so
// concurrent requests of one conversation cannot interleave a stale plan. The
// record is committed before the upstream answers: a failed request is resent
// with the same history (same plan) or with a new turn (planned afresh), and a
// resend of the same turn with another effort replaces that turn's mark.
func (s *claudePerTurnEffortStore) update(key string, plan func(prior []claudePerTurnEffortMark) ([]claudePerTurnEffortMark, bool)) ([]claudePerTurnEffortMark, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var prior []claudePerTurnEffortMark
	if entry, ok := s.entries[key]; ok && s.now().Before(entry.expires) {
		prior = entry.marks
	}
	marks, ok := plan(prior)
	if ok {
		s.storeLocked(key, marks)
	}
	return marks, ok
}

func (s *claudePerTurnEffortStore) store(key string, marks []claudePerTurnEffortMark) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.storeLocked(key, marks)
}

func (s *claudePerTurnEffortStore) storeLocked(key string, marks []claudePerTurnEffortMark) {
	now := s.now()
	if _, exists := s.entries[key]; !exists && len(s.entries) >= claudePerTurnEffortMaxEntries {
		s.evictLocked(now)
	}
	s.entries[key] = claudePerTurnEffortEntry{marks: marks, expires: now.Add(claudePerTurnEffortTTL)}
}

// evictLocked drops expired entries, then the one closest to expiry if the
// store is still full. A lost record only costs that conversation one directive
// restart, so approximate LRU is sufficient.
func (s *claudePerTurnEffortStore) evictLocked(now time.Time) {
	oldestKey := ""
	var oldest time.Time
	for key, entry := range s.entries {
		if !now.Before(entry.expires) {
			delete(s.entries, key)
			continue
		}
		if oldestKey == "" || entry.expires.Before(oldest) {
			oldestKey, oldest = key, entry.expires
		}
	}
	if len(s.entries) >= claudePerTurnEffortMaxEntries && oldestKey != "" {
		delete(s.entries, oldestKey)
	}
}

// claudeModelAcceptsPerTurnEffort lists models verified on 2026-11-14 to accept
// messages[].output_config.effort with per-turn-control-2026-07-01. Others keep
// top-level effort only, because an unsupported model rejects the request.
func claudeModelAcceptsPerTurnEffort(model string) bool {
	model = claudeCanonicalModel(model)
	for _, prefix := range []string{"claude-haiku-5-5", "claude-sonnet-5-5", "claude-opus-5-5", "claude-fable-5-1", "claude-fable-5-2"} {
		if strings.HasPrefix(model, prefix) {
			return true
		}
	}
	return false
}

func claudeBodyHasPerMessageEffort(body []byte) bool {
	found := false
	gjson.GetBytes(body, "messages").ForEach(func(_, msg gjson.Result) bool {
		if msg.Get("output_config.effort").Exists() {
			found = true
		}
		return !found
	})
	return found
}

// claudeMessageTextDigest hashes a message's role and text only. Claude Code
// rewrites earlier system messages between turns (block array with a cache
// marker becomes a plain string), which must not invalidate a mark.
func claudeMessageTextDigest(msg gjson.Result) string {
	h := sha256.New()
	h.Write([]byte(msg.Get("role").String()))
	h.Write([]byte{0})
	content := msg.Get("content")
	// Text only, so one text block and its string form agree.
	if content.Type == gjson.String {
		h.Write([]byte(content.String()))
		h.Write([]byte{0})
	} else {
		content.ForEach(func(_, block gjson.Result) bool {
			h.Write([]byte(block.Get("text").String()))
			h.Write([]byte{0})
			return true
		})
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// claudePerTurnEffortKey identifies a conversation by the caller's metadata
// (Claude Code puts its account and session there), the model and the first
// message's text. The model keeps a side request on another model, which may
// run at another effort over the same history, from rewriting the main
// conversation's record; switching models already starts a new cache. Marks
// are also verified against message digests, so a collision cannot attach a
// directive to a different message.
func claudePerTurnEffortKey(callerUserID string, body []byte) string {
	first := gjson.GetBytes(body, "messages.0")
	if callerUserID == "" || !first.Exists() {
		return ""
	}
	h := sha256.New()
	h.Write([]byte(callerUserID))
	h.Write([]byte{0})
	h.Write([]byte(claudeCanonicalModel(gjson.GetBytes(body, "model").String())))
	h.Write([]byte{0})
	h.Write([]byte(claudeMessageTextDigest(first)))
	return hex.EncodeToString(h.Sum(nil))
}

// planClaudePerTurnEffort returns the marks for this request given the
// conversation's previous marks, or ok=false when no directive should be sent.
func planClaudePerTurnEffort(body []byte, prior []claudePerTurnEffortMark) (marks []claudePerTurnEffortMark, ok bool) {
	effort := strings.TrimSpace(gjson.GetBytes(body, "output_config.effort").String())
	if effort == "" {
		return nil, false
	}
	messages := gjson.GetBytes(body, "messages").Array()
	lastSystem := -1
	for i, msg := range messages {
		if msg.Get("role").String() == "system" {
			lastSystem = i
		}
	}
	if lastSystem < 0 {
		return nil, false
	}
	// Keep prior marks while history still matches; a rewound or compacted
	// conversation invalidates the first mismatched mark and everything after.
	for _, mark := range prior {
		if mark.index >= len(messages) || claudeMessageTextDigest(messages[mark.index]) != mark.digest {
			break
		}
		marks = append(marks, mark)
	}
	if n := len(marks); n == 0 || marks[n-1].effort != effort {
		current := claudePerTurnEffortMark{index: lastSystem, digest: claudeMessageTextDigest(messages[lastSystem]), effort: effort}
		switch {
		case n == 0 || lastSystem > marks[n-1].index:
			marks = append(marks, current)
		case lastSystem == marks[n-1].index:
			// The same turn resent with another effort, e.g. a retry after a change.
			marks[n-1] = current
		default:
			return nil, false
		}
	}
	return marks, true
}

// applyClaudePerTurnEffort adds per-turn effort directives to a final Anthropic
// Messages body. It leaves bodies untouched when the caller already sends its
// own directives, the model is not verified, the caller has no session
// metadata, the request is a probe or helper, or no system message can carry
// the directive.
func applyClaudePerTurnEffort(store *claudePerTurnEffortStore, callerUserID string, body []byte) []byte {
	if !claudeModelAcceptsPerTurnEffort(gjson.GetBytes(body, "model").String()) || claudeBodyHasPerMessageEffort(body) ||
		helps.IsClaudeProbeOrHelperRequest(body) {
		return body
	}
	key := claudePerTurnEffortKey(callerUserID, body)
	if key == "" {
		return body
	}
	marks, ok := store.update(key, func(prior []claudePerTurnEffortMark) ([]claudePerTurnEffortMark, bool) {
		return planClaudePerTurnEffort(body, prior)
	})
	if !ok {
		return body
	}
	out := body
	for _, mark := range marks {
		updated, err := sjson.SetBytes(out, "messages."+strconv.Itoa(mark.index)+".output_config.effort", mark.effort)
		if err != nil {
			return body
		}
		out = updated
	}
	return out
}

func (e *ClaudeExecutor) applyPerTurnEffortIfEnabled(baseURL string, originalPayload, body []byte) []byte {
	if e == nil || e.cfg == nil || !e.cfg.Claude.PerTurnEffort || !isAnthropicUpstreamBase(baseURL) {
		return body
	}
	return applyClaudePerTurnEffort(defaultClaudePerTurnEffortStore, gjson.GetBytes(originalPayload, "metadata.user_id").String(), body)
}
