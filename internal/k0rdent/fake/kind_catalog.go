package fake

// The local kind stack publishes three available versions of its two-pool
// type. They share a Kubernetes version and have no Network Operator profile.
func seedKindCatalog(catalog []fakeClusterType) {
	for i := range catalog {
		ct := &catalog[i]
		if ct.id == "walkthrough-two-workers" {
			// Kind reserves a standalone control plane and GPU hardware for
			// this fixture, and its mock workload reports no endpoint or health timestamp.
			ct.kindMockStandalone = true
			continue
		}
		if ct.id != "gpu-training" {
			continue
		}
		versions := make([]fakeVersion, 0, 3)
		for _, v := range ct.versions {
			if v.version > 3 {
				continue
			}
			v.status = "available"
			v.k0sVersion = "v1.36.1+k0s.0"
			v.networkOperatorProfile = ""
			v.displayName = ct.displayName
			versions = append(versions, v)
		}
		ct.versions = versions
	}
}
