package fake

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
)

type fakeWorkloadNode struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name   string            `json:"name"`
		UID    string            `json:"uid"`
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		Taints []fakeTaint `json:"taints"`
	} `json:"spec"`
}

const workloadNodesPath = "/api/v1/nodes"

// The mock workload serves stable Node identities and keeps a Node-local
// replacement separate from the metadata the platform reports for the pool.
func (s *state) serveWorkloadNodes(w http.ResponseWriter, r *http.Request, c *cluster) {
	s.mu.Lock()
	defer s.mu.Unlock()
	nodes := make([]fakeWorkloadNode, 0)
	for _, pool := range sortedMapKeys(c.pools) {
		for i := range c.pools[pool] {
			node := fakeWorkloadNode{APIVersion: "v1", Kind: "Node"}
			node.Metadata.Name = fmt.Sprintf("%s-%s-%d", c.id, pool, i)
			node.Metadata.UID = c.uid + "/" + node.Metadata.Name
			metadata := c.readPoolMetadata(pool)
			node.Metadata.Labels = metadata.labels
			node.Spec.Taints = metadata.taints
			if taints, ok := c.nodeLocalTaints[node.Metadata.Name]; ok {
				node.Spec.Taints = taints
			}
			nodes = append(nodes, node)
		}
	}
	if r.Method == http.MethodGet && r.URL.Path == workloadNodesPath {
		writeJSON(w, http.StatusOK, map[string]any{"apiVersion": "v1", "kind": "NodeList", "items": nodes})
		return
	}
	name, _ := strings.CutPrefix(r.URL.Path, workloadNodesPath+"/")
	i := slices.IndexFunc(nodes, func(node fakeWorkloadNode) bool { return node.Metadata.Name == name })
	if i < 0 {
		http.NotFound(w, r)
		return
	}
	node := nodes[i]
	switch r.Method {
	case http.MethodGet:
		writeWorkloadNode(w, node)
	case http.MethodPut:
		var update fakeWorkloadNode
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&update) != nil || update.Metadata.UID != node.Metadata.UID {
			clusterStatus(w, http.StatusBadRequest, "BadRequest", "invalid Node replacement")
			return
		}
		if c.nodeLocalTaints == nil {
			c.nodeLocalTaints = make(map[string][]fakeTaint)
		}
		c.nodeLocalTaints[name] = update.Spec.Taints
		node.Spec.Taints = update.Spec.Taints
		writeWorkloadNode(w, node)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func writeWorkloadNode(w http.ResponseWriter, node fakeWorkloadNode) {
	w.Header().Set(contentType, "application/json")
	if err := json.NewEncoder(w).Encode(node); err != nil {
		log.Printf("fakeapi: write Node: %v", err)
	}
}

func walkthroughPoolType() fakeClusterType {
	ct := boundsType("walkthrough-two-workers", "afafafaf", "Two worker pools for the release walkthrough.", fakeVersion{})
	ct.ownControlPlane = true
	ct.pools[1].min = i32(0)
	ct.pools = append(ct.pools, fakePool{id: "system-workers", role: "worker", def: i32(0), min: i32(0), max: i32(1)})
	ct.pools[1].id = "gpu-workers"
	ct.pools[1].def = i32(0)
	ct.pools[1].labels = map[string]string{"accelerator": "gpu", "node.kubernetes.io/gpu": "true"}
	ct.pools[1].taints = []fakeTaint{{Key: "gpu", Value: ptr("reserved"), Effect: "NoSchedule"}}
	return ct
}

func walkthroughOneWorkerType() fakeClusterType {
	ct := boundsType("walkthrough-one-worker", "aeaeaeae", "One worker pool for the release walkthrough.", fakeVersion{})
	ct.ownControlPlane = true
	ct.pools[1].id, ct.pools[1].min, ct.pools[1].def = "gpu-workers", i32(0), i32(0)
	return ct
}

func walkthroughControlPlaneType() fakeClusterType {
	ct := boundsType("walkthrough-control-plane-only", "adadadad", "Control plane only for the release walkthrough.", fakeVersion{})
	ct.ownControlPlane = true
	ct.pools = ct.pools[:1]
	return ct
}
