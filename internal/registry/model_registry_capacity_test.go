package registry

import "testing"

func TestTemporaryCapacityKeepsRegisteredModelDiscoverable(t *testing.T) {
	for _, tc := range []struct {
		provider string
		reason   string
		listed   int
	}{
		{provider: "codex", reason: SuspendReasonCodexCapacity, listed: 1},
		{provider: "codex", reason: "transient_rate_limit"},
		{provider: "claude", reason: "transient_error"},
	} {
		t.Run(tc.provider+"/"+tc.reason, func(t *testing.T) {
			r := newTestModelRegistry()
			const model = "gpt-6.2-sol"
			for _, client := range []string{"limited", "revoked"} {
				r.RegisterClient(client, tc.provider, []*ModelInfo{{ID: model}})
			}
			r.SuspendClientModel("revoked", model, "unauthorized")
			checkCatalog := func(want int) {
				t.Helper()
				if len(r.GetAvailableModels("openai")) != want || len(r.GetAvailableModelInfos()) != want ||
					len(r.GetAvailableModelsByProvider(tc.provider)) != want {
					t.Fatalf("expected %d model(s) in all catalog views", want)
				}
			}
			checkCatalog(1)
			r.SuspendClientModel("limited", model, tc.reason)
			checkCatalog(tc.listed)
			if count := r.GetModelCount(model); count != 0 {
				t.Fatalf("scheduler reported %d available clients during cooldown", count)
			}
			r.UnregisterClient("limited")
			checkCatalog(0)
		})
	}
}
