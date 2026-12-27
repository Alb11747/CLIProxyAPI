package logging

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestResponseHeadersSnapshotPreservesMixedCaptureTimes(t *testing.T) {
	ctx := WithResponseHeadersHolder(context.Background())
	initial := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	later := initial.Add(time.Minute)
	setResponseHeadersAt(ctx, http.Header{"X-Request-Id": {"request"}, "X-Codex-Primary-Used-Percent": {"20"}}, initial)
	mergeResponseHeadersAt(ctx, http.Header{"x-codex-primary-used-percent": {"30"}, "X-Codex-Secondary-Used-Percent": {"40"}}, later)
	headers, capturedAt, times := GetResponseHeadersSnapshot(ctx)
	if !capturedAt.Equal(initial) || !times["X-Request-Id"].Equal(initial) ||
		!times["X-Codex-Primary-Used-Percent"].Equal(later) || !times["X-Codex-Secondary-Used-Percent"].Equal(later) {
		t.Fatalf("capture times = %v, %v", capturedAt, times)
	}
	if headers.Get("X-Codex-Primary-Used-Percent") != "30" {
		t.Fatalf("merged headers = %v", headers)
	}
	headers["X-Request-Id"][0] = "mutated"
	times["X-Request-Id"] = later
	again, _, againTimes := GetResponseHeadersSnapshot(ctx)
	if again.Get("X-Request-Id") != "request" || !againTimes["X-Request-Id"].Equal(initial) {
		t.Fatal("snapshot mutations changed the holder")
	}
	fresh := WithFreshResponseHeadersHolder(ctx)
	if h, at, ts := GetResponseHeadersSnapshot(fresh); len(h) != 0 || !at.IsZero() || len(ts) != 0 {
		t.Fatalf("retry inherited capture evidence: %v %v %v", h, at, ts)
	}
	mergeResponseHeadersAt(fresh, http.Header{"X-Codex-Primary-Used-Percent": {"50"}}, later)
	if _, at, ts := GetResponseHeadersSnapshot(fresh); !at.IsZero() || !ts["X-Codex-Primary-Used-Percent"].Equal(later) {
		t.Fatalf("event-only capture = %v %v", at, ts)
	}
	setResponseHeadersAt(ctx, http.Header{"X-New": {"new"}}, later)
	if _, at, ts := GetResponseHeadersSnapshot(ctx); !at.Equal(later) || len(ts) != 1 || !ts["X-New"].Equal(later) {
		t.Fatalf("replacement retained old capture evidence: %v %v", at, ts)
	}
}
