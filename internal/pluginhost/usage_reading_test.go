package pluginhost

import (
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
