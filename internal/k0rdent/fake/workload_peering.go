package fake

import (
	"encoding/json"
	"net/http"
	"slices"
)

const (
	probePodsPath = "/api/v1/namespaces/default/pods"
	probePodName  = "release-peering-probe"
	probePodPath  = probePodsPath + "/" + probePodName
)

type fakeProbePod struct {
	Metadata struct{ Name string }
	Spec     struct {
		HostNetwork bool
		Containers  []struct{ Command []string }
	}
}

func (s *state) servePeeringProbe(w http.ResponseWriter, r *http.Request, c *cluster) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == probePodsPath:
		var pod fakeProbePod
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&pod) != nil || !validProbePod(pod) {
			clusterStatus(w, http.StatusBadRequest, "BadRequest", "invalid release peering probe")
			return
		}
		if c.peeringProbe != "" {
			clusterStatus(w, http.StatusConflict, "AlreadyExists", "the peering probe already exists")
			return
		}
		c.peeringProbe = pod.Spec.Containers[0].Command[4]
		writeProbePod(w, http.StatusCreated, "Pending")
	case r.URL.Path != probePodPath || c.peeringProbe == "":
		clusterStatus(w, http.StatusNotFound, "NotFound", "the peering probe does not exist")
	case r.Method == http.MethodDelete:
		c.peeringProbe = ""
		writeProbePod(w, http.StatusOK, "Succeeded")
	case r.Method == http.MethodGet:
		phase := "Failed"
		if s.probePeerReachable(c) {
			phase = "Succeeded"
		}
		writeProbePod(w, http.StatusOK, phase)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func validProbePod(pod fakeProbePod) bool {
	return pod.Metadata.Name == probePodName && pod.Spec.HostNetwork && len(pod.Spec.Containers) == 1 &&
		len(pod.Spec.Containers[0].Command) == 5 && pod.Spec.Containers[0].Command[3] == "ssh-probe" &&
		pod.Spec.Containers[0].Command[4] != ""
}

func writeProbePod(w http.ResponseWriter, code int, phase string) {
	writeJSON(w, code, map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]string{"name": probePodName}, "status": map[string]string{"phase": phase}})
}

func (s *state) probePeerReachable(c *cluster) bool {
	for _, o := range s.scopes {
		if o.clusters[at{id: c.id}] == c {
			return o.probePeerReachable(c.uid, c.peeringProbe)
		}
	}
	return false
}

func (o *objects) probePeerReachable(clusterUID, target string) bool {
	base := projectPath(o.scope.region, o.scope.project) + vpcsSegment
	for _, side := range o.peerings {
		vpc := o.vpcs[at{id: side.vpc}]
		if vpc == nil || vpc.ownerKind != "cluster" || vpc.ownerUID != clusterUID || side.state != "active" {
			continue
		}
		for _, back := range o.peerings {
			if vpcPath(side.remoteVPC) == base+back.vpc && vpcPath(back.remoteVPC) == base+side.vpc &&
				back.state == "active" && o.probeGroupHost(back.vpc, target) {
				return true
			}
		}
	}
	return false
}

func (o *objects) probeGroupHost(vpcID, target string) bool {
	vpc := o.vpcs[at{id: vpcID}]
	if vpc == nil || vpc.ownerKind != "instance_group" {
		return false
	}
	g := o.groups[at{id: vpc.owner}]
	return g != nil && g.uid == vpc.ownerUID && slices.ContainsFunc(o.instancesOf(g), func(in fakeInstance) bool {
		return in.ethernet == target && in.state() == "running"
	})
}
