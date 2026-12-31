package realapi

import (
	"strings"
	"testing"
	"time"
)

func TestCreateWaitUsesOneBudgetAcrossDestroys(t *testing.T) {
	t.Setenv(createWaitVariable, "1")
	lists := &serverLists{
		clusters: []string{"creating", "creating", "active", "updating", "updating", "updating", "updating"},
		hosts:    []string{"active"},
	}
	guard := lists.guard(t)
	guard.pause = 350 * time.Millisecond
	if err := guard.settled(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := guard.settled(t.Context()); err == nil || !strings.Contains(err.Error(), NothingDestroyed) {
		t.Fatalf("second wait did not refuse destroy: %v", err)
	}
	if lists.reads != 5 {
		t.Fatalf("the second wait used %d reads after the first used 3, want 2", lists.reads-3)
	}
	lists.clusters = []string{"active"}
	if err := guard.settled(t.Context()); err != nil {
		t.Fatalf("destroy still refused after the cluster settled: %v", err)
	}
}
