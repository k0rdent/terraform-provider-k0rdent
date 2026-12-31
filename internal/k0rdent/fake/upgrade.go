package fake

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// Checks run in the service's order, which decides the status when two rules break.
func (s *state) upgradeCluster(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")

	var body struct {
		ClusterTypeVersionID *string `json:"clusterTypeVersionId"`
	}
	if r.ContentLength != 0 && !decode(w, r, &body) {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	c, _, ok := clusterKind.find(w, r, s.in(r))
	if !ok {
		return
	}
	c.busyForUpgrade()
	if c.state != "active" {
		apiError(w, http.StatusConflict, "CONFLICT", fmt.Sprintf("cluster %q is not ACTIVE", c.id))
		return
	}

	target, ok := upgradeTarget(w, c, body.ClusterTypeVersionID)
	if !ok {
		return
	}
	if msg := c.upgradeSchedulingError(target); msg != "" {
		metadataError(w, msg)
		return
	}
	if c.replacementIncomplete {
		apiError(w, http.StatusConflict, "CONFLICT_STATE", "the control-plane replacement is incomplete")
		return
	}

	if msg := outOfBounds(c.ct, target, c.pools, c.standalone); msg != "" {
		apiError(w, http.StatusUnprocessableEntity, "VALIDATION_FAILED", msg)
		return
	}

	c.upgradeTo = &target
	c.beginUpdate("upgrading the cluster", "preparing-version", "applying-config", "rolling-control-plane", "rolling-workers")
	c.op.done = 1
	writeJSON(w, http.StatusOK, s.clusterBody(region, c, false))
}

// upgradeSchedulingError returns a refusal message if a template change would
// reapply a reserved scheduling key. It returns an empty string otherwise.
func (c *cluster) upgradeSchedulingError(target fakeVersion) string {
	if c.version.clusterTemplateName == target.clusterTemplateName &&
		c.version.clusterTemplateVersion == target.clusterTemplateVersion {
		return ""
	}
	for _, id := range sortedMapKeys(c.poolMetadata) {
		if key := machineReservedSchedulingKey(c.poolMetadata[id]); key != "" {
			return fmt.Sprintf("node pool %q keeps key %q reserved on its machines", id, key)
		}
	}
	return ""
}

func upgradeTarget(w http.ResponseWriter, c *cluster, requested *string) (fakeVersion, bool) {
	next, hasNext := nextAvailable(c.ct, c.version.version)
	target := next
	if requested != nil {
		var found bool
		target, found = findVersion(c.ct, *requested)
		switch {
		case !found:
			apiError(w, http.StatusNotFound, "NOT_FOUND", "clusterType version "+*requested)
			return fakeVersion{}, false
		case target.status != "available":
			apiError(w, http.StatusUnprocessableEntity, "VALIDATION_FAILED", fmt.Sprintf(
				"clusterType version %d is %s, not available", target.version, target.status))
			return fakeVersion{}, false
		case target.bmaasOnly:
			apiError(w, http.StatusUnprocessableEntity, "VALIDATION_FAILED", fmt.Sprintf(
				"clusterType version %d has no k8s configuration; cannot upgrade a Kubernetes cluster through a BMaaS-only version",
				target.version))
			return fakeVersion{}, false
		}
	}
	switch {
	case !hasNext:
		apiError(w, http.StatusUnprocessableEntity, "VALIDATION_FAILED", fmt.Sprintf(
			"cluster is already at clusterType version %d, its head's latest available version; no next version to upgrade to",
			c.version.version))
	case target.version <= c.version.version:
		apiError(w, http.StatusUnprocessableEntity, "VALIDATION_FAILED", fmt.Sprintf(
			"clusterType version %d is not newer than the cluster's version %d; upgrade is forward-only",
			target.version, c.version.version))
	case target.versionID != next.versionID:
		apiError(w, http.StatusUnprocessableEntity, "VALIDATION_FAILED", fmt.Sprintf(
			"clusterType version %d is more than one available version ahead of %d; the next is %d",
			target.version, c.version.version, next.version))
	default:
		return target, true
	}
	return fakeVersion{}, false
}

func settleUpgrade(c *cluster) {
	target := *c.upgradeTo
	c.upgradeTo = nil
	if target.upgradeFails {
		c.state = "failed"
		c.stateMessage = fmt.Sprintf("the upgrade to clusterType version %d did not reconcile", target.version)
		c.record("warn", "control-plane", "updating-cluster",
			fmt.Sprintf("control-plane replicas did not report ready at clusterType version %d", target.version))
		c.record("error", "cluster", "updating-cluster", c.stateMessage)
		return
	}
	c.version = target
	c.clusterType = versionRef(regionOf(c.clusterType), c.ct, target)
	// The platform preserves pool topology. A few provider tests inject a
	// different result to exercise recovery when the observed pool set changes.
	if !nameCarries(c.displayName, "fake-upgrade-adds-pools") {
		return
	}
	for _, p := range c.ct.pools {
		if _, held := c.pools[p.id]; held || !p.at(target.version) {
			continue
		}
		if c.poolMetadata == nil {
			c.poolMetadata = make(map[string]fakePoolMetadata)
		}
		c.poolMetadata[p.id] = poolMetadataAt(p, target)
		c.pools[p.id] = 0
		if p.def != nil {
			c.pools[p.id] = int(*p.def)
		}
	}
}

func regionOf(ref string) string {
	rest, _ := strings.CutPrefix(ref, "/v1/regions/")
	region, _, _ := strings.Cut(rest, "/")
	return region
}

func versionRef(region string, ct fakeClusterType, v fakeVersion) string {
	return clusterTypePath(region, ct.id) + "/versions/" + v.versionID
}

func findVersion(ct fakeClusterType, versionID string) (fakeVersion, bool) {
	for _, v := range ct.versions {
		if v.versionID == versionID {
			return v, true
		}
	}
	return fakeVersion{}, false
}

func headVersion(ct fakeClusterType) (fakeVersion, bool) {
	for _, v := range ct.versions {
		if v.version == ct.version {
			return v, true
		}
	}
	return fakeVersion{}, false
}

func nextAvailable(ct fakeClusterType, current int32) (fakeVersion, bool) {
	versions := append([]fakeVersion(nil), ct.versions...)
	sort.Slice(versions, func(i, j int) bool { return versions[i].version < versions[j].version })
	for _, v := range versions {
		if v.version > current && v.status == "available" {
			return v, true
		}
	}
	return fakeVersion{}, false
}

func outOfBounds(ct fakeClusterType, v fakeVersion, counts map[string]int, allowControlPlaneBelowMin bool) string {
	for _, p := range ct.pools {
		count, ok := counts[p.id]
		if !ok {
			continue
		}
		lo, hi := p.min, p.max
		if m, moved := v.poolMin[p.id]; moved {
			lo = &m
		}
		if m, moved := v.poolMax[p.id]; moved {
			hi = &m
		}
		if allowControlPlaneBelowMin && p.role == controlPlane {
			lo = nil
		}
		if (lo != nil && count < int(*lo)) || (hi != nil && count > int(*hi)) {
			return fmt.Sprintf("clusterType %q version %d: node pool %q count %d is outside [%s, %s]",
				ct.id, v.version, p.id, count, bound(lo), bound(hi))
		}
	}
	return ""
}

func bound(v *int32) string {
	if v == nil {
		return "unbounded"
	}
	return fmt.Sprint(*v)
}
