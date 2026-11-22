package registry

import "testing"

func TestTemporaryCapacityKeepsRegisteredModelDiscoverable(t *testing.T) {
	for _, reason := range []string{"transient_rate_limit", "transient_error"} {
		t.Run(reason, func(t *testing.T) {
			r := newTestModelRegistry()
			const model = "gpt-6.2-sol"
			for _, client := range []string{"limited", "revoked"} {
				r.RegisterClient(client, "codex", []*ModelInfo{{ID: model}})
			}
			r.SuspendClientModel("revoked", model, "unauthorized")
			checkCatalog := func(want int) {
				t.Helper()
				if len(r.GetAvailableModels("openai")) != want || len(r.GetAvailableModelInfos()) != want ||
					len(r.GetAvailableModelsByProvider("codex")) != want {
					t.Fatalf("expected %d model(s) in all catalog views", want)
				}
			}
			checkCatalog(1)
			r.SuspendClientModel("limited", model, reason)
			checkCatalog(1)
			if count := r.GetModelCount(model); count != 0 {
				t.Fatalf("scheduler reported %d available clients during cooldown", count)
			}
			r.UnregisterClient("limited")
			checkCatalog(0)
		})
	}
}
