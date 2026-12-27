package auth

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestPluginSchedulerObservesAffinityWithoutChangingCache(t *testing.T) {
	selector := NewSessionAffinitySelector(nil)
	defer selector.Stop()
	m := NewManager(nil, selector, nil)
	auth := &Auth{ID: "bound-auth", Provider: "gemini"}
	if _, err := m.Register(context.Background(), auth); err != nil {
		t.Fatal(err)
	}
	key := "gemini::session:observed::model"
	selector.cache.Set(key, auth.ID)
	selector.cache.Set("gemini::session:expired::model", auth.ID)
	selector.cache.mu.Lock()
	expired := selector.cache.entries["gemini::session:expired::model"]
	expired.expiresAt = time.Now().Add(-time.Hour)
	selector.cache.entries["gemini::session:expired::model"] = expired
	before := selector.cache.entries[key]
	order := selector.cache.evictionOrder.Front()
	selector.cache.mu.Unlock()
	scheduler := &fakePluginScheduler{}
	m.SetPluginScheduler(scheduler)
	ctx := cliproxyexecutor.NextSelectionAttempt(cliproxyexecutor.WithRequestExecutionID(context.Background(), "lifecycle"))
	metadata := map[string]any{cliproxyexecutor.CanonicalSessionIDMetadataKey: "session:observed"}
	_, handled, _, err := m.pickViaPluginScheduler(ctx, scheduler, "gemini", nil, "model", cliproxyexecutor.Options{Metadata: metadata}, nil, []*Auth{auth}, nil, nil)
	if err != nil || handled {
		t.Fatalf("observe-only scheduler = %v %v", handled, err)
	}
	req := scheduler.requests[0]
	if req.RequestID != "lifecycle" || req.Attempt != 1 || req.HostAffinityAuthID != auth.ID || req.HostAffinityStatus != pluginapi.HostAffinityStatusBound {
		t.Fatalf("observation = %#v", req)
	}
	if found, status := m.LookupSessionAffinity("gemini", "model", "session:observed"); status != "bound" || found.ID != auth.ID {
		t.Fatalf("plugin installed lookup = %v %s", found, status)
	}
	if found, status := m.LookupSessionAffinity("gemini", "model", "session:expired"); status != "unbound" || found != nil {
		t.Fatalf("expired lookup = %v %s", found, status)
	}
	selector.cache.mu.RLock()
	defer selector.cache.mu.RUnlock()
	if !reflect.DeepEqual(before, selector.cache.entries[key]) || selector.cache.evictionOrder.Front() != order || len(selector.cache.entries) != 2 {
		t.Fatal("observation changed TTL, entries, aliases, or eviction order")
	}
	if !reflect.DeepEqual(metadata, map[string]any{cliproxyexecutor.CanonicalSessionIDMetadataKey: "session:observed"}) {
		t.Fatal("observation changed request metadata")
	}
}

func TestObserveOnlyPluginKeepsStockSelectionSequence(t *testing.T) {
	for _, affinity := range []bool{false, true} {
		t.Run(map[bool]string{false: "round_robin", true: "affinity"}[affinity], func(t *testing.T) {
			run := func(observe bool) []string {
				var selector Selector = &RoundRobinSelector{}
				if affinity {
					s := NewSessionAffinitySelector(nil)
					defer s.Stop()
					selector = s
				}
				m := NewManager(nil, selector, nil)
				m.RegisterExecutor(schedulerTestExecutor{provider: "gemini"})
				for _, id := range []string{"observed-a", "observed-b", "observed-c"} {
					if _, err := m.Register(context.Background(), &Auth{ID: id, Provider: "gemini", Status: StatusActive}); err != nil {
						t.Fatal(err)
					}
					registry.GetGlobalRegistry().RegisterClient(id, "gemini", []*registry.ModelInfo{{ID: "observed-model"}})
					defer registry.GetGlobalRegistry().UnregisterClient(id)
				}
				plugin := &fakePluginScheduler{}
				if observe {
					m.SetPluginScheduler(plugin)
				}
				var selected []string
				for _, sessionID := range []string{"first", "second", "first", "third", "second"} {
					opts := cliproxyexecutor.Options{Headers: map[string][]string{"X-Claude-Code-Session-Id": {sessionID}}, Metadata: map[string]any{}}
					auth, _, err := m.pickNext(context.Background(), "gemini", "observed-model", opts, nil)
					if err != nil {
						t.Fatal(err)
					}
					selected = append(selected, auth.ID)
				}
				if observe && plugin.calls != len(selected) {
					t.Fatalf("plugin calls=%d selections=%d", plugin.calls, len(selected))
				}
				if observe && affinity && (plugin.requests[2].HostAffinityStatus != "bound" || plugin.requests[2].HostAffinityAuthID != selected[0]) {
					t.Fatalf("returning session observation = %#v", plugin.requests[2])
				}
				return selected
			}
			baseline, observed := run(false), run(true)
			if !reflect.DeepEqual(baseline, observed) {
				t.Fatalf("baseline=%v observed=%v", baseline, observed)
			}
		})
	}
}
