package provider

import (
	"cmp"
	"context"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

type clusterCreateObservation struct {
	uid, state     string
	firstExecution string
	latest         clusterNow
	held           *cluster.Observation
	// lifecycle is the last answer that admitted or proved this create's
	// UID: the 201 naming its ID and UID, or a read that proved it. A wait
	// stopped before its first read reports the failure this showed.
	lifecycle                   *cluster.Observation
	projected                   *clusterModel
	sawActive, sawBinding       bool
	createSucceeded             bool
	sentCreate                  bool
	lookupMatched, transferSent bool
	needsProof                  bool
	lostReply                   bool
	verifiedLookup              bool
	createdHere                 bool
	token, receipt              string
	adoptedReceipt              string
	durableToken                bool
	sshAccess, verifiedSSH      *[]k0rdent.SshUser
}

// waitReadsMustProveIdentity reports whether a read during the create wait
// has to show it is this create's cluster: proof was asked for, this run sent
// the create, or the create token is durable.
func (o *clusterCreateObservation) waitReadsMustProveIdentity() bool {
	return o.needsProof || o.sentCreate || o.durableToken
}

// requiresProofAfterWaitError reports whether a create wait that ended in an
// error must prove the cluster's identity before anything is recorded: proof
// was asked for, or a create token was configured.
func (o *clusterCreateObservation) requiresProofAfterWaitError() bool {
	return o.needsProof || o.token != ""
}

func (o *clusterCreateObservation) createdWithUID() bool {
	return o.createdHere && o.uid != ""
}

func (o *clusterCreateObservation) proves(c cluster.Observation) bool {
	return o.token == "" || matchesCreateToken(o.token, createTokenOf(presentMap(c.Tags)))
}

func (o *clusterCreateObservation) seeObservation(c cluster.Observation) {
	if uid := uidOf(c.Uid); o.uid == "" && o.proves(c) {
		o.uid = uid
		o.adoptedReceipt = ownershipReceipt(&c.Tags)
		// An ID-only reply could name a previous create with the same durable
		// token. Only this request's receipt distinguishes it from a claim.
		if o.sentCreate && uid != "" {
			o.createdHere = !o.durableToken || o.adoptedReceipt == o.receipt
		}
	}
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
	o.createSucceeded = o.createSucceeded || o.latest.confirmsCreate(o.uid, o.firstExecution)
	if state := stateString(c.State); state != "" {
		o.state = state
		o.sawActive = o.sawActive || state == string(k0rdent.ClusterStateActive)
	}
}

func (o *clusterCreateObservation) seeCreate(c cluster.Observation) {
	o.uid = cmp.Or(o.uid, uidOf(c.Uid))
	if uidOf(c.Uid) == o.uid && o.firstExecution == "" {
		o.firstExecution = snapshotOfCluster(c).execution
	}
	o.seeObservation(c)
}

func (o *clusterCreateObservation) matchesCreateRead(id string, c cluster.Observation) bool {
	return c.Id == id && uidOf(c.Uid) != "" && o.proves(c) &&
		(o.durableToken && o.uid == "" || ownershipReceipt(&c.Tags) == o.expectedReceipt())
}

func (o *clusterCreateObservation) read(h heldCluster) stateRead[cluster.Observation] {
	return func(ctx context.Context) (*cluster.Observation, *http.Response, []byte, error) {
		poll := h
		poll.uid = o.uid
		a := poll.get(ctx)
		if a.accepted() && o.waitReadsMustProveIdentity() && !o.matchesCreateRead(h.id, *a.cluster) {
			field := "create receipt"
			switch {
			case a.cluster.Id != h.id:
				field = "ID"
			case !o.proves(*a.cluster):
				field = "create token"
			case a.uid == "":
				return nil, a.response, a.raw, a.identityError(ctx, "poll")
			}
			return nil, a.response, a.raw, &clusterIdentityError{phase: "poll", field: field, written: writtenSoFar(ctx)}
		}
		if a.accepted() {
			o.seeObservation(*a.cluster)
		}
		return a.pollResult(ctx, "poll")
	}
}

type transferKey struct{}

func (o *clusterCreateObservation) expectedReceipt() string {
	if o.createdHere {
		return o.receipt
	}
	return o.adoptedReceipt
}
