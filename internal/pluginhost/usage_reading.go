package pluginhost

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func (a *rpcPluginAdapter) ObserveUsageReading(ctx context.Context, reading pluginapi.UsageReading) error {
	_, err := callPlugin[struct{}](ctx, a.client, pluginabi.MethodUsageReadingObserve, reading)
	return err
}

type readingQueue struct {
	mu      sync.Mutex
	pending []pluginapi.UsageReading
	running bool
	dropped atomic.Uint64
}

// A single short-lived worker preserves arrival order. Never wait for the
// scheduler or run plugin code on the management request goroutine.
func (h *Host) SubmitUsageReading(r pluginapi.UsageReading) {
	q := &h.readings
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.pending) >= 32 {
		q.dropped.Add(1)
		return
	}
	q.pending = append(q.pending, r)
	if !q.running {
		q.running = true
		go h.drainReadings()
	}
}

func (h *Host) drainReadings() {
	q := &h.readings
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			q.pending = nil
			q.running = false
			q.mu.Unlock()
			return
		}
		r := q.pending[0]
		q.pending = q.pending[1:]
		q.mu.Unlock()
		if !h.deliverReading(r) {
			q.dropped.Add(1)
		}
	}
}

func (h *Host) deliverReading(r pluginapi.UsageReading) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	record := h.schedulerRecord()
	if record == nil || record.plugin.Capabilities.UsageReadingObserver == nil {
		return false
	}
	if reloading, _, _ := h.schedulerReloadSnapshot(record.id); reloading {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return record.plugin.Capabilities.UsageReadingObserver.ObserveUsageReading(ctx, r) == nil
}
