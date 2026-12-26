package pluginhost

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type testReadingObserver func(pluginapi.UsageReading) error

func (f testReadingObserver) ObserveUsageReading(_ context.Context, r pluginapi.UsageReading) error {
	return f(r)
}

func TestReadingQueueDoesNotBlock(t *testing.T) {
	plugin := validTestPlugin("readings")
	plugin.Capabilities.Scheduler = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
		return pluginapi.SchedulerPickResponse{}, nil
	})
	started, release := make(chan struct{}, 1), make(chan struct{})
	defer close(release)
	plugin.Capabilities.UsageReadingObserver = testReadingObserver(func(r pluginapi.UsageReading) error {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return nil
	})
	host := newHostWithRecords(capabilityRecord{id: "readings", meta: plugin.Metadata, plugin: plugin})
	host.beginSchedulerReload("readings")
	if host.deliverReading(pluginapi.UsageReading{}) {
		t.Fatal("delivery during reload")
	}
	host.finishSchedulerReload("readings")
	host.SubmitUsageReading(pluginapi.UsageReading{})
	select {
	case <-started:
	case <-time.After(time.Second * 5):
		t.Fatal("worker did not start")
	}
	for range 40 {
		host.SubmitUsageReading(pluginapi.UsageReading{})
	}
	if got := host.readings.dropped.Load(); got != 8 {
		t.Fatalf("dropped %d", got)
	}
	if refusalHost(nil).deliverReading(pluginapi.UsageReading{}) || New().deliverReading(pluginapi.UsageReading{}) {
		t.Fatal("missing capability accepted a reading")
	}
}

type hangingReadingClient struct {
	release, delivered chan struct{}
}

func (c *hangingReadingClient) Shutdown() {}
func (c *hangingReadingClient) Call(ctx context.Context, _ string, request []byte) ([]byte, error) {
	if bytes.Contains(request, []byte("first")) {
		// Model a native call that ignores cancellation. The existing client
		// guard must let the delivery worker move on without waiting for it.
		<-c.release
	} else {
		close(c.delivered)
	}
	return []byte(`{"ok":true,"result":{}}`), nil
}

func TestReadingQueueContinuesAfterTimeout(t *testing.T) {
	inner := &hangingReadingClient{make(chan struct{}), make(chan struct{})}
	defer close(inner.release)
	plugin := validTestPlugin("readings")
	plugin.Capabilities.Scheduler = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
		return pluginapi.SchedulerPickResponse{}, nil
	})
	plugin.Capabilities.UsageReadingObserver = &rpcPluginAdapter{client: newGuardedPluginClient(inner)}
	host := newHostWithRecords(capabilityRecord{id: "readings", meta: plugin.Metadata, plugin: plugin})
	host.SubmitUsageReading(pluginapi.UsageReading{AuthID: "first"})
	host.SubmitUsageReading(pluginapi.UsageReading{AuthID: "second"})
	select {
	case <-inner.delivered:
		if host.readings.dropped.Load() != 1 {
			t.Fatal("timed out reading not counted")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("worker blocked on first delivery")
	}
}
