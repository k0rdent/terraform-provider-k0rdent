package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// A create that is safe to send twice.
//
// The platform makes a create safe to repeat only when it names its id: a
// second create with the same id answers 409 and makes nothing, while one with
// no id makes a new resource every time. No Idempotency-Key support was found,
// so every create here names an id, generating one when the configuration sets
// none.
//
// The id is made in Create, not in the plan: Terraform plans a create a second
// time during apply and refuses a known planned value that changed between the
// two ("Provider produced inconsistent final plan"), and a plan-time id derived
// from configuration would be shared by two resources with the same
// configuration.
//
// Nothing reaches state until Create returns, so every way out of Create after
// the request leaves carries the id, and a lost answer a read cannot settle
// records the id and fails. Terraform keeps that row tainted, so the next run
// refreshes it and either drops it or replaces it, and neither run makes a
// second one. Only a generated id is recorded that way: a configured id may
// already name something outside this state, and a tainted row pointing at it
// would let the next run plan to destroy it, so an unsettled create fails with
// nothing in state and the next run's 409 gives the import command. A process
// that dies between sending the create and returning reaches no state at all.
// A configured id's next 409 stops it with the import command, and a generated
// id makes a second resource.
//
// A 409 says something with that id exists, not who made it, so the provider
// adopts it only on proof. A kind with user tags carries a random create token
// under createTokenTag, and a read whose token matches is this call's. A kind
// without tags has only its id: a generated one is 16 random hex digits made in
// this call, so finding it is the same proof, while a configured id proves
// nothing and its 409 is reported with the import command. No configured token
// is adopted across runs, since a random one lives only as long as one Create.
// Resources that accept a durable token use the same proof to recover an
// interrupted run.

// createTokenTagSuffix follows the provider's name in the token's tag key.
const createTokenTagSuffix = "/create-token"

// createTokenTag is the tag a create token travels in, built from
// ProviderTypeName so a rename reaches it.
func createTokenTag() string {
	return "terraform-provider-" + ProviderTypeName + createTokenTagSuffix
}

// generatedIDPrefix starts every id this provider makes up. The API's pattern
// is `[a-z]([-a-z0-9]*[a-z0-9])?`, 1 to 63 characters: the prefix supplies the
// leading letter and the hex digits end on a letter or digit.
const generatedIDPrefix = "tf-"

// createAttempts bounds the sends after a lost answer that a read showed did
// not land. A resend after a refusal a busy dependency explains is bounded by
// the create's timeout instead, since each one waits for it first.
const createAttempts = 3

