package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestRejectClaudeCloakingSurvivesConfigSnapshots(t *testing.T) {
	for _, input := range []string{
		"reject-claude-cloaking: true\n",
		"config-version: 8\nupstream:\n  claude:\n    reject-claude-cloaking: true\n",
	} {
		cfg, err := ParseConfigBytes([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
		snapshot, errMarshal := yaml.Marshal(cfg)
		if errMarshal != nil {
			t.Fatal(errMarshal)
		}
		restored, errRestore := ParseConfigBytes(snapshot)
		if errRestore != nil {
			t.Fatal(errRestore)
		}
		for _, view := range []*Config{cfg, cfg.ForAPIKey(), cfg.CloneForRuntime(), restored} {
			if !view.RejectClaudeCloaking {
				t.Fatal("snapshot or API-key view lost shared reject-claude-cloaking policy")
			}
		}
	}
}
