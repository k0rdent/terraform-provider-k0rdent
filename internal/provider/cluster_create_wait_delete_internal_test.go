package provider

import (
	"context"
	"testing"
)

func TestClusterCreateDiscardsTheDeletedUIDBeforeRetrying(t *testing.T) {
	t.Parallel()
	const id, oldUID, token = "shifted", "old-cluster", "token"
	var marks takeovers
	done, fate := marks.startDelete(deletedObject{uid: oldUID}, "", nil)
	if fate != goesOut {
		t.Fatalf("could not reserve the old cluster for deletion: %v", fate)
	}
	unsent := clusterCreateObservation{token: token, durableToken: true, tokenConfigured: true}
	observed := unsent
	looked := false
	create := convergingCreate{
		key:  createKey{id: id, token: token, durableToken: true, hasTags: true},
		kind: nameCluster, lookupBeforeSend: true,
		lookup: func(context.Context, string) createLookup {
			if looked {
				return createLookup{}
			}
			looked = true
			observed.uid, observed.sawActive, observed.lookupMatched = oldUID, true, true
			done(goesOut)
			return createLookup{found: true, uid: oldUID, token: token, state: settledState}
		},
		send: func(context.Context) createAnswer {
			if observed.uid != "" || observed.sawActive || observed.lookupMatched {
				t.Error("the new create kept observations of the deleted cluster")
			}
			observed.uid, observed.createdHere = createdUID, true
			return answerCreated(id)
		},
	}
	recording := createRecording{private: memPrivate{}, taken: &marks}
	outcome, made, ds := observed.submit(t.Context(), create, recording, func() { observed = unsent })
	if outcome != createDone || made.uid != createdUID || ds.HasError() {
		t.Fatalf("did not create a new cluster after deletion: outcome %v, UID %q, diagnostics %v", outcome, made.uid, ds)
	}
}
