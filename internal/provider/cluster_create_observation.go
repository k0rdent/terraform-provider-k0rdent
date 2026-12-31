package provider

import (
	"cmp"
	"context"
	"fmt"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

type clusterCreateObservation struct {
	uid, state     string
	firstExecution string
	// failedExecution is the failed create this run saw. activeAfterFailure
	// marks an `active` answer that didn't come from that execution.
	failedExecution    string
	activeAfterFailure bool
	// neverActive says that the platform shows a failed create, and that the
	// cluster never became `active`.
	neverActive bool

	latest clusterNow
	held   *cluster.Observation
	// lifecycle is the last answer that admitted or proved this create's
	// UID: the 201 naming its ID and UID, or a read that proved it. A wait
	// stopped before its first read reports the failure this showed.
	lifecycle             *cluster.Observation
	projected             *clusterModel
	sawActive, sawBinding bool
	createSucceeded       bool
	sentCreate            bool
	lookupMatched         bool
	needsProof            bool
	lostReply             bool
	verifiedLookup        bool
	// createdHere is set once it's known that this create made the cluster. With
	// a durable token only the platform's answer to the create shows that. A read
	// that finds the token can't tell an earlier run's request from this one's.
	createdHere bool
	// admitted is set once the platform answered that it accepted the create.
	admitted bool
	// mayHaveLanded indicates that the create response was inconclusive. The
	// request may have created the cluster, so an inability to compare
	// settings doesn't rule out a match.
	mayHaveLanded bool
	token         string
	durableToken  bool
	// tokenConfigured is set for a `create_token`. A takeover by `adopt_uid`
	// goes by the token the cluster has, which may be another or none.
	tokenConfigured bool
	// missingToken is the configured token that a cluster taken over by
	// `adopt_uid` doesn't carry yet.
	missingToken           string
	sshAccess, verifiedSSH *[]k0rdent.SshUser
	warnedUsers            bool
	// poolMetadata is the labels and taints the create asked for, which a
	// claim reconciles as an update would.
	poolMetadata map[string]poolMetadata
}

func (o *clusterCreateObservation) waitReadsMustProveIdentity() bool {
	return o.needsProof || o.sentCreate || o.durableToken
}

func (o *clusterCreateObservation) requiresProofAfterWaitError() bool {
	return o.needsProof || o.token != ""
}

// isClaim reports whether the provider treats the cluster as a takeover
// because it has a durable token and this run hasn't confirmed creating it.
func (o *clusterCreateObservation) isClaim() bool {
	return o.durableToken && !o.createdHere
}

func (o *clusterCreateObservation) createdWithUID() bool {
	return o.createdHere && o.uid != ""
}

func (o *clusterCreateObservation) proves(c cluster.Observation) bool {
	return o.token == "" || matchesCreateToken(o.token, createTokenOf(presentMap(c.Tags)))
}

func (o *clusterCreateObservation) seeObservation(c cluster.Observation) {
	o.adoptObservedIdentity(c)
	o.sawBinding = o.sawBinding || deref(c.ClusterType) != ""
	o.latest = snapshotOfCluster(c)
	if o.uid != "" && uidOf(c.Uid) == o.uid && o.proves(c) {
		o.held = &c // The last answer that proved the cluster, for a kept create to record.
		o.lifecycle = &c
	}
	if o.firstExecution == "" && o.latest.uid == o.uid && o.latest.state == k0rdent.ClusterStateCreating &&
		o.latest.status == k0rdent.OperationStatusRunning {
		o.firstExecution = o.latest.execution
	}
	o.rememberFailedExecution(c, o.latest)
	o.createSucceeded = o.createSucceeded || o.latest.confirmsCreate(o.uid, o.firstExecution)
	if state := stateString(c.State); state != "" {
		o.state = state
		o.sawActive = o.sawActive || state == string(k0rdent.ClusterStateActive)
	}
}

func (o *clusterCreateObservation) adoptObservedIdentity(c cluster.Observation) {
	if uid := uidOf(c.Uid); o.uid == "" && o.proves(c) {
		o.uid = uid
		if o.sentCreate && uid != "" {
			o.createdHere = !o.durableToken || o.admitted
		}
	}
}

func (o *clusterCreateObservation) seeCreate(c cluster.Observation) {
	o.uid = cmp.Or(o.uid, uidOf(c.Uid))
	if uidOf(c.Uid) == o.uid && o.firstExecution == "" {
		o.firstExecution = snapshotOfCluster(c).execution
	}
	o.seeObservation(c)
}

// matchesCreateRead requires the requested ID and a nonempty UID. A matching
// UID from this create suffices. Otherwise any expected
// create token must match.
func (o *clusterCreateObservation) matchesCreateRead(id string, c cluster.Observation) bool {
	uid := uidOf(c.Uid)
	return c.Id == id && uid != "" && (o.createdHere && uid == o.uid || o.proves(c))
}

func (o *clusterCreateObservation) read(h heldCluster) stateRead[cluster.Observation] {
	return func(ctx context.Context) (*cluster.Observation, *http.Response, []byte, error) {
		poll := h
		poll.uid = o.uid
		a := poll.get(ctx)
		if a.accepted() && o.waitReadsMustProveIdentity() && !o.matchesCreateRead(h.id, *a.cluster) {
			field := "create token"
			switch {
			case a.cluster.Id != h.id:
				field = "ID"
			case a.uid == "" && (o.createdHere || o.proves(*a.cluster)):
				return nil, a.response, a.raw, a.identityError(ctx, "poll")
			}
			return nil, a.response, a.raw, &clusterIdentityError{phase: "poll", field: field, written: writtenSoFar(ctx)}
		}
		if a.accepted() {
			if err := o.overtaken(snapshotOfCluster(*a.cluster)); err != nil {
				return nil, a.response, a.raw, err
			}
			o.seeObservation(*a.cluster)
		}
		return a.pollResult(ctx, "poll")
	}
}

// sawFailedCreate reports whether this run watched the create run and then fail.
// Only a create leaves a cluster `creating`.
func (o *clusterCreateObservation) sawFailedCreate() bool {
	return o.firstExecution != "" && o.latest.uid == o.uid && o.latest.state == k0rdent.ClusterStateFailed && o.latest.execution == o.firstExecution
}

func (o *clusterCreateObservation) rememberFailedExecution(c cluster.Observation, now clusterNow) {
	if o.sawActive || o.failedExecution != "" || o.uid == "" || now.uid != o.uid ||
		now.state != k0rdent.ClusterStateFailed || now.execution == "" {
		return
	}
	// A takeover can find the create already failed. Its start time is enough
	// to doubt a later active answer, but doesn't record proof for replacement.
	if now.execution == o.firstExecution || c.CreatedAt != nil && !c.CreatedAt.IsZero() && now.started.Equal(*c.CreatedAt) {
		o.failedExecution = now.execution
	}
}

// overtaken reports a cluster whose create failed and that reads `active` under
// another operation, such as a security group change. That doesn't show that
// the cluster was built.
func (o *clusterCreateObservation) overtaken(now clusterNow) error {
	if o.failedExecution == "" || now.state != k0rdent.ClusterStateActive || now.execution == o.failedExecution {
		return nil
	}
	o.activeAfterFailure = true
	operation := "with no execution ID"
	if now.execution != "" {
		operation = fmt.Sprintf("under operation `%s`", now.execution)
	}
	return failedClusterWait{error: platformRefusal{fmt.Sprintf("the create failed in operation `%s`, and now the cluster reads `active` %s. "+
		"That doesn't show that it was built", o.failedExecution, operation)}}
}
