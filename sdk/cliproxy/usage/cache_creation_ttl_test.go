package usage

import (
	"context"
	"testing"
	"time"
)

type ttlUsagePlugin func(context.Context, Record)

func (f ttlUsagePlugin) HandleUsage(ctx context.Context, record Record) { f(ctx, record) }

func TestManagerCacheCreationTTLSnapshots(t *testing.T) {
	m := NewManager(4)
	defer m.Stop()
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	m.Register(ttlUsagePlugin(func(_ context.Context, record Record) {
		close(entered)
		<-release
		*record.Detail.CacheCreation5mTokens = -1
		*record.Detail.CacheCreation1hTokens = -1
	}))
	capture := make(observationCapture, 1)
	m.Register(capture)
	fiveMinutes, oneHour := int64(0), int64(20)
	m.Publish(context.Background(), Record{Detail: Detail{CacheCreation5mTokens: &fiveMinutes, CacheCreation1hTokens: &oneHour}})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("usage dispatch missing")
	}
	fiveMinutes, oneHour = 99, 99
	close(release)
	select {
	case record := <-capture:
		if record.Detail.CacheCreation5mTokens == nil || *record.Detail.CacheCreation5mTokens != 0 || record.Detail.CacheCreation1hTokens == nil || *record.Detail.CacheCreation1hTokens != 20 {
			t.Fatalf("publisher or earlier sink mutated queued TTL counts: %+v", record.Detail)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("usage capture missing")
	}
}
