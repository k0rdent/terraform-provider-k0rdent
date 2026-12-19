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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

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
			detail += " " + interruptedCreateAdvice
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

const interruptedCreateAdvice = "A retry recovers an interrupted create without an import only when `create_token` was set before the first apply."
