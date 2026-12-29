package acceptance

import (
	"slices"
	"strings"
)

// absoluteClusterType checks the create, which had an absolute URL as its
// cluster type, and goes on with the path the other checks configure.
func (s *sharedCluster) absoluteClusterType() {
	p := s.pipelineRun
	defer p.addEnv("TF_VAR_cluster_type", clusterTypeRef)
	if got := p.checkState(s.uid, "active").attributes.ClusterType; got != p.recorder.endpoint+clusterTypeRef {
		p.t.Fatalf("want the absolute cluster type in state, got %q", got)
	}
	_, plan := p.plan("absolute-type", 0, "-detailed-exitcode")
	p.requireActions("the plan after a create with an absolute cluster type", plan)

	p.addEnv("TF_VAR_cluster_type", clusterTypeRef)
	start := p.recorder.mark()
	p.plan("relative-type", 0)
	p.apply("relative-type")
	p.requireNoWrites(start, "the change to a relative cluster type")
	p.checkState(s.uid, "active")
	s.requireUnchanged("the change to a relative cluster type")
	p.requireCreates(1)
}

// unansweredRename renames the cluster with a PATCH the platform never sees the
// first time. The later checks go on with the new name.
func (s *sharedCluster) unansweredRename() {
	p := s.held
	p.addEnv("TF_VAR_adopt_only", "false")
	display := p.name + "-renamed"
	p.renameUnanswered(s.uid, display, unansweredRename)
	p.requireEmptyPlan("settled-rename")
	s.display = display
	s.requireUnchanged("the rename")
	p.adopt()
	p.checkState(s.uid, "active")
	p.planDestroy("destroy-after-the-rename", s.uid)
	p.requireCreates(1)
}

// refusedVersion adopts the cluster, and plans its destroy, while a version is
// configured that is older than the one it's bound to.
func (s *sharedCluster) refusedVersion() {
	p := s.held
	defer p.addEnv("TF_VAR_cluster_type", clusterTypeRef)
	versions := p.availableVersions()
	at := slices.IndexFunc(versions, func(version string) bool { return strings.HasSuffix(s.observe().ClusterType, version) })
	if at < 1 {
		p.t.Fatalf("the cluster is bound to %q, and none of the available versions %v is older", s.observe().ClusterType, versions)
	}
	earlier, bound := versions[0], versions[at]

	start := p.recorder.mark()
	p.addEnv("TF_VAR_cluster_type", bound)
	s.adoptOnlyOff()
	p.requireNoWrites(start, "pinning the version the cluster is bound to")
	p.adoptWithARefusedVersion(s.uid, earlier, bound)
	p.planDestroy("destroy-with-a-refused-version", s.uid)
	s.requireUnchanged("the adoption with a refused version")
	p.requireCreates(1)
	s.earlier = earlier
}

// takenID attempts to create a cluster with the same ID from a second state.
// The provider must reject the attempt before sending a create request.
func (s *sharedCluster) takenID() {
	p := s.held
	s.adoptOnlyOff()
	sent := p.recorder.createCount()
	defer func() { s.refused = p.recorder.createCount() - sent }()
	p.refuseTakenID(s.uid, s.display)
	s.requireUnchanged("the refused create")
	p.requireCreates(1)
}
