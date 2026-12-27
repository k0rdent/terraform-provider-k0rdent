package fake

import (
	"net/http"
	"testing"
)

// A ClusterType pool answers the default and the bounds it declares, a zero
// among them, and a pool that declares none has no key for them: the fake
// leaves an absent optional out and never answers it as null.
func TestAClusterTypePoolAnswersOnlyTheCountsItDeclares(t *testing.T) {
	ct := fakeClusterType{id: "t", pools: []fakePool{
		{id: "declared", def: i32(2), min: i32(0), max: i32(16)},
		{id: "bare"},
	}}
	pools := listOf(t, clusterTypeJSON("r", ct, fakeVersion{version: 1})["nodePools"])
	if len(pools) != 2 {
		t.Fatalf("pools = %v, want two", pools)
	}
	declared, bare := object(t, pools[0]), object(t, pools[1])
	if declared["nodeCountDefault"] != int32(2) || declared["nodeCountMin"] != int32(0) || declared["nodeCountMax"] != int32(16) {
		t.Errorf("a pool declaring 2, 0 and 16 answers %v", declared)
	}
	for _, key := range []string{"nodeCountDefault", "nodeCountMin", "nodeCountMax"} {
		if _, ok := bare[key]; ok {
			t.Errorf("a pool that declares no %s answers one: %v", key, bare)
		}
	}
}

// A get-by-id with includeStages=true names the stage in progress as
// `progress.current`, and has no such key once the operation has ended.
func TestAStagedReadNamesTheStageInProgressOnlyWhileOneRuns(t *testing.T) {
	s := newState()
	body := `{"id":"c","clusterType":"` + inferenceRef + `/versions/` + inferenceV2 + `"}`
	if code, out := call(t, s.createCluster, http.MethodPost, "", body); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	progress := object(t, object(t, readStages(t, s)["operation"])["progress"])
	if progress["current"] != "reserving-hardware" {
		t.Errorf("progress of a create in flight = %v, want current reserving-hardware", progress)
	}
	settleNow(t, s)
	progress = object(t, object(t, readStages(t, s)["operation"])["progress"])
	if current, ok := progress["current"]; ok {
		t.Errorf("progress of a settled create names current %v, want no key", current)
	}
}
