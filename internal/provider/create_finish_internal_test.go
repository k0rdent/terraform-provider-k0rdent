package provider

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// finishModel stands in for a nested kind's model: an id, a parent, the
// scope, one configured value and one only the read back fills in.
type finishModel struct {
	ID      types.String `tfsdk:"id"`
	Network types.String `tfsdk:"network"`
	Region  types.String `tfsdk:"region"`
	Project types.String `tfsdk:"project"`
	Name    types.String `tfsdk:"name"`
	State   types.String `tfsdk:"state"`
	uid     string
}

func (m finishModel) scoped() scopedFields {
	return scopedFields{region: m.Region, project: m.Project, id: m.ID.ValueString(), uid: m.uid, state: m.State, settlement: createSettlement{name: m.State.ValueString(), outcome: settled}}
}

var finishSchema = schema.Schema{Attributes: map[string]schema.Attribute{
	"id":      schema.StringAttribute{Optional: true, Computed: true},
	"network": schema.StringAttribute{Required: true},
	"region":  schema.StringAttribute{Optional: true, Computed: true},
	"project": schema.StringAttribute{Optional: true, Computed: true},
	"name":    schema.StringAttribute{Required: true},
	"state":   schema.StringAttribute{Computed: true},
}}

// finishPlan is a plan with the id, the scope and the read only value
// unknown, as Terraform hands Create one.
func finishPlan(t *testing.T) tfsdk.Plan {
	t.Helper()
	object, ok := finishSchema.Type().TerraformType(context.Background()).(tftypes.Object)
	if !ok {
		t.Fatal("schema is not an object")
	}
	unknown := tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	return tfsdk.Plan{Schema: finishSchema, Raw: tftypes.NewValue(object, map[string]tftypes.Value{
		"id": unknown, "region": unknown, "project": unknown, "state": unknown,
		"network": tftypes.NewValue(tftypes.String, "n1"),
		"name":    tftypes.NewValue(tftypes.String, "web"),
	})}
}

// finishCase is one create, from its first send to its finished state.
type finishCase struct {
	// answers are what each send gets, in order. The last repeats.
	answers []createAnswer
	lookup  createLookup
	waitErr error
	// readFound is false for a read back that answers 404.
	readFound bool
	// readError is the summary of an error the read back reports, empty for
	// none.
	readError string

	wantOK    bool
	wantSends int
	wantWaits int
	wantReads int
	// wantError is a substring of the first error's summary, empty for none.
	wantError string
	// wantWarning is a substring of a warning's summary, empty for none.
	wantWarning string
	// wantState is the state attribute values to check, "" for null.
	wantState map[string]string
	// wantNullState says nothing at all may be written.
	wantNullState bool
}

// createdUID is the UID a complete create answer names and its read back confirms.
const createdUID = "00000000-0000-4000-8000-0000000000bb"

func answerCreated(id string) createAnswer {
	return createAnswer{resp: &http.Response{StatusCode: http.StatusCreated, Status: "201 Created"}, id: id, uid: createdUID}
}

func TestATakeoverSavesNothingBeforeItFinishes(t *testing.T) {
	for _, stop := range []string{"", "the object doesn't settle", "a change is refused", "the last read finds nothing", "the last read fails", "the last read shows another setting"} {
		t.Run(cmp.Or(stop, "finished"), func(t *testing.T) { checkTakeoverBeforeSave(t, stop) })
	}
}