// createKey is what one Create call sends to make its create safe to repeat.
type createKey struct {
	id        string
	generated bool
	// token is empty for a kind that has no tags to carry one.
	token string
	// durableToken is a token configuration supplied for recovery across runs.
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
	// Local: no request was made.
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

// tagged adds the token to the user's tags, leaving theirs alone.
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

// taggedFreeform is tagged for the security group's freeform tags.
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

// keepCreateToken is tags with the platform's create token put back, since a
// PATCH's tags replace the platform's and the user's never carry it. A cluster
// without its token reads as made outside Terraform, which refuses the plan
// that would destroy it.
func keepCreateToken(tags *map[string]string, token string) *map[string]string {
	if tags == nil || token == "" {
		return tags
	}
	return createKey{token: token}.tagged(tags)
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

// createAnswer is what one create request came back with.
type createAnswer struct {
	// id is the id a 2xx answer named, empty when it named none. It is
	// compared with the id sent, never adopted in its place.
	id string
	// uid is the uid a 2xx answer named, empty when it named none.
	uid  string
	resp *http.Response
	body []byte
	err  error
}

// createLookup is what reading an id back found.
type createLookup struct {
	found bool
	token string
	// uid is the uid of what was found, empty when it named none.
	uid string
	// resp, body and err describe a read that failed. The service's 404 is not
	// a failure: it is found == false with all three empty.
	resp *http.Response
	body []byte
	err  error
}

func (l createLookup) failed() bool { return l.err != nil || l.resp != nil }

// createOutcome is how a converging create ended.
type createOutcome int

const (
	// createFailed: nothing to record. The diagnostics say why.
	createFailed createOutcome = iota
	// createDone: the id names a resource this Create made. Carry on with it.
	createDone
	// createUnconfirmed: the answer was lost and a read could not say whether
	// the create landed. Record the id in state, so the next run refreshes it
	// rather than creating again, and fail.
	createUnconfirmed
)

// createdAs is the object a converging create ended on.
type createdAs struct {
	id string
	// uid is the platform's uid for it, empty when no answer or read named
	// one.
	uid string
	// adopted is an object the platform already had, taken over by its create token.
	adopted bool
}

// convergingCreate is one Create's create request, with what it needs to
// recover from a lost answer or a 409.
type convergingCreate struct {
	key createKey
	// kind is the resource as a sentence names it, e.g. "cluster".
	kind string
	// what names the call for addAPIError, e.g. "create the cluster".
	what apiCall
	// resourceName is the Terraform type, for the import command.
	resourceName string
	// importID turns an id into the form `terraform import` takes for it.
	importID func(id string) string
	send     func(ctx context.Context) createAnswer
	// lookup reads an id back.
	lookup func(ctx context.Context, id string) createLookup
	// lookupBeforeSend checks the scope for a recoverable create before writing.
	lookupBeforeSend bool
	// timeoutID is the id a 504 names in its metadata. Nil for a kind whose 504
	// names none.
	timeoutID func(resp *http.Response, body []byte) string
	// busy waits out a 409 the platform answers while something the create
	// depends on is mid-change. Nil for a kind whose create has no such 409.
	busy *busyRetry
	// retryOn are the reasons of a 409 the contract says to answer by sending
	// the create again: one that lost a race and made nothing. It goes at most
	// createAttempts times in all.
	retryOn []string
	// retryWait paces those resends as busyRetry paces its own, a jittered pause
	// of up to one poll interval that doubles with each resend. A refused create
	// can still hold quota for a moment, which the pause lets go.
	retryWait waitConfig
	// sleep is sleepOrCancel, or a test's stand-in.
	sleep func(context.Context, time.Duration) error
	// refused reports a refusal it can say more about than the platform's
	// answer, and whether it did. Nil reports every refusal as it came.
	refused func(diags *diag.Diagnostics, resp *http.Response, body []byte) bool
}

// run sends the create until it has an answer it can act on.
//
//   - 2xx: done, with the id sent and the uid the answer named. An answer
//     naming another id is refused.
//   - No answer: read the id back. Found and provably this call's: done. Found
//     and not provable: refused. Not found: send again, up to createAttempts.
//     The read failing too: unconfirmed, for a generated id.
//   - 409: read the id back. Provably this call's: done. Otherwise, when busy
//     says something the create depends on was mid-change and has settled, send
//     again. Otherwise the 409 is reported, with the import command when the id
//     exists.
//   - 504 naming an id in its metadata: the service persisted that resource for
//     this request and timed out starting its workflow. Done, with that id when
//     it is the one sent. Its uid is read back.
//   - Any other 502 or 504: the request may have been carried out behind the
//     gateway. Read the id back. Found and provably this call's: done. Not
//     found: the error is reported. The read failing: unconfirmed, for a
//     generated id.
//   - Anything else: reported as the platform answered it.
//
// A resource found by reading it back is done with the uid that read named.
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
		return createEnd{outcome: createDone, made: createdAs{id: id, uid: l.uid, adopted: true}}, true
	}
}

// createSubmission is one run of a converging create. It owns the
// diagnostics and the two resend counts, which end with the run: lost counts
// answers lost with the id reading as absent, raced counts 409s that lost a
// race and made nothing.
type createSubmission struct {
	c           convergingCreate
	diags       diag.Diagnostics
	lost, raced int
}

// createEnd is how a run ends: its outcome and the object it ended on.
type createEnd struct {
	outcome createOutcome
	made    createdAs
}

// ended turns the convergingCreate helpers' result into a run's end. Their
// diagnostics are the run's own, already appended through the pointer.
func ended(outcome createOutcome, made createdAs, _ diag.Diagnostics) (createEnd, bool) {
	return createEnd{outcome: outcome, made: made}, true
}

