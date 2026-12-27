package pluginhost

import (
	"context"
	"fmt"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexfunding"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestCodexFundingPairing(t *testing.T) {
	const id = codexfunding.RouterID
	for _, strict := range []bool{true, false} {
		t.Run(fmt.Sprint(strict), func(t *testing.T) {
			mode := ""
			if strict {
				mode = "1"
			}
			t.Setenv("CLIPROXY_CODEX_FUNDING_REQUIRED", mode)
			client := func(capable bool) *lifecycleTestClient {
				return &lifecycleTestClient{call: func(_ context.Context, method string, _ []byte) ([]byte, error) {
					switch method {
					case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
						p := validTestPlugin(id)
						p.Capabilities.Scheduler = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
							return pluginapi.SchedulerPickResponse{}, nil
						})
						p.Capabilities.SchedulerCodexFundingV1 = capable
						return lifecycleRegistrationResult(p)
					case pluginabi.MethodPluginQuiesce:
						return marshalRPCResult(rpcEmptyResponse{})
					default:
						return nil, fmt.Errorf("unexpected %s", method)
					}
				}}
			}
			dir, _ := makeVersionedPluginDir(t, id, "1.0.0")
			cfg := func(v string) *config.Config {
				c := versionedPluginHostConfig(t, dir, v)
				c.Plugins.Configs[id] = c.Plugins.Configs["alpha"]
				delete(c.Plugins.Configs, "alpha")
				return c
			}
			invalid := NewForTest(&sequencePluginLoader{clients: []pluginClient{client(!strict)}})
			t.Cleanup(invalid.ShutdownAll)
			invalid.ApplyConfig(t.Context(), cfg("1.0.0"))
			if invalid.FundingReady(cfg("1.0.0")) || invalid.PluginLoaded(id) || invalid.HasScheduler() {
				t.Fatal("incompatible startup")
			}
			old, bad := client(strict), client(!strict)
			h := NewForTest(&sequencePluginLoader{clients: []pluginClient{old, bad}})
			t.Cleanup(h.ShutdownAll)
			h.ApplyConfig(t.Context(), cfg("1.0.0"))
			if !h.FundingReady(cfg("1.0.0")) || !h.PluginLoaded(id) || !h.HasScheduler() {
				t.Fatal("initial pair rejected")
			}
			writeVersionedPluginFile(t, dir, id, "2.0.0")
			h.ApplyConfig(t.Context(), cfg("2.0.0"))
			if !h.PluginLoaded(id) || !h.HasScheduler() || old.shutdownCalls.Load() != 0 || bad.shutdownCalls.Load() != 1 {
				t.Fatal("failed downgrade did not restore active scheduler")
			}
			if strict {
				h.ApplyConfig(t.Context(), &config.Config{})
				if !h.HasScheduler() {
					t.Fatal("strict scheduler removal")
				}
			}
		})
	}
}
