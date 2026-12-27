package provider

import (
	"cmp"
	"context"
	"errors"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

func (o *clusterCreateObservation) validFinalRead(h heldCluster, answer clusterAnswer, created bool) bool {
	if answer.kind == clusterGone {
		return false
	}
	if created {
		// A verified lookup can recover a lost create response. After a
		// matching poll, retain that UID even if readback finds another one.
		pinned := !o.needsProof || o.verifiedLookup && o.latest.uid == h.uid && o.latest.state == k0rdent.ClusterStateActive
		if answer.kind == clusterUnreadable || pinned && (answer.kind == clusterAnother || answer.kind == clusterNoUID) {
			return true
		}
	}
	return answer.kind == clusterSame && o.matchesCreateRead(h.id, *answer.cluster)
}

func (c clusterCreate) readCreated(ctx context.Context, h heldCluster, prior createEvidence, intent createReadbackIntent) (clusterModel, createVerdict) {
	final := behavior.WithFinalAnswers(ctx)
	answer := h.get(final)
	m, v := c.readCreatedFrom(final, h, answer, prior, intent)
	refused := behavior.FinalRefusalReceived(final)
	v.readCut = c.observed.cutReadback(ctx, h, answer, refused)
	return m, v
}

// cutReadback reports a final read that the run's interrupt cut short with
// nothing adverse received: the cluster's GET got no answer, or answered as
// this create's cluster, neither failed nor going away, and a read after it,
// such as the VPC lookup, was cut. A failure, teardown or another identity
// the GET received decides the create, as does a complete refusal of a read
// the readback reports.
func (o *clusterCreateObservation) cutReadback(ctx context.Context, h heldCluster, answer clusterAnswer, refused bool) bool {
	if !interruptedRun(ctx) || refused {
		return false
	}
	switch answer.kind {
	case clusterUnreadable:
		return !answer.refused
	case clusterSame:
		state := stateString(answer.cluster.State)
		return o.matchesCreateRead(h.id, *answer.cluster) && state != failedState && !goingAway(state)
	}
	return false
}

func (c clusterCreate) readCreatedFrom(ctx context.Context, h heldCluster, answer clusterAnswer, prior createEvidence, intent createReadbackIntent) (clusterModel, createVerdict) {
	claim, resp := c.observed, c.resp
	if !claim.validFinalRead(h, answer, intent.created) {
		v := createVerdict{clear: true}
		if confirmClusterClaim(ctx, h, answer, claim.token, &v.diagnostics) {
			v.diagnostics.AddError("The cluster create receipt changed", "No cluster was recorded. Verify ownership before retrying.")
		}
		return clusterModel{}, v
	}
	if intent.created {
		claim.createSucceeded = claim.createSucceeded || answer.snapshot().confirmsCreate(claim.uid, claim.firstExecution)
		intent.succeeded = claim.createSucceeded
	}
	if intent.adopt || intent.created || !claim.durableToken {
		return c.clusterCreateReadback(ctx, h, answer, prior, intent)
	}
	var ds diag.Diagnostics
	if !confirmClusterClaim(ctx, h, answer, claim.token, &ds) || !c.claim(h).confirmInputs(ctx, *answer.cluster, &ds) {
		return clusterModel{}, createVerdict{clear: true, diagnostics: ds}
	}
	if stateString(answer.cluster.State) == string(k0rdent.ClusterStateActive) {
		answer, ds = c.claim(h).reconcile(ctx, answer, resp)
		if ds.HasError() || !c.claim(h).confirmInputs(ctx, *answer.cluster, &ds) {
			return clusterModel{}, createVerdict{clear: true, diagnostics: ds}
		}
	}
	intent.verifiedSSH = claim.verifiedSSH
	m, v := c.clusterCreateReadback(ctx, h, answer, prior, intent)
	v.diagnostics.Append(ds...)
	if v.diagnostics.HasError() && !v.project {
		v.clear, v.state = true, ""
	}
	return m, v
}

func (c clusterCreate) clusterCreateReadback(ctx context.Context, h heldCluster, answer clusterAnswer, prior createEvidence, intent createReadbackIntent) (clusterModel, createVerdict) {
	r, plan, private := c.r, c.model, c.resp.Private
	m, found, ds := r.projectAnswer(ctx, answer, plan, clusterAnswerProjection{phase: "readback", action: opReadCluster, waitVPC: !intent.adopt}, private)
	if found && !ds.HasError() {
		var users types.Set
		var reported bool
		var d diag.Diagnostics
		if intent.verifiedSSH != nil {
			users, d = sshAccessState(ctx, intent.verifiedSSH, clusterSSHAccessState(m.SSHAccess))
			reported = !d.HasError()
		} else {
			users, reported, d = r.readSSHAccess(ctx, h.target, h.id, m.SSHAccess)
		}
		ds.Append(d...)
		if reported && (!noSSHUsers(users) || noSSHUsers(m.SSHAccess)) {
			m.SSHAccess = users
		}
		m.SSHAccess = sshAccessWithoutUnknownCredentials(ctx, m.SSHAccess, &ds)
	}
	event := confirmedCreateReadback{now: answer.snapshot(), tokenMatched: answer.kind == clusterSame && answer.cluster.Id == h.id && (!intent.adopt || matchesCreateToken(plan.CreateToken.ValueString(), m.createToken)),
		another: answer.kind == clusterAnother || answer.refused}
	advanced := advance(prior, event)
	intent.state = cmp.Or(m.State.ValueString(), intent.state)
	v := readbackVerdict(h.id, receivedReadback{intent: intent, failure: m.failed, resp: answer.response, event: event, advanced: advanced}, ds)
	if v.project {
		v.diagnostics.Append(recordUnmanagedPoolCounts(ctx, private, m, answer.cluster)...)
	}
	return m, v
}

func reportClusterIdentityError(ctx context.Context, err error, diags *diag.Diagnostics) bool {
	var identity *clusterIdentityError
	if !errors.As(err, &identity) {
		return false
	}
	addClusterIdentityError(ctx, diags)
	return true
}
