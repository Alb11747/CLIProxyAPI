package executor

import (
	"context"
	"testing"
)

func TestSelectionAttemptSnapshotsSurviveRetries(t *testing.T) {
	ctx := WithSelectionAttemptTracker(WithRequestExecutionID(context.Background(), "lifecycle"))
	first := NextSelectionAttempt(ctx)
	second := NextSelectionAttempt(WithSelectionAttemptTracker(ctx))
	if SelectionAttempt(first) != 1 || SelectionAttempt(second) != 2 || SelectionAttempt(ctx) != 0 {
		t.Fatal("selection snapshots changed or tracker restarted")
	}
	if RequestExecutionID(second) != "lifecycle" || RequestExecutionID(nil) != "" || SelectionAttempt(nil) != 0 {
		t.Fatal("execution identity was not preserved")
	}
	child := WithRequestExecutionID(second, "child")
	if SelectionAttempt(child) != 0 || SelectionAttempt(NextSelectionAttempt(child)) != 1 || SelectionAttempt(second) != 2 {
		t.Fatal("nested lifecycle inherited or changed the parent's selection counter")
	}
}
