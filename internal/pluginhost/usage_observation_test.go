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
	fiveMinutes, oneHour := int64(0), int64(20)
	want := coreusage.Record{
		ExecutionRequestID:        "lifecycle",
		RequestID:                 "reporter",
		Attempt:                   2,
		Detail:                    coreusage.Detail{CacheCreationTokens: 20, CacheCreation5mTokens: &fiveMinutes, CacheCreation1hTokens: &oneHour},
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
		!reflect.DeepEqual(rpcRecord.ResponseHeaders, want.ResponseHeaders) ||
		rpcRecord.Detail.CacheCreation5mTokens == nil || *rpcRecord.Detail.CacheCreation5mTokens != 0 ||
		rpcRecord.Detail.CacheCreation1hTokens == nil || *rpcRecord.Detail.CacheCreation1hTokens != 20 || rpcRecord.Detail.CacheCreationTokens != 20 {
		t.Fatalf("RPC observation = %#v", rpcRecord)
	}
	adapterRecord.ResponseHeaderCapturedAt["X-Request-Id"] = later
	adapterRecord.ResponseHeaders["X-Request-Id"][0] = "mutated"
	*adapterRecord.Detail.CacheCreation5mTokens = 99
	*adapterRecord.Detail.CacheCreation1hTokens = 99
	if !want.ResponseHeaderCapturedAt["X-Request-Id"].Equal(initial) || want.ResponseHeaders.Get("X-Request-Id") != "upstream" {
		t.Fatal("plugin mutations changed the usage record")
	}
	if fiveMinutes != 0 || oneHour != 20 || *rpcRecord.Detail.CacheCreation5mTokens != 0 || *rpcRecord.Detail.CacheCreation1hTokens != 20 {
		t.Fatal("TTL mutations crossed the adapter or RPC boundary")
	}
	adapter.HandleUsage(context.Background(), coreusage.Record{Detail: coreusage.Detail{CacheCreationTokens: 20}})
	if rpcRecord.Detail.CacheCreation5mTokens != nil || rpcRecord.Detail.CacheCreation1hTokens != nil {
		t.Fatal("RPC inferred absent TTL counts from aggregate cache creation")
	}
}
