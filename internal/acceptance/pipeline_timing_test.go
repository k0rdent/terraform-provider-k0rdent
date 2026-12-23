package acceptance

import (
	"encoding/json"
	"testing"
	"time"
)

// Apply durations exclude planning and any separate authenticated readiness probe.
type pipelineTiming struct {
	cluster         *pipelineCluster
	create, destroy time.Duration
}

func (m pipelineTiming) evidence(passed bool) string {
	if !passed || m.create <= 0 || m.destroy <= 0 || m.cluster == nil || len(m.cluster.NodePools) == 0 {
		return ""
	}
	counts := make(map[string]int)
	for _, pool := range m.cluster.NodePools {
		if _, duplicate := counts[pool.ID]; duplicate || pool.ID == "" || pool.NodeCount < 0 {
			return ""
		}
		counts[pool.ID] = pool.NodeCount
	}
	row := struct {
		ClusterType string         `json:"cluster_type,omitempty"`
		Nodes       map[string]int `json:"nodes_by_pool"`
		Create      string         `json:"create_apply_duration"`
		Delete      string         `json:"delete_apply_duration"`
	}{m.cluster.ClusterType, counts, m.create.String(), m.destroy.String()}
	data, err := json.Marshal(row)
	if err != nil {
		return ""
	}
	return string(data)
}

func TestPipelineTimingRecordsApplyDurationsByPool(t *testing.T) {
	t.Parallel()
	var cluster pipelineCluster
	if err := json.Unmarshal([]byte(`{"clusterType":"example","nodePools":[{"id":"workers","nodeCount":0},{"id":"control","nodeCount":1}]}`), &cluster); err != nil {
		t.Fatal(err)
	}
	m := pipelineTiming{&cluster, 3 * time.Second, 1250 * time.Millisecond}
	const want = `{"cluster_type":"example","nodes_by_pool":{"control":1,"workers":0},"create_apply_duration":"3s","delete_apply_duration":"1.25s"}`
	if got := m.evidence(true); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	if got := m.evidence(false); got != "" {
		t.Fatalf("failed run logged %s", got)
	}
}

func TestPipelineTimingOmitsIncompleteRuns(t *testing.T) {
	t.Parallel()
	var cluster pipelineCluster
	if err := json.Unmarshal([]byte(`{"nodePools":[{"id":"workers","nodeCount":1}]}`), &cluster); err != nil {
		t.Fatal(err)
	}
	for _, m := range []pipelineTiming{
		{nil, time.Second, time.Second},
		{&pipelineCluster{}, time.Second, time.Second},
		{&cluster, 0, time.Second},
		{&cluster, time.Second, 0},
	} {
		if got := m.evidence(true); got != "" {
			t.Errorf("incomplete run logged %s", got)
		}
	}
}
