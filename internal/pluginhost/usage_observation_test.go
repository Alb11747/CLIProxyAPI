package pluginhost

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"

	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestUsageObservationSurvivesAdapterAndRPC(t *testing.T) {
	initial := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	later := initial.Add(time.Minute)
	want := coreusage.Record{
		ExecutionRequestID:        "lifecycle",
		RequestID:                 "reporter",
		Attempt:                   2,
		ResponseHeaders:           http.Header{"X-Request-Id": {"upstream"}, "X-Codex-Primary-Used-Percent": {"30"}},
		ResponseHeadersCapturedAt: initial,
		ResponseHeaderCapturedAt:  map[string]time.Time{"X-Request-Id": initial, "X-Codex-Primary-Used-Percent": later},
	}
	var rpcRecord pluginapi.UsageRecord
	lookup := newTestSymbolLookup(&testPlugin{registerResult: pluginapi.Plugin{
		Metadata:     pluginapi.Metadata{Name: "usage-observation", Version: "1.0.0", Author: "test", GitHubRepository: "https://github.com/router-for-me/CLIProxyAPI"},
		Capabilities: pluginapi.Capabilities{UsagePlugin: usagePluginFunc(func(_ context.Context, record pluginapi.UsageRecord) { rpcRecord = record })},
	}})
	plugin, err := registerRPCPlugin(context.Background(), nil, "usage-observation", lookup, pluginabi.MethodPluginRegister, nil)
	if err != nil {
		t.Fatal(err)
	}
	var adapterRecord pluginapi.UsageRecord
	host := newHostWithRecords(capabilityRecord{id: "usage-observation", plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
		UsagePlugin: usagePluginFunc(func(ctx context.Context, record pluginapi.UsageRecord) {
			adapterRecord = record
			plugin.Capabilities.UsagePlugin.HandleUsage(ctx, record)
		}),
	}}})
	adapter := &usageAdapter{host: host, pluginID: "usage-observation"}
	adapter.HandleUsage(context.Background(), want)
	if rpcRecord.ExecutionRequestID != want.ExecutionRequestID || rpcRecord.RequestID != want.RequestID || rpcRecord.Attempt != want.Attempt ||
		!rpcRecord.ResponseHeadersCapturedAt.Equal(initial) || !reflect.DeepEqual(rpcRecord.ResponseHeaderCapturedAt, want.ResponseHeaderCapturedAt) ||
		!reflect.DeepEqual(rpcRecord.ResponseHeaders, want.ResponseHeaders) {
		t.Fatalf("RPC observation = %#v", rpcRecord)
	}
	adapterRecord.ResponseHeaderCapturedAt["X-Request-Id"] = later
	adapterRecord.ResponseHeaders["X-Request-Id"][0] = "mutated"
	if !want.ResponseHeaderCapturedAt["X-Request-Id"].Equal(initial) || want.ResponseHeaders.Get("X-Request-Id") != "upstream" {
		t.Fatal("plugin mutations changed the usage record")
	}
}
