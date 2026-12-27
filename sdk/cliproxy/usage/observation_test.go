package usage

import (
	"context"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type observationCapture chan Record

func (c observationCapture) HandleUsage(_ context.Context, record Record) { c <- record }

func TestPublishKeepsLifecycleAndReporterIdentitySeparate(t *testing.T) {
	m := NewManager(4)
	defer m.Stop()
	capture := make(observationCapture, 2)
	m.Register(capture)
	ctx := executor.NextSelectionAttempt(executor.WithRequestExecutionID(context.Background(), "lifecycle"))
	ctx = WithExecutionRequestID(ctx, "reporter-hint")
	m.Publish(ctx, Record{})
	// A caller-provided record remains authoritative, even with different context.
	m.Publish(ctx, Record{ExecutionRequestID: "other-lifecycle", Attempt: 7, RequestID: "other-reporter"})
	for _, want := range []Record{
		{ExecutionRequestID: "lifecycle", Attempt: 1, RequestID: "reporter-hint"},
		{ExecutionRequestID: "other-lifecycle", Attempt: 7, RequestID: "other-reporter"},
	} {
		select {
		case got := <-capture:
			if got.ExecutionRequestID != want.ExecutionRequestID || got.Attempt != want.Attempt || got.RequestID != want.RequestID {
				t.Fatalf("published identity = %#v, want %#v", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing queued usage")
		}
	}
}
