package lifecycle_test

import (
	"encoding/json"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/lifecycle"
)

func TestFromWirePreservesProgressPresence(t *testing.T) {
	if lifecycle.FromWire(nil) != nil || lifecycle.FromWire(&k0rdent.Operation{}).Progress != nil {
		t.Fatal("a missing operation or progress gained a value")
	}

	var wire k0rdent.Operation
	const body = `{"executionId":"run","status":"running","progress":{"completed":0,"current":"deploy","counts":{"done":0,"failed":0,"inProgress":1,"pending":2,"skipped":0}}}`
	if err := json.Unmarshal([]byte(body), &wire); err != nil {
		t.Fatal(err)
	}
	got := lifecycle.FromWire(&wire)
	if got.ExecutionId == nil || *got.ExecutionId != "run" || got.Progress == nil ||
		got.Progress.Completed == nil || *got.Progress.Completed != 0 || got.Progress.Total != nil ||
		got.Progress.Current == nil || *got.Progress.Current != "deploy" {
		t.Fatalf("operation projection = %+v", got)
	}
	if got.Progress.Counts == nil || *got.Progress.Counts != (lifecycle.StageCounts{InProgress: 1, Pending: 2}) {
		t.Fatalf("stage counts = %+v", got.Progress.Counts)
	}
}
