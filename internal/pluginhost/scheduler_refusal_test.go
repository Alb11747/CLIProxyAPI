package pluginhost

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type refusalFunc func(context.Context, pluginapi.SchedulerRefusalRequest) (pluginapi.SchedulerRefusalResponse, error)

func (f refusalFunc) Refusal(ctx context.Context, req pluginapi.SchedulerRefusalRequest) (pluginapi.SchedulerRefusalResponse, error) {
	return f(ctx, req)
}

func refusalHost(refusal pluginapi.SchedulerRefusal) *Host {
	plugin := validTestPlugin("refusal")
	plugin.Capabilities.Scheduler = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
		return pluginapi.SchedulerPickResponse{}, nil
	})
	plugin.Capabilities.SchedulerRefusal = refusal
	return newHostWithRecords(capabilityRecord{id: "refusal", meta: plugin.Metadata, plugin: plugin})
}

func TestRetryRefusal_RPC(t *testing.T) {
	plugin := validTestPlugin("refusal")
	plugin.Capabilities.Scheduler = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
		return pluginapi.SchedulerPickResponse{}, nil
	})
	plugin.Capabilities.SchedulerRefusal = refusalFunc(func(context.Context, pluginapi.SchedulerRefusalRequest) (pluginapi.SchedulerRefusalResponse, error) {
		return pluginapi.SchedulerRefusalResponse{Action: pluginapi.SchedulerRefusalRetry}, nil
	})
	var wire map[string]any
	lookup := newTestSymbolLookup(&testPlugin{registerResult: plugin})
	lookup.onCall = func(method string, request []byte) {
		if method == pluginabi.MethodSchedulerRefusal {
			if err := json.Unmarshal(request, &wire); err != nil {
				t.Error(err)
			}
		}
	}
	registered, err := registerRPCPlugin(t.Context(), New(), "refusal", lookup, pluginabi.MethodPluginRegister, nil)
	if err != nil {
		t.Fatal(err)
	}
	host := newHostWithRecords(capabilityRecord{id: "refusal", meta: plugin.Metadata, plugin: registered})
	if !host.RetryRefusal(t.Context(), pluginapi.SchedulerRefusalRequest{
		Provider: "claude", AuthID: "a", RequestID: "r", Attempt: 2,
		Headers: http.Header{"Anthropic-Ratelimit-Unified-7d-Status": {"rejected"}},
	}) {
		t.Fatal("RetryRefusal() = false, want true")
	}
	headers, _ := wire["headers"].(map[string]any)
	callback, _ := wire["host_callback_id"].(string)
	if wire["provider"] != "claude" || wire["auth_id"] != "a" || wire["request_id"] != "r" || wire["attempt"] != 2.0 || len(headers) != 1 || callback == "" {
		t.Fatalf("request = %v", wire)
	}
}

func TestRetryRefusal_Answers(t *testing.T) {
	answer := func(action pluginapi.SchedulerRefusalAction, err error) pluginapi.SchedulerRefusal {
		return refusalFunc(func(context.Context, pluginapi.SchedulerRefusalRequest) (pluginapi.SchedulerRefusalResponse, error) {
			return pluginapi.SchedulerRefusalResponse{Action: action}, err
		})
	}
	for name, tc := range map[string]struct {
		refusal pluginapi.SchedulerRefusal
		want    bool
	}{
		"pass":               {answer(pluginapi.SchedulerRefusalPass, nil), false},
		"retry":              {answer(pluginapi.SchedulerRefusalRetry, nil), true},
		"unknown answer":     {answer("wait", nil), false},
		"plugin without it":  {nil, false},
		"unsupported method": {answer("", rpcError{Code: "unknown_method"}), false},
		"failed call":        {answer("", errors.New("broken")), false},
		"closed plugin":      {answer("", errPluginClientClosed), true},
		"drained plugin":     {answer("", rpcError{Code: "plugin_quiesced"}), true},
		"panic": {refusalFunc(func(context.Context, pluginapi.SchedulerRefusalRequest) (pluginapi.SchedulerRefusalResponse, error) {
			panic("refusal")
		}), false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := refusalHost(tc.refusal).RetryRefusal(t.Context(), pluginapi.SchedulerRefusalRequest{}); got != tc.want {
				t.Fatalf("RetryRefusal() = %t, want %t", got, tc.want)
			}
		})
	}
	if New().RetryRefusal(t.Context(), pluginapi.SchedulerRefusalRequest{}) {
		t.Fatal("RetryRefusal() without a plugin = true, want false")
	}
}

func TestRetryRefusal_Waits(t *testing.T) {
	started := make(chan struct{}, 1)
	slow := refusalFunc(func(ctx context.Context, _ pluginapi.SchedulerRefusalRequest) (pluginapi.SchedulerRefusalResponse, error) {
		started <- struct{}{}
		<-ctx.Done()
		return pluginapi.SchedulerRefusalResponse{}, ctx.Err()
	})
	host := refusalHost(slow)
	host.schedulerRefusalTimeout = time.Millisecond
	if host.RetryRefusal(t.Context(), pluginapi.SchedulerRefusalRequest{}) {
		t.Fatal("a late answer = true, want the refusal")
	}
	<-started

	host = refusalHost(slow)
	ctx, cancel := context.WithCancel(t.Context())
	got := make(chan bool, 1)
	go func() { got <- host.RetryRefusal(ctx, pluginapi.SchedulerRefusalRequest{}) }()
	<-started
	cancel()
	if !<-got {
		t.Fatal("a client that left = false, want no cooldown from its refusal")
	}
}
