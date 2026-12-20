package registry

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestCodexDisplayNamesSurviveCatalogRefresh(t *testing.T) {
	original := getModels()
	t.Cleanup(func() {
		modelsCatalogStore.mu.Lock()
		modelsCatalogStore.data = original
		modelsCatalogStore.mu.Unlock()
	})

	legacy := []*ModelInfo{
		{ID: "gpt-6.1-sol", DisplayName: "GPT 6.1 Sol"},
		{ID: "gpt-6-astra", DisplayName: "GPT 6.0 Astra"},
		{ID: "gpt-6-sol", DisplayName: "GPT 6.0 Sol"},
		{ID: "gpt-6-luna", DisplayName: "GPT 6.0 Luna"},
		{ID: "gpt-5.6-sol", DisplayName: "GPT 5.6 Sol"},
		{ID: "gpt-5.6-terra", DisplayName: "GPT 5.6 Terra"},
		{ID: "gpt-5.6-luna", DisplayName: "GPT 5.6 Luna"},
		{ID: "gpt-5.5", DisplayName: "GPT 5.5"},
		{ID: "custom-sol", DisplayName: "GPT 6.1 Sol"},
	}
	want := []string{"GPT-6.1-Sol", "GPT-6-Astra", "GPT-6-Sol", "GPT-6-Luna", "GPT-5.6-Sol", "GPT-5.6-Terra", "GPT-5.6-Luna", "GPT-5.5", "GPT 6.1 Sol"}
	catalog := &staticModelsJSON{Devin: legacy}
	catalog.CodexFree, catalog.CodexTeam, catalog.CodexPlus, catalog.CodexPro = legacy, legacy, legacy, legacy
	data, err := json.Marshal(catalog)
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"startup", "refresh"} {
		t.Run(source, func(t *testing.T) {
			if source == "startup" {
				if _, err := publishCatalogBytes(data); err != nil {
					t.Fatal(err)
				}
			} else if changed, err := publishCatalogBytes(data); err != nil || len(changed) != 0 {
				t.Fatalf("unchanged legacy refresh: providers %v, error %v", changed, err)
			}
			got := getModels()
			for _, models := range [][]*ModelInfo{got.CodexFree, got.CodexTeam, got.CodexPlus, got.CodexPro} {
				for i, model := range models {
					expected := *legacy[i]
					expected.DisplayName = want[i]
					// The catalog loader also derives the configuration-update flag.
					expected.SupportConfigurationUpdate = model.SupportConfigurationUpdate
					if !reflect.DeepEqual(model, &expected) {
						t.Errorf("model %s = %+v, want %+v", model.ID, model, expected)
					}
				}
			}
			if got.Devin[0].DisplayName != legacy[0].DisplayName {
				t.Fatal("changed non-Codex display name")
			}
			if got := LookupStaticModelInfo("gpt-6-astra").DisplayName; got != "GPT-6-Astra" {
				t.Fatalf("static display name = %q", got)
			}
		})
	}
	legacy[0].DisplayName = "My configured Sol"
	data, err = json.Marshal(catalog)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishCatalogBytes(data); err != nil {
		t.Fatal(err)
	}
	if got := GetCodexProModels()[0].DisplayName; got != "My configured Sol" {
		t.Fatalf("custom display name = %q", got)
	}
}

func TestDetectChangedProviders_CodexConfigurationUpdate(t *testing.T) {
	oldData, newData := &staticModelsJSON{}, &staticModelsJSON{}
	oldData.CodexFree = []*ModelInfo{{ID: "gpt-6-luna"}}
	newData.CodexFree = []*ModelInfo{{ID: "gpt-6-luna", SupportConfigurationUpdate: true}}

	changed := detectChangedProviders(oldData, newData)
	if len(changed) != 1 || changed[0] != "codex" {
		t.Fatalf("configuration_update-only change: got providers %v, want [codex]", changed)
	}
}

func TestDetectChangedProviders_KimiAliases(t *testing.T) {
	oldData := &staticModelsJSON{
		Kimi: []*ModelInfo{{ID: "kimi-k2"}},
	}
	newData := &staticModelsJSON{
		Kimi: []*ModelInfo{{ID: "kimi-k2"}, {ID: "kimi-k3"}},
	}

	changed := detectChangedProviders(oldData, newData)
	expected := map[string]bool{
		"kimi":     false,
		"kimi-ai":  false,
		"kimi.ai":  false,
		"kimi.com": false,
	}

	for _, p := range changed {
		if _, ok := expected[p]; ok {
			expected[p] = true
		}
	}

	for p, found := range expected {
		if !found {
			t.Errorf("expected changed provider %q to be reported, got %v", p, changed)
		}
	}
}