func checkTakeoverBeforeSave(t *testing.T, stop string) {
	const id, token, uid = "tf-recovered", "original-token", "original-uid"
	plan := finishPlan(t)
	state := tfsdk.State{Schema: plan.Schema, Raw: tftypes.NewValue(plan.Raw.Type(), nil)}
	private := memPrivate{}
	var diags diag.Diagnostics
	unsaved := func(when string) {
		if !state.Raw.IsNull() || len(private) != 0 {
			t.Errorf("state or private data was saved before %s", when)
		}
	}
	_, ok := createFinish[finishModel]{
		claimWait: func(context.Context, createdAs) error {
			unsaved("the object settled")
			if stop == "the object doesn't settle" {
				return stoppedWaiting{last: creatingState}
			}
			return nil
		},
		claim: func(context.Context, createdAs) diag.Diagnostics {
			unsaved("the open changes were sent")
			var ds diag.Diagnostics
			if stop == "a change is refused" {
				ds.AddError("Refused", "The platform refused the change.")
			}
			return ds
		},
		claimed: func(context.Context, createdAs) (finishModel, diag.Diagnostics, diag.Diagnostics) {
			unsaved("the last read")
			var differs, failed diag.Diagnostics
			switch stop {
			case "the last read finds nothing":
				failed.AddError("Gone", "The platform answered 404.")
			case "the last read fails":
				failed.AddError("Unreadable", "The platform answered 500.")
			case "the last read shows another setting":
				differs.AddError("Different", "The platform reports another name.")
			}
			return finishModel{ID: types.StringValue(id), uid: uid}, differs, failed
		},
	}.run(t.Context(), convergingCreate{
		key:  createKey{id: id, token: token, derived: true, durableToken: true},
		kind: "thing", lookupBeforeSend: true,
		importID: func(id string) string { return id },
		lookup: func(context.Context, string) createLookup {
			return createLookup{found: true, uid: uid, token: token}
		},
	}, createRecording{plan: plan, state: &state, private: private, diags: &diags})
	stopped := stop != ""
	if ok == stopped || diags.HasError() != stopped || state.Raw.IsNull() != stopped {
		t.Fatalf("ok=%t, state null=%t, diagnostics=%v", ok, state.Raw.IsNull(), diags)
	}
	if held := heldUID(t.Context(), private); (held == uid) == stopped {
		t.Errorf("saved UID = %q with stopped = %t", held, stopped)
	}
}

