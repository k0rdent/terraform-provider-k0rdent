package provider

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

const createConflictWhy = "answered 409"

type createAnswer struct {
	admitted bool
	rejected error
	id       string
	uid      string
	resp     *http.Response
	body     []byte
	err      error
}

func (a createAnswer) conflicted() bool {
	return a.rejected == nil && a.err == nil && statusOf(a.resp) == http.StatusConflict
}

type createLookup struct {
	receipt string
	found   bool
	token   string
	uid     string
	state   string
	// owner is what the platform made the object for, and ownedBy the attribute
	// that shows it. Both are empty for a tenant's object.
	owner, ownedBy string
	// object is what a plan read, for the comparison in nameView.takeover.
	object any
	// bodyID is the ID the read's body names, nil when the kind's lookup doesn't report it.
	bodyID *string
	// resp, body and err describe a read that failed. A 404 is found == false with all three empty.
	resp *http.Response
	body []byte
	err  error
}

func (l createLookup) failed() bool { return l.err != nil || l.resp != nil }

func (l createLookup) absent() bool { return !l.found && !l.failed() }

type createOutcome int

const (
	createFailed createOutcome = iota
	createDone
	createUnconfirmed
)

type createdAs struct {
	id, uid string
	claimed bool
}

type convergingCreate struct {
	operation        string
	key              createKey
	kind             string
	what             apiCall
	resourceName     string
	importID         func(id string) string
	send             func(ctx context.Context) createAnswer
	lookup           func(ctx context.Context, id string) createLookup
	lookupBeforeSend bool
	useSDK           bool
	requireImport    bool
	waitDeleting     func(ctx context.Context, id string) error
	timeoutID        func(resp *http.Response, body []byte) string
	busy             *busyRetry
	retryOn          []string
	retryWait        waitConfig
	sleep            func(context.Context, time.Duration) error
	refused          func(diags *diag.Diagnostics, resp *http.Response, body []byte) bool
	conflictAdvice   func(ctx context.Context, diags *diag.Diagnostics)
}

type createSubmission struct {
	c           convergingCreate
	diags       diag.Diagnostics
	lost, raced int
}

type createEnd struct {
	outcome createOutcome
	made    createdAs
}

func ended(outcome createOutcome, made createdAs, _ diag.Diagnostics) (createEnd, bool) {
	return createEnd{outcome: outcome, made: made}, true
}

func (s *createSubmission) failed() (createEnd, bool) {
	return createEnd{outcome: createFailed}, true
}

func (s *createSubmission) refused() (createEnd, bool) {
	// A previous POST with a lost answer can still have created the object.
	if s.lost == 0 {
		s.c.key.reservation.release(&s.diags)
	}
	return s.failed()
}

func refuseAdoptionWithoutUID(diags *diag.Diagnostics, kind, uid string) bool {
	if uid != "" {
		return false
	}
	diags.AddError(fmt.Sprintf("Could not confirm the %s's identity", kind),
		fmt.Sprintf("The %s lookup returned no UID, so it can't show which object it found. Nothing was adopted. Plan again.", kind))
	return true
}

type createFinish[M scopedModel] struct {
	target               clusterTarget
	parentAttr, parentID string
	wait                 func(ctx context.Context, id string) error
	waitSummary          string
	reportWait           func(diags *diag.Diagnostics, summary string, err error)
	read                 func(ctx context.Context, id string) (state M, found bool, diags diag.Diagnostics)
	claim                func(ctx context.Context, made createdAs) (state M, diags diag.Diagnostics)
	ownership            func(M) (token, receipt string)
	adoptReceipt         func(context.Context, createdAs, string, *diag.Diagnostics)
	// keepOnTimeout is `on_create_timeout = "keep"`: a create whose wait
	// times out keeps its row untainted, as an interrupted one does.
	keepOnTimeout bool
	// held is the last answer that proved the created object, for a wait
	// that stops: the failure it showed, and what a kept row records.
	held heldCreate[M]
}

func (f createFinish[M]) heldAnswer(ctx context.Context, uid string) (M, answerFailure, bool) {
	if f.held == nil {
		var none M
		return none, answerFailure{}, false
	}
	return f.held(ctx, uid)
}

// seenCreate is what a plan found under the name of a create.
type seenCreate struct {
	key createKey
	// undecided is set while `create_token` or `adopt_uid` isn't known.
	undecided bool
	live      createLookup
	importID  string
}
