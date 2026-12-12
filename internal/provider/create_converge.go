package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const createTokenTagSuffix = "/create-token"

func createTokenTag() string {
	return "terraform-provider-" + ProviderTypeName + createTokenTagSuffix
}

const generatedIDPrefix = "tf-"

const createAttempts = 3

type createKey struct {
	id           string
	generated    bool
	token        string
	durableToken bool
}

func newCreateKey(configured types.String, carriesToken bool) (createKey, error) {
	key := createKey{id: configured.ValueString()}
	if configured.IsNull() || configured.IsUnknown() || key.id == "" {
		suffix, err := randomHex(8)
		if err != nil {
			return createKey{}, err
		}
		key.id, key.generated = generatedIDPrefix+suffix, true
	}
	if carriesToken {
		token, err := randomHex(16)
		if err != nil {
			return createKey{}, err
		}
		key.token = token
	}
	return key, nil
}

func addCreateKeyError(diags *diag.Diagnostics, kind string, err error) {
	diags.AddError(
		fmt.Sprintf("Could not name the new %s", kind),
		fmt.Sprintf("The provider makes an id and a create token from the system's random source "+
			"before it sends a create, and reading it failed: %s. Nothing was sent.", err),
	)
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (k createKey) tagged(tags *map[string]string) *map[string]string {
	if k.token == "" {
		return tags
	}
	out := map[string]string{createTokenTag(): k.token}
	if tags != nil {
		for name, v := range *tags {
			out[name] = v
		}
	}
	return &out
}

func (k createKey) taggedFreeform(tags *map[string]any) *map[string]any {
	if k.token == "" {
		return tags
	}
	out := map[string]any{createTokenTag(): k.token}
	if tags != nil {
		for name, v := range *tags {
			out[name] = v
		}
	}
	return &out
}

func createTokenOf(tags *map[string]string) string {
	if tags == nil {
		return ""
	}
	return (*tags)[createTokenTag()]
}

func keepCreateToken(tags *map[string]string, token string) *map[string]string {
	if tags == nil || token == "" {
		return tags
	}
	return createKey{token: token}.tagged(tags)
}

func readTagUpdateTarget[B any](ctx context.Context, kind, id string, read stateRead[B], diags *diag.Diagnostics) *B {
	current, readDiags := readObject(ctx, kind, read)
	diags.Append(readDiags...)
	if diags.HasError() {
		return nil
	}
	if current == nil {
		diags.AddError(fmt.Sprintf("The %s disappeared before the update", kind), fmt.Sprintf(
			"Reading %q before updating its tags answered 404. No update was sent. Run a fresh plan to reconcile state.", id))
	}
	return current
}

func createTokenOfFreeform(tags *map[string]any) string {
	if tags == nil {
		return ""
	}
	if s, ok := (*tags)[createTokenTag()].(string); ok {
		return s
	}
	return ""
}

type createAnswer struct {
	rejected error
	id       string
	uid      string
	resp     *http.Response
	body     []byte
	err      error
}

type createLookup struct {
	found bool
	token string
	uid   string
	// resp, body and err describe a read that failed. A 404 is found == false with all three empty.
	resp *http.Response
	body []byte
	err  error
}

func (l createLookup) failed() bool { return l.err != nil || l.resp != nil }

type createOutcome int

const (
	createFailed createOutcome = iota
	createDone
	createUnconfirmed
)

type createdAs struct {
	id  string
	uid string
	// adopted is an object the platform already had, taken over by its create token.
	adopted bool
}

type convergingCreate struct {
	key              createKey
	kind             string
	what             apiCall
	resourceName     string
	importID         func(id string) string
	send             func(ctx context.Context) createAnswer
	lookup           func(ctx context.Context, id string) createLookup
	lookupBeforeSend bool
	timeoutID        func(resp *http.Response, body []byte) string
	busy             *busyRetry
	retryOn          []string
	retryWait        waitConfig
	sleep            func(context.Context, time.Duration) error
	refused          func(diags *diag.Diagnostics, resp *http.Response, body []byte) bool
	tokenSetting     bool
	claims           *replacementClaims
}

const createTokenRetryAdvice = "A retry recovers an interrupted create without an import only when `create_token` was set before the first apply." // #nosec G101 -- This constant is advice text for the user, not a credential.

func (c convergingCreate) run(ctx context.Context) (createOutcome, createdAs, diag.Diagnostics) {
	s := &createSubmission{c: c}
	if c.lookupBeforeSend {
		if end, ok := s.recoverExisting(ctx); ok {
			return end.outcome, end.made, s.diags
		}
	}
	for {
		if end, ok := s.answer(ctx, c.send(ctx)); ok {
			return end.outcome, end.made, s.diags
		}
	}
}

func (s *createSubmission) recoverExisting(ctx context.Context) (createEnd, bool) {
	c := s.c
	id := c.key.id
	l := c.lookup(ctx, id)
	switch {
	case l.failed():
		s.diags.AddError(fmt.Sprintf("Could not check whether the %s already exists", c.kind),
			redactDiagnosticText(fmt.Sprintf("Reading %q before create failed. Nothing was sent. %s", id, lookupErrorText(l))))
		return s.failed()
	case !l.found:
		return createEnd{}, false
	case c.proof(id, l) == "":
		c.addNotOurs(&s.diags, id, l, "was stopped before sending it", createAnswer{})
		return s.failed()
	case refuseAdoptionWithoutUID(&s.diags, c.kind, l.uid):
		return s.failed()
	default:
		c.claims.remember(l.uid)
		return createEnd{outcome: createDone, made: createdAs{id: id, uid: l.uid, adopted: true}}, true
	}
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

func (s *createSubmission) answer(ctx context.Context, a createAnswer) (createEnd, bool) {
	switch status := statusOf(a.resp); {
	case a.rejected != nil:
		addWaitError(&s.diags, fmt.Sprintf("Could not %s", s.c.what), a.rejected)
		return s.failed()
	case a.err == nil && status/100 == 2:
		return s.accepted(a)
	case a.err != nil:
		return s.lostAnswer(ctx, a)
	case status == http.StatusConflict:
		return s.conflict(ctx, a)
	case status == http.StatusBadGateway || status == http.StatusGatewayTimeout:
		return s.gateway(ctx, a, status)
	default:
		if s.c.refused == nil || !s.c.refused(&s.diags, a.resp, a.body) {
			addAPIError(&s.diags, s.c.what, a.resp, a.body, nil)
		}
		return s.failed()
	}
}

func (s *createSubmission) failed() (createEnd, bool) {
	return createEnd{outcome: createFailed}, true
}

func (s *createSubmission) accepted(a createAnswer) (createEnd, bool) {
	c := s.c
	if a.id != "" && a.id != c.key.id {
		c.addNamedAnother(&s.diags, statusOf(a.resp), a.id)
		return s.failed()
	}
	return createEnd{outcome: createDone, made: createdAs{id: c.key.id, uid: a.uid}}, true
}

func (s *createSubmission) lostAnswer(ctx context.Context, a createAnswer) (createEnd, bool) {
	c := s.c
	if ctx.Err() != nil {
		c.addUnconfirmed(&s.diags, a.err, nil)
		return ended(c.unconfirmed(s.diags))
	}
	l := c.lookup(ctx, c.key.id)
	if l.failed() {
		c.addUnconfirmed(&s.diags, a.err, &l)
		return ended(c.unconfirmed(s.diags))
	}
	if l.found {
		return ended(c.claim(&s.diags, c.key.id, l, "lost its answer", a))
	}
	s.lost++
	if s.lost >= createAttempts {
		addAPIError(&s.diags, c.what, nil, nil, a.err)
		return s.failed()
	}
	tflog.Info(ctx, "the create's answer was lost and the id reads as absent, so sending it again",
		map[string]any{"id": c.key.id, nameAttempt: s.lost + 1, nameError: redactDiagnosticText(a.err.Error())})
	return createEnd{}, false
}

func (s *createSubmission) conflict(ctx context.Context, a createAnswer) (createEnd, bool) {
	c := s.c
	l := c.lookup(ctx, c.key.id)
	switch {
	case l.failed():
		addAPIError(&s.diags, c.what, a.resp, a.body, nil)
		addLookupError(&s.diags, c.kind, c.key.id, l)
		return s.failed()
	case l.found && c.proof(c.key.id, l) != "":
		return ended(c.claim(&s.diags, c.key.id, l, "answered 409", a))
	case !l.found && c.lostRace(a) && s.raced+1 < createAttempts:
		return s.resendAfterRace(ctx, a)
	}
	// What holds the id may be on its way out, so busy reads it before the 409 is reported as a name in use.
	switch again, waitErr := c.busy.afterConflict(ctx, a.resp, a.body); {
	case again:
		return createEnd{}, false
	case waitErr != nil:
		c.busy.report(&s.diags, c.what, a.resp, a.body, waitErr)
		return s.failed()
	case l.found:
		return ended(c.claim(&s.diags, c.key.id, l, "answered 409", a))
	}
	addAPIError(&s.diags, c.what, a.resp, a.body, nil)
	return s.failed()
}

func (s *createSubmission) resendAfterRace(ctx context.Context, a createAnswer) (createEnd, bool) {
	c := s.c
	s.raced++
	if err := c.pause(ctx, s.raced-1); err != nil {
		addAPIError(&s.diags, c.what, a.resp, a.body, nil)
		return s.failed()
	}
	tflog.Info(ctx, "the create lost a race and made nothing, so it's sent again",
		withRequestID(map[string]any{"id": c.key.id, nameAttempt: s.raced + 1}, a.resp, a.body))
	return createEnd{}, false
}

func (s *createSubmission) gateway(ctx context.Context, a createAnswer, status int) (createEnd, bool) {
	c := s.c
	if named := c.namedOnTimeout(a); named != "" {
		return s.namedTimeout(ctx, status, named)
	}
	l := c.lookup(ctx, c.key.id)
	if l.found {
		return ended(c.claim(&s.diags, c.key.id, l, fmt.Sprintf("answered %d", status), a))
	}
	addAPIError(&s.diags, c.what, a.resp, a.body, nil)
	if l.failed() {
		addLookupError(&s.diags, c.kind, c.key.id, l)
		return ended(c.unconfirmed(s.diags))
	}
	return s.failed()
}

func (s *createSubmission) namedTimeout(ctx context.Context, status int, named string) (createEnd, bool) {
	c := s.c
	if named != c.key.id {
		c.addNamedAnother(&s.diags, status, named)
		return s.failed()
	}
	s.diags.AddWarning(
		fmt.Sprintf("The %s was created, and its workflow was slow to start", c.kind),
		fmt.Sprintf("The platform answered %d and named %s %q as created, so this apply "+
			"waits for it to settle rather than sending the create again.", status, c.kind, named),
	)
	made := createdAs{id: named}
	if l := c.lookup(ctx, named); l.found {
		made.uid = l.uid
	}
	return createEnd{outcome: createDone, made: made}, true
}

func (c convergingCreate) unconfirmed(diags diag.Diagnostics) (createOutcome, createdAs, diag.Diagnostics) {
	// A configured id may name something this state never managed, so only a generated one is recorded.
	if !c.key.generated {
		return createFailed, createdAs{}, diags
	}
	return createUnconfirmed, createdAs{id: c.key.id}, diags
}

func (c convergingCreate) namedOnTimeout(a createAnswer) string {
	if c.timeoutID == nil || statusOf(a.resp) != http.StatusGatewayTimeout {
		return ""
	}
	return c.timeoutID(a.resp, a.body)
}

func (c convergingCreate) addNamedAnother(diags *diag.Diagnostics, status int, named string) {
	if c.key.durableToken {
		diags.AddError(fmt.Sprintf("The platform named another %s than the one this create sent", c.kind),
			redactDiagnosticText(fmt.Sprintf("The create sent %s %q, and the platform answered %d naming %q. Nothing was recorded. Check which %s exists, then plan again with the same `id`, scope and `create_token`.",
				c.kind, c.key.id, status, named, c.kind)))
		return
	}
	diags.AddError(
		fmt.Sprintf("The platform named another %s than the one this create sent", c.kind),
		redactDiagnosticText(fmt.Sprintf("The create sent %s %q, and the platform answered %d naming %q. "+
			"The platform makes a resource under the id it is sent, so the provider doesn't take "+
			"the answer at its word, and nothing is recorded in state.\n\n"+
			"Check which of the two exists. If %q is the one this configuration describes, import it, "+
			"%s:\n\n"+
			"    terraform import <address> %s",
			c.kind, c.key.id, status, named, named, addressHint(c.resourceName), c.importID(named))),
	)
}

func (c convergingCreate) claim(diags *diag.Diagnostics, id string, l createLookup, why string, a createAnswer) (createOutcome, createdAs, diag.Diagnostics) {
	proof := c.proof(id, l)
	if proof == "" {
		c.addNotOurs(diags, id, l, why, a)
		return createFailed, createdAs{}, *diags
	}
	if c.key.durableToken && refuseAdoptionWithoutUID(diags, c.kind, l.uid) {
		return createFailed, createdAs{}, *diags
	}
	c.claims.remember(l.uid)
	carries := ", so this apply carries on with it rather than creating another."
	diags.AddWarning(
		fmt.Sprintf("The %s was created, though the create did not say so", c.kind),
		fmt.Sprintf("The create for %s %q %s. Reading it back found it, and %s%s", c.kind, id, why, proof, carries),
	)
	return createDone, createdAs{id: id, uid: l.uid, adopted: c.key.durableToken}, *diags
}

func (c convergingCreate) proof(id string, l createLookup) string {
	proof, _ := c.provenance(id, l)
	return proof
}

// One of proof and cannot is empty.
func (c convergingCreate) provenance(id string, l createLookup) (proof, cannot string) {
	switch {
	case matchesCreateToken(c.key.token, l.token):
		return "its create token matches the one this apply sent", ""
	case c.key.token == "" && c.key.generated && id == c.key.id:
		return "its id is the random one this apply generated", ""
	case c.key.token == "":
		return "", aKindMidSentence(c.kind) + " has no tags to carry a create token, and its id was set in configuration"
	case !c.key.durableToken:
		return "", "it carries no create token from this apply"
	case l.token == "":
		return "", "it carries no create token, so it cannot exactly match the `create_token` this configuration supplied"
	default:
		return "", "its create token does not exactly match the `create_token` this configuration supplied"
	}
}

func (c convergingCreate) addNotOurs(diags *diag.Diagnostics, id string, l createLookup, why string, a createAnswer) {
	_, cannot := c.provenance(id, l)
	likely := ""
	if c.key.token != "" && l.token != "" {
		likely = " It carries this provider's create token from another apply, so a Terraform apply made it. " +
			"Most often that's an apply stopped before it could save state, such as a killed process or a lost " +
			"CI runner. Another configuration that uses the same `id` leaves one too, and so does a " +
			"project deleted and created again with the same id, since the platform keeps what a " +
			"deleted project held and lists it under the new one."
	}
	detail := fmt.Sprintf("The create for %s %q %s. Reading it back found one this apply cannot "+
		"show it created, since %s, so it is not taken over.%s\n\n", c.kind, id, why, cannot, likely)
	if c.key.durableToken {
		detail += "To recover a run interrupted while creating this " + c.kind + ", pass the same `create_token` " +
			"it used, with the same `id`, `region`, and `project`. Otherwise choose another `id`."
	} else {
		detail += fmt.Sprintf("If it is the one this configuration describes, import it, %s:\n\n    terraform import <address> %s\n\n"+
			"If another configuration or workspace manages it, choose another `id` for this one.",
			addressHint(c.resourceName), c.importID(id))
		if c.tokenSetting {
			detail += " " + createTokenRetryAdvice
		}
	}
	// Unguided: the platform's next step might bypass the ownership check.
	var apiErr *k0rdent.APIError
	if errors.As(k0rdent.CheckResponse(a.resp, a.body), &apiErr) {
		detail += "\n\n" + apiErrorDetailGuided(apiErr, false)
	}
	diags.AddError(fmt.Sprintf("%s named %q already exists", aKind(c.kind), id), redactDiagnosticText(detail))
}

func recordUnconfirmed(ctx context.Context, plan tfsdk.Plan, state *tfsdk.State, id string) diag.Diagnostics {
	diags := recordPlan(plan, state)
	if diags.HasError() {
		return diags
	}
	diags.Append(state.SetAttribute(ctx, path.Root("id"), id)...)
	return diags
}

func recordPlan(plan tfsdk.Plan, state *tfsdk.State) diag.Diagnostics {
	var diags diag.Diagnostics
	raw, err := tftypes.Transform(plan.Raw, func(_ *tftypes.AttributePath, v tftypes.Value) (tftypes.Value, error) {
		if !v.IsKnown() {
			return tftypes.NewValue(v.Type(), nil), nil
		}
		return v, nil
	})
	if err != nil {
		diags.AddError("Could not record the create", err.Error())
		return diags
	}
	state.Raw = raw
	return diags
}

func (c convergingCreate) addUnconfirmed(diags *diag.Diagnostics, sendErr error, l *createLookup) {
	detail := fmt.Sprintf("The create for %s %q got no answer: %s", c.kind, c.key.id, sendErr)
	if l != nil {
		detail += fmt.Sprintf("\n\nReading %q back to see whether it landed failed too: %s",
			c.key.id, lookupErrorText(*l))
	}
	if c.key.durableToken {
		detail += "\n\nNothing is recorded. Plan again with the same `id`, `region`, `project`, and `create_token` so the next apply can recover the " + c.kind + " if the create landed."
	} else if c.key.generated {
		detail += fmt.Sprintf("\n\nState records %q so that the next run reads it back rather than "+
			"creating another. Terraform marks it tainted: if the next plan finds it and proposes to "+
			"replace it, `terraform untaint` keeps it as it is.", c.key.id)
	} else {
		detail += fmt.Sprintf("\n\nNothing is recorded in state, because %q was set in configuration "+
			"and may name a %s this state does not manage. If the create did land, the next run's "+
			"create answers 409 and gives the import command.", c.key.id, c.kind)
		if c.tokenSetting {
			detail += " " + createTokenRetryAdvice
		}
	}
	diags.AddError(fmt.Sprintf("Could not confirm the %s was created", c.kind), redactDiagnosticText(detail))
}

func addLookupError(diags *diag.Diagnostics, kind, id string, l createLookup) {
	diags.AddError(
		fmt.Sprintf("Could not read the %s back after its create", kind),
		redactDiagnosticText(fmt.Sprintf("Reading %q back failed: %s", id, lookupErrorText(l))),
	)
}

func lookupErrorText(l createLookup) string {
	if l.err != nil {
		return l.err.Error()
	}
	err := k0rdent.CheckResponse(l.resp, l.body)
	var apiErr *k0rdent.APIError
	if errors.As(err, &apiErr) {
		return apiErrorDetail(apiErr)
	}
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("the platform answered %s", l.resp.Status) + requestIDLine(k0rdent.RequestIDFromHeader(l.resp.Header))
}

func statusOf(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}

type json201Response[T any] interface {
	k0rdent.HTTPResulter
	GetJSON201() *T
}

func createAnswerFrom[T any](got json201Response[T], err error, identity func(*T) (id, uid string)) createAnswer {
	if err != nil {
		return createAnswer{err: err}
	}
	resp, body := got.HTTPResult()
	a := createAnswer{resp: resp, body: body}
	if named := got.GetJSON201(); named != nil {
		a.id, a.uid = identity(named)
	}
	return a
}

func lookupCreate[T any](ctx context.Context, read stateRead[T], proof func(*T) (token, uid string)) createLookup {
	found, resp, body, err := read(ctx)
	switch {
	case err != nil:
		return createLookup{err: err}
	case isNotFound(resp, body):
		return createLookup{}
	case found == nil:
		return createLookup{resp: resp, body: body}
	default:
		token, uid := proof(found)
		return createLookup{found: true, token: token, uid: uid}
	}
}

func checkedCreateKey(id types.String, tags bool, kind string, diags *diag.Diagnostics) (createKey, bool) {
	key, err := newCreateKey(id, tags)
	if err != nil {
		addCreateKeyError(diags, kind, err)
	}
	return key, err == nil
}

func timeoutMetadataID(key string) func(*http.Response, []byte) string {
	return func(resp *http.Response, body []byte) string {
		var apiErr *k0rdent.APIError
		if errors.As(k0rdent.CheckResponse(resp, body), &apiErr) {
			for _, d := range apiErr.Details {
				if meta, ok := d["metadata"].(map[string]any); ok {
					if id, ok := meta[key].(string); ok && id != "" {
						return id
					}
				}
			}
		}
		return ""
	}
}

func scopedImportID(target clusterTarget) func(string) string {
	return func(id string) string { return target.region + "/" + target.project + "/" + id }
}

func nestedScopedImportID(target clusterTarget, parent string) func(string) string {
	return func(id string) string {
		return target.region + "/" + target.project + "/" + parent + "/" + id
	}
}

type createFinish[M scopedModel] struct {
	operation            string
	target               clusterTarget
	parentAttr, parentID string
	wait                 func(ctx context.Context, id string) error
	waitSummary          string
	reportWait           func(diags *diag.Diagnostics, summary string, err error)
	read                 func(ctx context.Context, id string) (state M, found bool, diags diag.Diagnostics)
}

func (f createFinish[M]) run(ctx context.Context, create convergingCreate, plan tfsdk.Plan, state *tfsdk.State, private privateWriter, diags *diag.Diagnostics) (M, bool) {
	var none M
	outcome, made, createDiags := create.run(ctx)
	diags.Append(createDiags...)
	if outcome == createFailed {
		return none, false
	}
	id := made.id
	diags.Append(recordUnconfirmed(ctx, plan, state, id)...)
	if f.parentAttr != "" {
		diags.Append(state.SetAttribute(ctx, path.Root(f.parentAttr), f.parentID)...)
	}
	setCreatedScope(ctx, f.target, state, diags)
	diags.Append(recordUID(ctx, private, made.uid)...)
	if outcome == createUnconfirmed {
		return none, false
	}

	got, ok := finishCreateWait(f.wait(ctx, id), create.kind, create.resourceName, func(err error) {
		summary := f.waitSummary
		if summary == "" {
			summary = fmt.Sprintf("The %s did not become active", create.kind)
		}
		switch {
		case f.reportWait != nil:
			f.reportWait(diags, summary, err)
		case failedWhenStopped(err):
			addAdvisedError(diags, summary, "Nothing was deleted. "+
				replaceAdvice(create.kind, create.resourceName), err)
		default:
			addWaitError(diags, summary, err)
		}
	}, createWaitReadback[M]{
		read:        func() (M, bool, diag.Diagnostics) { return f.read(ctx, id) },
		goneSummary: fmt.Sprintf("The new %s could not be read back", create.kind),
		goneDetail:  fmt.Sprintf("`%s` reported %q as created but reading it answered 404.", f.operation, id),
	}, diags)
	if !ok {
		return got, false
	}
	uid := got.scoped().uid
	if made.uid != "" && uid != "" && made.uid != uid {
		diags.AddError(fmt.Sprintf("The new %s changed identity during create", create.kind),
			fmt.Sprintf("Reading %q found another object under that ID. Terraform kept the created object's UID in state. Run `terraform plan` to refresh state before applying again.", id))
		return none, false
	}
	diags.Append(state.Set(ctx, &got)...)
	if made.adopted && refuseAdoptedDrift(create, plan, state, diags) {
		return none, false
	}
	diags.Append(recordUID(ctx, private, uid)...)
	return got, true
}

func (c convergingCreate) pause(ctx context.Context, n int) error {
	sleep := c.sleep
	if sleep == nil {
		sleep = sleepOrCancel
	}
	return sleep(ctx, fullJitter(backoffCeiling(c.retryWait, n, time.Minute)))
}

func (c convergingCreate) lostRace(a createAnswer) bool {
	var refusal *k0rdent.APIError
	return errors.As(k0rdent.CheckResponse(a.resp, a.body), &refusal) && slices.ContainsFunc(c.retryOn, refusal.HasReason)
}

func matchesCreateToken(configured, actual string) bool {
	return configured != "" && actual == configured
}

func refuseAdoptionWithoutUID(diags *diag.Diagnostics, kind, uid string) bool {
	if uid != "" {
		return false
	}
	diags.AddError(fmt.Sprintf("Could not confirm the %s's identity", kind),
		fmt.Sprintf("The token-matched %s lookup returned no UID. Nothing was adopted. Plan again.", kind))
	return true
}

func replaceAdvice(kind, resourceName string) string {
	return fmt.Sprintf("To create the %s again, set `allow_replace = true` on this resource, run "+
		"`terraform apply -replace=<address>` with this resource's address, such as %s.example, then "+
		"remove `allow_replace`. To delete it, run `terraform destroy`.", kind, resourceName)
}

// refuseAdoptedDrift refuses to record an object this create adopted by its
// token when the state it would record differs from the plan. It clears the
// state, so nothing is recorded, and reports true.
func refuseAdoptedDrift(c convergingCreate, plan tfsdk.Plan, state *tfsdk.State, diags *diag.Diagnostics) bool {
	if state.Raw.IsNull() || diags.HasError() {
		return false
	}
	drift := newCreateDrift(c.kind, false, plan)
	var refused diag.Diagnostics
	// The create records allow_replace from the plan after this, and create_token is write-only.
	drift.compareAll(&refused, plan.Raw, state.Raw, allowReplaceAttribute, createTokenAttribute)
	if !refused.HasError() {
		return false
	}
	diags.Append(refused...)
	state.Raw = tftypes.NewValue(state.Raw.Type(), nil)
	return true
}