// answer acts on one create answer. It returns false when the create is to be
// sent again.
func (s *createSubmission) answer(ctx context.Context, a createAnswer) (createEnd, bool) {
	switch status := statusOf(a.resp); {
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

// failed ends the run with nothing to record.
func (s *createSubmission) failed() (createEnd, bool) {
	return createEnd{outcome: createFailed}, true
}

// accepted ends on a 2xx. The platform names the resource by the id it was
// sent, so an answer that leaves it out still says which one it made, and one
// that names another is refused rather than believed.
func (s *createSubmission) accepted(a createAnswer) (createEnd, bool) {
	c := s.c
	if a.id != "" && a.id != c.key.id {
		c.addNamedAnother(&s.diags, statusOf(a.resp), a.id)
		return s.failed()
	}
	return createEnd{outcome: createDone, made: createdAs{id: c.key.id, uid: a.uid}}, true
}

// lostAnswer reads the id back after a create that got no answer, and sends
// again while it reads as absent, up to createAttempts.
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

// conflict reads the id back after a 409. Provably this call's: done. A lost
// race that made nothing, or a dependency busy says has settled: send again.
// Otherwise the 409 is reported, or what was found under the id refused.
func (s *createSubmission) conflict(ctx context.Context, a createAnswer) (createEnd, bool) {
	c := s.c
	l := c.lookup(ctx, c.key.id)
	if l.found && c.proof(c.key.id, l) != "" {
		return ended(c.claim(&s.diags, c.key.id, l, "answered 409", a))
	}
	if !l.found && !l.failed() && c.lostRace(a) && s.raced+1 < createAttempts {
		return s.resendAfterRace(ctx, a)
	}
	// Something under the id that this call didn't make may be on its way out,
	// like a security group still tearing down, so busy reads it before the
	// 409 is reported as a name in use.
	if !l.failed() {
		again, waitErr := c.busy.afterConflict(ctx, a.resp, a.body)
		if again {
			return createEnd{}, false
		}
		if waitErr != nil {
			c.busy.report(&s.diags, c.what, a.resp, a.body, waitErr)
			return s.failed()
		}
	}
	if l.found {
		return ended(c.claim(&s.diags, c.key.id, l, "answered 409", a))
	}
	addAPIError(&s.diags, c.what, a.resp, a.body, nil)
	if l.failed() {
		addLookupError(&s.diags, c.kind, c.key.id, l)
	}
	return s.failed()
}

// resendAfterRace pauses before sending again a create that lost a race and
// made nothing.
func (s *createSubmission) resendAfterRace(ctx context.Context, a createAnswer) (createEnd, bool) {
	c := s.c
	s.raced++
	if err := c.pause(ctx, s.raced-1); err != nil {
		// Nothing was made, so the refusal is the answer.
		addAPIError(&s.diags, c.what, a.resp, a.body, nil)
		return s.failed()
	}
	tflog.Info(ctx, "the create lost a race and made nothing, so it's sent again",
		withRequestID(map[string]any{"id": c.key.id, nameAttempt: s.raced + 1}, a.resp, a.body))
	return createEnd{}, false
}

// gateway acts on a 502 or 504. A 504 naming an id in its metadata is the
// service's own answer. Any other may have been carried out behind the
// gateway, so the id is read back.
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

// namedTimeout ends on a 504 that names named as created.
func (s *createSubmission) namedTimeout(ctx context.Context, status int, named string) (createEnd, bool) {
	c := s.c
	if named != c.key.id {
		c.addNamedAnother(&s.diags, status, named)
		return s.failed()
	}
	// The service's own answer to this request: it persisted the resource and
	// timed out starting its workflow. That is proof enough, so the resource
	// is waited out like a 201.
	s.diags.AddWarning(
		fmt.Sprintf("The %s was created, and its workflow was slow to start", c.kind),
		fmt.Sprintf("The platform answered %d and named %s %q as created, so this apply "+
			"waits for it to settle rather than sending the create again.", status, c.kind, named),
	)
	// A 504 carries no uid, so it's read back now rather than on the first
	// read after the wait, which may come too late.
	made := createdAs{id: named}
	if l := c.lookup(ctx, named); l.found {
		made.uid = l.uid
	}
	return createEnd{outcome: createDone, made: made}, true
}

// unconfirmed ends a create that a read could not settle. A generated id is
// returned to be recorded, since whatever it names is this call's. A configured
// id is not, since it may name something this state never managed.
func (c convergingCreate) unconfirmed(diags diag.Diagnostics) (createOutcome, createdAs, diag.Diagnostics) {
	if !c.key.generated {
		return createFailed, createdAs{}, diags
	}
	return createUnconfirmed, createdAs{id: c.key.id}, diags
}

// namedOnTimeout is the id a 504 from the service names, if any. Only a 504
// carries one: the gateway's own timeouts do not.
func (c convergingCreate) namedOnTimeout(a createAnswer) string {
	if c.timeoutID == nil || statusOf(a.resp) != http.StatusGatewayTimeout {
		return ""
	}
	return c.timeoutID(a.resp, a.body)
}

// addNamedAnother refuses an answer that names a resource by an id this create
// did not send. The platform makes the resource under the id it is sent, so
// adopting this one would put an id in state that this apply never chose, and a
// later destroy would delete whatever it names. Nothing is recorded for either
// id, and both are left for the operator to look at.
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

// claim decides whether a resource found under id is this call's. why reads as
// "the create ...", and a is the answer quoted on a refusal.
func (c convergingCreate) claim(diags *diag.Diagnostics, id string, l createLookup, why string, a createAnswer) (createOutcome, createdAs, diag.Diagnostics) {
	proof := c.proof(id, l)
	if c.key.durableToken && refuseAdoptionWithoutUID(diags, c.kind, l.uid) {
		return createFailed, createdAs{}, *diags
	}
	if proof == "" {
		c.addNotOurs(diags, id, l, why, a)
		return createFailed, createdAs{}, *diags
	}
	diags.AddWarning(
		fmt.Sprintf("The %s was created, though the create did not say so", c.kind),
		fmt.Sprintf("The create for %s %q %s. Reading it back found it, and %s, so this apply "+
			"carries on with it rather than creating another.", c.kind, id, why, proof),
	)
	return createDone, createdAs{id: id, uid: l.uid, adopted: c.key.durableToken}, *diags
}

// proof says how a resource found under id is shown to be this call's, or "".
func (c convergingCreate) proof(id string, l createLookup) string {
	switch {
	case c.key.token != "":
		if matchesCreateToken(c.key.token, l.token) {
			return "its create token matches the one this apply sent"
		}
	case c.key.generated && id == c.key.id:
		return "its id is the random one this apply generated"
	}
	return ""
}

// addNotOurs refuses a resource this call cannot show it made. l is the read
// that found it.
func (c convergingCreate) addNotOurs(diags *diag.Diagnostics, id string, l createLookup, why string, a createAnswer) {
	cannot := "it carries no create token from this apply"
	if c.key.durableToken {
		cannot = "its create token does not exactly match the `create_token` this configuration supplied"
		if l.token == "" {
			cannot = "it carries no create token, so it cannot exactly match the `create_token` this configuration supplied"
		}
	}
	if c.key.token == "" {
		cannot = aKindMidSentence(c.kind) + " has no tags to carry a create token, and its id was set in configuration"
	}
	// Another apply's token. Terraform saves nothing for a run killed before
	// its create returned, so the next apply meets the object that run left.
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
	}
	// The platform's next step might bypass the ownership check.
	var apiErr *k0rdent.APIError
	if a.resp != nil && errors.As(k0rdent.CheckResponse(a.resp, a.body), &apiErr) {
		detail += "\n\n" + apiErrorDetailGuided(apiErr, false)
	}
	diags.AddError(fmt.Sprintf("%s named %q already exists", aKind(c.kind), id), redactDiagnosticText(detail))
}

// recordUnconfirmed writes the plan to state under id, with every unknown value
// as null, for a create whose answer was lost and whose read failed. Terraform
// keeps the row tainted. Keeping what the configuration asked for, rather than
// the id alone, means the next refresh reads the resource back against it, so
// an untainted row plans clean rather than as an import would.
func recordUnconfirmed(ctx context.Context, plan tfsdk.Plan, state *tfsdk.State, id string) diag.Diagnostics {
	diags := recordPlan(plan, state)
	if diags.HasError() {
		return diags
	}
	diags.Append(state.SetAttribute(ctx, path.Root("id"), id)...)
	return diags
}

// recordPlan writes the plan to state with every unknown value as null, keeping
// what it knew, which is what Terraform holds a create that succeeds to.
func recordPlan(plan tfsdk.Plan, state *tfsdk.State) diag.Diagnostics {
	var diags diag.Diagnostics
	raw, err := tftypes.Transform(plan.Raw, func(_ *tftypes.AttributePath, v tftypes.Value) (tftypes.Value, error) {
		if !v.IsKnown() {
			return tftypes.NewValue(v.Type(), nil), nil
		}
		return v, nil
	})
	if err != nil {
		// Local: the provider could not copy its own plan.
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

// lookupFrom turns a generated GET that answered into a createLookup.
func lookupFrom(resp *http.Response, body []byte, ok bool, found func() (token, uid string)) createLookup {
	switch {
	case isNotFound(resp, body):
		return createLookup{}
	case !ok:
		return createLookup{resp: resp, body: body}
	default:
		token, uid := found()
		return createLookup{found: true, token: token, uid: uid}
	}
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

// scopedImportID is the import form for a project-scoped kind.
func scopedImportID(target clusterTarget) func(string) string {
	return func(id string) string { return target.region + "/" + target.project + "/" + id }
}

func nestedScopedImportID(target clusterTarget, parent string) func(string) string {
	return func(id string) string {
		return target.region + "/" + target.project + "/" + parent + "/" + id
	}
}

// createFinish is a Create from its converging create to its read back.
//
// State gets the plan under the id before the wait, with the scope, any parent
// and the uid the answer or read named, so the row stays bound to this object
// if the wait fails. A failed wait or read back leaves a tainted row rather than
// an orphan, which a later apply can finish or destroy, and nothing is ever
// deleted on a failed wait. The row holds the plan rather than the id alone
// because with node_pool null the refresh after `terraform untaint` adopted
// every pool.
//
// A wait that stops while the platform is still building says so and gives the
// untaint that lets the next apply wait for the same object. See resume.go.
type createFinish[M any] struct {
	// operation is the create's operationId, e.g. "createNetwork", which a
	// read back that answers 404 names.
	operation string
	target    clusterTarget
	// parentAttr and parentID name the resource a nested kind lives under,
	// such as a subnet's network. Empty for a project-scoped kind.
	parentAttr, parentID string
	wait                 func(ctx context.Context, id string) error
	// waitSummary is the error's summary when the wait fails. Empty means
	// "The <kind> did not become active", with the converging create's kind.
	waitSummary string
	// reportWait reports a failed wait. Nil means the plain addWaitError.
	reportWait func(diags *diag.Diagnostics, summary string, err error)
	// read reads the settled resource back. found is false on a 404.
	read func(ctx context.Context, id string) (state M, found bool, diags diag.Diagnostics)
}

// run runs create and finishes it, writing state and private as it goes, and
// returns the read back state and whether the read back found it. A failed
// create writes nothing. An unconfirmed one writes the plan under its id, as
// recordUnconfirmed says, and stops there. So does one whose wait fails.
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
	if ok {
		diags.Append(state.Set(ctx, &got)...)
		if made.adopted && refuseAdoptedDrift(create, plan, state, diags) {
			return none, false
		}
	}
	return got, ok
}

func (c convergingCreate) pause(ctx context.Context, n int) error {
	sleep := c.sleep
	if sleep == nil {
		sleep = sleepOrCancel
	}
	return sleep(ctx, fullJitter(backoffCeiling(c.retryWait, n, time.Minute)))
}

// lostRace reports whether a refused create carries a reason in retryOn.
func (c convergingCreate) lostRace(a createAnswer) bool {
	var refusal *k0rdent.APIError
	return errors.As(k0rdent.CheckResponse(a.resp, a.body), &refusal) && slices.ContainsFunc(c.retryOn, refusal.HasReason)
}

// An exact, nonempty token proves provenance, and apply needs a UID before it
// can record the row.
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

// replaceAdvice is the way out of a failed object: create it again, or delete it.
// `allow_replace` is there because replacing a cluster without this provider's
// create token, such as an imported one, is refused without it
// (create_guard.go). Only a cluster reaches it: it's the only kind with
// `waitsOutFailed` and a provisional create failure without a `reportWait`.
func replaceAdvice(kind, resourceName string) string {
	return fmt.Sprintf("To create the %s again, set `allow_replace = true` on this resource, run "+
		"`terraform apply -replace=<address>` with this resource's address, such as %s.example, then "+
		"remove `allow_replace`. To delete it, run `terraform destroy`.", kind, resourceName)
}

// aKind is kind with its indefinite article, capitalized: "A cluster".
func aKind(kind string) string {
	if kind != "" && strings.ContainsRune("aeiou", rune(kind[0])) {
		return "An " + kind
	}
	return "A " + kind
}

func aKindMidSentence(kind string) string {
	s := aKind(kind)
	return strings.ToLower(s[:1]) + s[1:]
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