func TestCreateFinish(t *testing.T) {
	key, err := newCreateKey(types.StringValue("t1"), true)
	if err != nil {
		t.Fatal(err)
	}
	lost := createAnswer{err: errors.New("connection reset by peer")}
	readFailed := createLookup{resp: &http.Response{StatusCode: http.StatusInternalServerError, Status: "500 Internal Server Error"}}
	finished := map[string]string{"network": "n1", "region": "test", "project": "elsewhere", "name": "web", "state": "active"}
	// The plan, as for a lost answer, so a refresh after `terraform untaint`
	// reads the resource against what was configured.
	waitFailedRow := map[string]string{"network": "n1", "region": "test", "project": "elsewhere", "name": "web", "state": ""}

	for name, tc := range map[string]finishCase{
		"created, settled and read back": {
			answers: []createAnswer{answerCreated(key.id)}, readFound: true,
			wantOK: true, wantSends: 1, wantWaits: 1, wantReads: 1,
			wantState: finished,
		},
		// The row a failed wait leaves is what keeps the resource from being
		// orphaned: it carries the id, the scope and the parent, so the next
		// refresh reads it where it is.
		"wait fails": {
			answers: []createAnswer{answerCreated(key.id)}, waitErr: errors.New("the platform reports state failed"),
			wantSends: 1, wantWaits: 1,
			wantError: "The thing did not become active",
			wantState: waitFailedRow,
		},
		"read back answers 404": {
			answers: []createAnswer{answerCreated(key.id)}, readFound: false,
			wantSends: 1, wantWaits: 1, wantReads: 1,
			wantError: "The new thing could not be read back",
			wantState: waitFailedRow,
		},
		// The read's own error is the whole story: it is not also reported as
		// a 404.
		"read back fails": {
			answers: []createAnswer{answerCreated(key.id)}, readError: "Could not read the thing",
			wantSends: 1, wantWaits: 1, wantReads: 1,
			wantError: "Could not read the thing",
			wantState: waitFailedRow,
		},
		"lost answer, then the lookup finds it": {
			answers: []createAnswer{lost}, lookup: createLookup{found: true, uid: createdUID, token: key.token}, readFound: true,
			wantOK: true, wantSends: 1, wantWaits: 1, wantReads: 1,
			wantWarning: "was created, though the create did not say so",
			wantState:   finished,
		},
		"lost answer, the lookup finds nothing, and the resend lands": {
			answers: []createAnswer{lost, answerCreated(key.id)}, readFound: true,
			wantOK: true, wantSends: 2, wantWaits: 1, wantReads: 1,
			wantState: finished,
		},
		"a create that never left, and the resend lands": {
			answers: []createAnswer{{err: errNoConnection}, answerCreated(key.id)}, readFound: true,
			wantOK: true, wantSends: 2, wantWaits: 1, wantReads: 1,
			wantState: finished,
		},
		// Nothing goes to state, since the ID may name an object this state
		// never managed. The next apply sends the same ID again.
		"lost answer that a read cannot settle": {
			answers: []createAnswer{lost}, lookup: readFailed,
			wantSends: 1,
			wantError: "Could not confirm the thing was created", wantNullState: true,
		},
		"refused": {
			answers:   []createAnswer{{resp: &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request"}}},
			wantSends: 1, wantError: "Could not create the thing", wantNullState: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			var sends, waits, reads int
			create := convergingCreate{
				operation: "createThing",
				key:       key, kind: "thing", what: "create the thing", resourceName: ResourceName("thing"),
				importID: func(id string) string { return id },
				send: func(context.Context) createAnswer {
					a := tc.answers[min(sends, len(tc.answers)-1)]
					sends++
					return a
				},
				lookup: func(context.Context, string) createLookup { return tc.lookup },
			}

			plan := finishPlan(t)
			state := tfsdk.State{Schema: plan.Schema, Raw: tftypes.NewValue(plan.Raw.Type(), nil)}
			const readUID = createdUID
			resp := resource.CreateResponse{}
			freshPrivate(t, &resp.Private, nil)
			var diags diag.Diagnostics
			got, ok := createFinish[finishModel]{
				target:     clusterTarget{region: "test", project: "elsewhere"},
				parentAttr: "network", parentID: "n1",
				wait: func(_ context.Context, waited string) error {
					waits++
					if waited != key.id {
						t.Errorf("waited for %q, want %q", waited, key.id)
					}
					return tc.waitErr
				},
				read: func(_ context.Context, read string) (finishModel, bool, diag.Diagnostics) {
					reads++
					var readDiags diag.Diagnostics
					if tc.readError != "" {
						readDiags.AddError(tc.readError, "The platform answered 500.")
					}
					return finishModel{
						ID: types.StringValue(read), Network: types.StringValue("n1"),
						Region: types.StringValue("test"), Project: types.StringValue("elsewhere"),
						Name: types.StringValue("web"), State: types.StringValue("active"), uid: readUID,
					}, tc.readFound, readDiags
				},
			}.run(ctx, create, createRecording{plan: plan, state: &state, private: resp.Private, diags: &diags})

			if ok != tc.wantOK {
				t.Errorf("ok = %t, want %t: %v", ok, tc.wantOK, diags)
			}
			if ok && heldUID(ctx, resp.Private) != readUID {
				t.Errorf("recorded uid = %q, want readback uid %q", heldUID(ctx, resp.Private), readUID)
			}
			if ok && got.ID.ValueString() != key.id {
				t.Errorf("returned id = %s, want %q", got.ID, key.id)
			}
			if sends != tc.wantSends || waits != tc.wantWaits || reads != tc.wantReads {
				t.Errorf("sends, waits, reads = %d, %d, %d, want %d, %d, %d",
					sends, waits, reads, tc.wantSends, tc.wantWaits, tc.wantReads)
			}
			assertFirstError(t, diags, tc.wantError)
			if notFound := "could not be read back"; !strings.Contains(tc.wantError, notFound) {
				for _, e := range diags.Errors() {
					if strings.Contains(e.Summary(), notFound) {
						t.Errorf("a read back that did not answer 404 was reported as one: %q", e.Summary())
					}
				}
			}
			if tc.wantWarning != "" && !hasWarning(diags, tc.wantWarning) {
				t.Errorf("no warning saying %q in %v", tc.wantWarning, diags.Warnings())
			}
			if tc.wantNullState {
				if !state.Raw.IsNull() {
					t.Errorf("state was written for a create that failed: %v", state.Raw)
				}
				return
			}
			// A created resource is never lost from state: every way out
			// after the create carries its id.
			if got := stateID(t, state); got != key.id {
				t.Errorf("id in state = %q, want %q", got, key.id)
			}
			for attr, want := range tc.wantState {
				var v types.String
				if d := state.GetAttribute(ctx, path.Root(attr), &v); d.HasError() {
					t.Errorf("reading %s from state: %v", attr, d)
					continue
				}
				switch {
				case want == "" && !v.IsNull():
					t.Errorf("%s in state = %s, want null", attr, v)
				case want != "" && v.ValueString() != want:
					t.Errorf("%s in state = %s, want %q", attr, v, want)
				}
			}
		})
	}
}

// A kind can name its own wait failure and say more about it, as the instance
// group does about a node that failed for want of SSH access.
func TestCreateFinishReportsAWaitFailureTheKindsWay(t *testing.T) {
	plan := finishPlan(t)
	state := tfsdk.State{Schema: plan.Schema, Raw: tftypes.NewValue(plan.Raw.Type(), nil)}
	var diags diag.Diagnostics
	_, ok := createFinish[finishModel]{
		target:     clusterTarget{region: "test", project: "elsewhere"},
		parentAttr: "network", parentID: "n1",
		wait: func(context.Context, string) error {
			return errors.New("the platform reports the thing as failed")
		},
		waitSummary: "This side of the thing did not become active",
		reportWait: func(diags *diag.Diagnostics, summary string, err error) {
			addAdvisedError(diags, summary, "Check its SSH access.", err)
		},
		read: func(context.Context, string) (finishModel, bool, diag.Diagnostics) {
			t.Error("read after a failed wait")
			return finishModel{}, false, nil
		},
	}.run(context.Background(), convergingCreate{
		operation: "createThing",
		key:       createKey{id: "t1"}, kind: "thing", what: "create the thing",
		send: func(context.Context) createAnswer {
			return answerCreated("t1")
		},
	}, createRecording{plan: plan, state: &state, private: nil, diags: &diags})
	if ok {
		t.Fatal("a failed wait finished")
	}
	assertFirstError(t, diags, "This side of the thing did not become active")
	if d := diags.Errors()[0].Detail(); !strings.Contains(d, "Check its SSH access.") {
		t.Errorf("the kind's advice is missing from %q", d)
	}
	if got := stateID(t, state); got != "t1" {
		t.Errorf("id in state = %q, want t1", got)
	}
}

// A wait that stops while the platform is still building, on its timeout or
// on an interrupt, fails the create so no pipeline reads the object as ready.
// The object stays in state, and the error says it's still running and gives
// the untaint and apply that wait for it. A kind's own failure wording isn't
// used for it.
func TestCreateFinishReportsACreateStillRunning(t *testing.T) {
	for name, stopped := range map[string]stoppedWaiting{
		"timed out":   {what: "the thing to finish creating", waited: time.Hour, last: "creating"},
		"interrupted": {what: "the thing to finish creating", waited: time.Minute, last: "creating", interrupted: true},
	} {
		t.Run(name, func(t *testing.T) {
			plan := finishPlan(t)
			state := tfsdk.State{Schema: plan.Schema, Raw: tftypes.NewValue(plan.Raw.Type(), nil)}
			var diags diag.Diagnostics
			_, ok := createFinish[finishModel]{
				target:     clusterTarget{region: "test", project: "elsewhere"},
				parentAttr: "network", parentID: "n1",
				wait: func(context.Context, string) error { return stopped },
				reportWait: func(*diag.Diagnostics, string, error) {
					t.Error("a create still running was reported as a failed wait")
				},
				read: func(context.Context, string) (finishModel, bool, diag.Diagnostics) {
					t.Error("read after a wait that stopped")
					return finishModel{}, false, nil
				},
			}.run(context.Background(), convergingCreate{
				operation: "createThing",
				key:       createKey{id: "t1"}, kind: "thing", what: "create the thing", resourceName: ResourceName("thing"),
				send: func(context.Context) createAnswer {
					return answerCreated("t1")
				},
			}, createRecording{plan: plan, state: &state, private: nil, diags: &diags})
			if ok {
				t.Fatal("a create still running finished")
			}
			if got := stateID(t, state); got != "t1" {
				t.Errorf("id in state = %q, want t1", got)
			}
			if stopped.interrupted {
				// Terraform halts an interrupted run anyway, and a warning
				// keeps the row untainted so the next apply waits for it.
				if errs := diags.Errors(); len(errs) != 0 {
					t.Fatalf("errors = %v, want none, so Terraform doesn't taint the row", errs)
				}
				containsAll(t, "the warning", diagText(diags), "The thing is still being created",
					"The run was interrupted while the thing was `creating`", "State records it untainted",
					"apply waits for this same thing")
				return
			}
			if errs := diags.Errors(); len(errs) != 1 {
				t.Fatalf("errors = %v, want one, so the apply exits 1", errs)
			}
			e := diags.Errors()[0]
			text := e.Summary() + "\n" + e.Detail()
			for _, want := range []string{"The thing is still being created", "still `creating`",
				"still be running", "tainted", "terraform untaint '<address>'\n    terraform apply",
				ResourceName("thing") + ".example", "Don't run `terraform apply` first"} {
				if !strings.Contains(text, want) {
					t.Errorf("the error does not say %q:\n%s", want, text)
				}
			}
			if !strings.Contains(text, "`timeouts`") {
				t.Errorf("the error doesn't name the timeout:\n%s", text)
			}
		})
	}
}

func assertFirstError(t *testing.T, diags diag.Diagnostics, want string) {
	t.Helper()
	switch errs := diags.Errors(); {
	case want == "" && len(errs) > 0:
		t.Errorf("unexpected errors: %v", errs)
	case want != "" && len(errs) == 0:
		t.Errorf("no error, want one saying %q", want)
	case want != "" && !strings.Contains(errs[0].Summary(), want):
		t.Errorf("first error = %q, want one saying %q", errs[0].Summary(), want)
	}
}

// Every way a create learns the uid of what it made is recorded before the
// wait, so a wait that fails leaves the row bound to that object: the 2xx
// answer, the read that claims it after a lost answer, a 409 or a 502, and
// the read after a 504 that names it.
func TestACreateRecordsTheUIDBeforeItsWait(t *testing.T) {
	const made = "00000000-0000-4000-8000-0000000000aa"
	key, err := newCreateKey(types.StringValue("t1"), true)
	if err != nil {
		t.Fatal(err)
	}
	status := func(code int) createAnswer {
		return createAnswer{resp: &http.Response{StatusCode: code, Status: http.StatusText(code)}}
	}
	found := createLookup{found: true, uid: made, token: key.token}
	for name, tc := range map[string]struct {
		answer  createAnswer
		lookup  createLookup
		timeout bool
	}{
		"201":                           {answer: createAnswer{resp: status(http.StatusCreated).resp, id: key.id, uid: made}},
		"lost answer, then read back":   {answer: createAnswer{err: errors.New("connection reset by peer")}, lookup: found},
		"409, then read back":           {answer: status(http.StatusConflict), lookup: found},
		"502, then read back":           {answer: status(http.StatusBadGateway), lookup: found},
		"504 naming it, then read back": {answer: status(http.StatusGatewayTimeout), lookup: found, timeout: true},
		"201 naming the ID without a UID, then read back": {
			answer: createAnswer{resp: status(http.StatusCreated).resp, id: key.id}, lookup: found},
	} {
		t.Run(name, func(t *testing.T) {
			create := convergingCreate{
				operation: "createThing",
				key:       key, kind: "thing", what: "create the thing", resourceName: ResourceName("thing"),
				importID: func(id string) string { return id },
				send:     func(context.Context) createAnswer { return tc.answer },
				lookup:   func(context.Context, string) createLookup { return tc.lookup },
			}
			if tc.timeout {
				create.timeoutID = func(*http.Response, []byte) string { return key.id }
			}
			plan := finishPlan(t)
			state := tfsdk.State{Schema: plan.Schema, Raw: tftypes.NewValue(plan.Raw.Type(), nil)}
			resp := resource.CreateResponse{}
			freshPrivate(t, &resp.Private, nil)
			var diags diag.Diagnostics
			createFinish[finishModel]{
				target:     clusterTarget{region: "test", project: "elsewhere"},
				parentAttr: "network", parentID: "n1",
				wait: func(context.Context, string) error { return errors.New("the platform reports the thing as failed") },
				read: func(context.Context, string) (finishModel, bool, diag.Diagnostics) {
					t.Error("read after a failed wait")
					return finishModel{}, false, nil
				},
			}.run(context.Background(), create, createRecording{plan: plan, state: &state, private: resp.Private, diags: &diags})
			assertFirstError(t, diags, "The thing did not become active")
			want := made
			if tc.answer.uid == "" && !tc.lookup.found {
				want = ""
			}
			if got := heldUID(context.Background(), resp.Private); got != want {
				t.Errorf("recorded uid = %q, want %q", got, want)
			}
		})
	}
}
