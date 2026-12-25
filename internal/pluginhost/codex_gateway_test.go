package pluginhost

import (
	"reflect"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexfunding"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestCodexGatewayRouterOnly(t *testing.T) {
	req := pluginapi.SchedulerPickRequest{Options: pluginapi.SchedulerOptions{Metadata: map[string]any{pluginapi.CodexCooldownsKey: map[string]any{"blocked": "test"}}}}
	for _, id := range []string{"other", codexfunding.RouterID} {
		sub := buildSchedulerSubRequest(capabilityRecord{id: id}, req, nil)
		if _, ok := sub.Options.Metadata[pluginapi.CodexCooldownsKey]; ok != (id == codexfunding.RouterID) {
			t.Fatalf("unexpected visibility for %s", id)
		}
	}
}

func TestCodexGatewaySchedulerWire(t *testing.T) {
	blocks := map[string]any{"gateway-0": map[string]any{"model": "gpt-test", "reason": "host_cooldown", "retry_at": "2026-12-20T05:31:29.123456789Z"}}
	req := rpcSchedulerPickRequest{}
	req.Options.Metadata = map[string]any{pluginapi.CodexCooldownsKey: blocks}
	k, _ := wire.Lookup(wire.Plugin, "scheduler.pick")
	f, err := encodeV2(k, wire.Request, req)
	if err != nil {
		t.Fatal(err)
	}
	var got rpcSchedulerPickRequest
	if err = decodeV2(f, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Options.Metadata, req.Options.Metadata) {
		t.Fatalf("deadline lost: %#v", got.Options.Metadata)
	}
}
