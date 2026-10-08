package session

import (
	"testing"
	"time"
)

func TestPeekSessionPreservesLiveAndExpiredLCPState(t *testing.T) {
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{TTL: time.Minute, NowFunc: func() time.Time { return now }})
	sessionID := matcher.Bind("lcp:v1:gemini:model:caller", turnsFromTexts("first", "second"), "auth")
	if sessionID == "" {
		t.Fatal("no binding")
	}
	groups, prefixes, generation, operations := matcher.groupCount, matcher.prefixCount, matcher.accessCounter, matcher.operations
	front := matcher.lru.Front()
	group := front.Value.(*lcpGroup)
	expiresAt, accessNumber := group.expiresAt, group.lastAccessNumber
	for _, expired := range []bool{false, true} {
		if expired {
			now = now.Add(2 * time.Minute)
		}
		auths, _, ok := matcher.PeekSession(sessionID)
		if ok == expired || (!expired && (len(auths) != 1 || auths[0] != "auth")) {
			t.Fatalf("expired=%v peek=%v %v", expired, auths, ok)
		}
		if matcher.groupCount != groups || matcher.prefixCount != prefixes || matcher.accessCounter != generation || matcher.operations != operations ||
			matcher.lru.Front() != front || !group.expiresAt.Equal(expiresAt) || group.lastAccessNumber != accessNumber {
			t.Fatal("peek changed LCP groups, prefixes, TTL, generation, or LRU state")
		}
	}
	if _, _, ok := matcher.LookupSession(sessionID); ok || matcher.groupCount != 0 {
		t.Fatal("ordinary lookup no longer cleans expired groups")
	}
}
