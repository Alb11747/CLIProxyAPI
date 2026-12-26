package config

import "testing"

func TestCodexAppsMCPConfigParsesFromV8(t *testing.T) {
	raw := "config-version: 8\n" +
		"oauth:\n  providers:\n    codex:\n      apps-mcp:\n        enabled: true\n        bindings:\n" +
		"          - caller-sha256: \"" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" + "\"\n" +
		"            auth-id: codex-a.json\n            account-user-id: user-a__acct-a\n            allowed-tools: [\"gmail_search\"]\n"
	cfg, err := ParseConfigBytes([]byte(raw))
	if err != nil {
		t.Fatalf("ParseConfigBytes: %v", err)
	}
	got := cfg.Codex.AppsMCP
	if !got.Enabled || len(got.Bindings) != 1 || got.Bindings[0].AuthID != "codex-a.json" || got.Bindings[0].AccountUserID != "user-a__acct-a" || len(got.Bindings[0].AllowedTools) != 1 {
		t.Fatalf("apps-mcp = %+v", got)
	}
}

func TestCodexAppsMCPConfigDefaultsOff(t *testing.T) {
	cfg, err := ParseConfigBytes([]byte("config-version: 8\n"))
	if err != nil {
		t.Fatalf("ParseConfigBytes: %v", err)
	}
	if cfg.Codex.AppsMCP.Enabled || len(cfg.Codex.AppsMCP.Bindings) != 0 {
		t.Fatalf("apps-mcp default = %+v, want off", cfg.Codex.AppsMCP)
	}
}
