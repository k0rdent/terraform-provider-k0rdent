package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func (o *clusterCreateObservation) recordCreateAnswer(id string, result behavior.Result[cluster.Observation], sendErr error) createAnswer {
	o.sentCreate, o.needsProof = true, true
	created, response, raw, err := sdkResult(result, sendErr)
	admitted := clusterCreateAdmitted(result.Answer.HTTP, sendErr)
	o.admitted = o.admitted || admitted
	// A resend can conflict with the original request if it arrived late.
	// The conflict does not establish ownership. The lookup still must.
	o.lostReply = !admitted && ((result.Answer.HTTP == nil && sendErr != nil) ||
		(o.lostReply && statusOf(response) == http.StatusConflict))
	a := createAnswer{resp: response, body: raw, err: err, admitted: admitted}
	if created != nil {
		a.id, a.uid = created.Id, uidOf(created.Uid)
		if a.id == id {
			o.observePost(*created, a.uid)
		}
	}
	if a.err == nil && !o.durableToken {
		o.createdHere = !o.needsProof && statusOf(a.resp)/100 == 2
	}
	return a
}

func clusterCreateAdmitted(response *http.Response, err error) bool {
	if response != nil {
		return response.StatusCode == http.StatusCreated
	}
	// If reading the body failed, the SDK preserves the status on the error.
	var apiErr *k0rdent.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusCreated
}

func (o *clusterCreateObservation) observePost(created cluster.Observation, uid string) {
	if uid == "" {
		// Preserve lifecycle from a sparse POST without treating it as UID proof.
		o.state = stateString(created.State)
		return
	}
	o.needsProof = false
	o.seeCreate(created)
	if uid == o.uid {
		// The 201 that names this create's ID and UID admits the cluster, so
		// its lifecycle is the create's, even when its tags don't echo the
		// create token that a later read has to show.
		o.lifecycle = &created
	}
	o.createdHere = uid == o.uid
}

func clusterCreateLookup(h heldCluster, key createKey, observed *clusterCreateObservation) func(context.Context, string) createLookup {
	return func(ctx context.Context, id string) createLookup {
		lookup := h
		lookup.id = id
		a := lookup.get(ctx)
		switch a.kind {
		case clusterGone:
			return createLookup{}
		case clusterUnbound:
			if a.cluster.Id != id {
				return createLookup{found: true}
			}
			token := createTokenOf(presentMap(a.cluster.Tags))
			if !observed.sentCreate && token != key.token && key.adopts(a.uid, token) {
				observed.adopt(token)
			}
			observed.lookupMatched = !observed.sentCreate && observed.proves(*a.cluster) && a.uid != ""
			observed.seeObservation(*a.cluster)
			observed.verifiedLookup = observed.lostReply && observed.createdHere && observed.uid == a.uid && observed.matchesCreateRead(id, *a.cluster)
			return createLookup{found: true, token: token, uid: a.uid, state: stateString(a.cluster.State)}
		default:
			return createLookup{resp: a.response, body: a.raw, err: a.transport}
		}
	}
}

func (o *clusterCreateObservation) submit(ctx context.Context, create convergingCreate, recording createRecording, reset func()) (createOutcome, createdAs, diag.Diagnostics) {
	outcome, made, ds := create.runReserved(ctx, recording, o.reservesBeforeSend, reset)
	if o.createdHere {
		noteSent(ctx, "create request")
	} else if o.lookupMatched && o.durableToken && outcome == createDone && len(ds) == 0 {
		ds.AddWarning("The cluster exists from an earlier apply",
			redactDiagnosticText(fmt.Sprintf("This apply takes over %q, because its create token matches the one in the configuration.", made.id)))
	}
	return outcome, made, ds
}

func (o *clusterCreateObservation) reservesBeforeSend(made createdAs) bool {
	return !made.lookedAt.IsZero() && o.isClaim() && (o.uid == "" || o.uid == made.uid)
}

// adopt goes by the token of a cluster whose UID is in `adopt_uid`. A
// configured token that it doesn't carry is written once it's taken over.
func (o *clusterCreateObservation) adopt(token string) {
	if o.tokenConfigured {
		o.missingToken = o.token
	}
	o.token, o.durableToken = token, true
}
