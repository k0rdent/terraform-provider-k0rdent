package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

const tokenMismatchCauses = " Anyone with tag access can copy a create token. A killed process or lost CI runner may have stopped an apply before it saved state. " +
	"Another configuration may use the same ID. A recreated project may also list objects from the previous project."

func createRecoveryAdvice(kind, resourceName, importID string, durableToken bool) string {
	advice := fmt.Sprintf("If another configuration or workspace manages it, choose another `id` for this one. "+
		"If none does, import it, %s:\n\n    terraform import <address> %s",
		addressHint(resourceName), importID)
	if durableToken {
		return fmt.Sprintf("To recover a run interrupted while creating this %s, pass the same `create_token` "+
			"it used, with the same `id`, `region`, and `project`. %s", kind, advice)
	}
	return advice
}

// canProve is false when nothing a read finds could show the object is this
// create's after a 504: an import-only kind with an ID this apply didn't
// generate, or no create token and an ID set in configuration.
func (c convergingCreate) canProve() bool {
	if c.requireImport {
		return c.key.generated
	}
	return c.key.token != "" || c.key.generated || c.key.derived
}

// proofAfterTimeout is proofAfterSend for a 504's answer, outside the submission.
func (c convergingCreate) proofAfterTimeout(id string, l createLookup) string {
	if c.requireImport && c.key.generated {
		proof, _ := c.provenance(id, l)
		return proof
	}
	return c.proof(id, l)
}

func (c convergingCreate) addUnprovable(diags *diag.Diagnostics, why string) {
	reason := aKindMidSentence(c.kind) + " found under an ID this apply didn't generate has to be imported"
	if !c.requireImport {
		_, reason = c.provenance(c.key.id, createLookup{})
	}
	diags.AddError(fmt.Sprintf("Could not confirm the new %s is the one this apply made", c.kind),
		redactDiagnosticText(fmt.Sprintf("The create for %s %q %s, without its UID. Since %s, nothing a read "+
			"finds under that ID can show it's the one this apply made, so nothing is recorded in state.\n\n%s",
			c.kind, c.key.id, why, reason, createRecoveryAdvice(c.kind, c.resourceName, c.importID(c.key.id), false))))
}

// proveAfterWait reads id again after a 504 that named it left no proven
// UID, and returns the UID only when the read shows the object is this
// create's. keep reports whether state should still hold the generated ID so
// the next apply reads it back.
func (c convergingCreate) proveAfterWait(ctx context.Context, id string, diags *diag.Diagnostics) (uid string, keep bool) {
	l := c.lookup(ctx, id)
	switch {
	case l.failed() || !l.found:
		detail := fmt.Sprintf("Reading %q after its create's wait found nothing to prove it's the object this apply made", id)
		if l.failed() {
			detail = fmt.Sprintf("Reading %q after its create's wait failed: %s", id, lookupErrorText(l))
		}
		diags.AddError(fmt.Sprintf("Could not confirm the new %s's identity", c.kind), redactDiagnosticText(detail+
			". Nothing from the read was recorded. Run `terraform plan` to refresh state before applying again."))
		return "", c.key.generated
	case c.proofAfterTimeout(id, l) == "":
		c.addNotOurs(diags, id, l, "answered 504 naming it as created", createAnswer{})
		c.key.reservation.release(diags)
		return "", false
	case refuseAdoptionWithoutUID(diags, c.kind, l.uid):
		return "", c.key.generated
	}
	return l.uid, false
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

func (s *createSubmission) claim(l createLookup, why string, a createAnswer) (createOutcome, createdAs, diag.Diagnostics) {
	c := s.c
	id := c.key.id
	diags := &s.diags
	proof := s.proofAfterSend(l, a)
	if proof == "" {
		c.addNotOurs(diags, id, l, why, a)
		c.key.reservation.release(diags)
		return createFailed, createdAs{}, *diags
	}
	if refuseAdoptionWithoutUID(diags, c.kind, l.uid) {
		c.key.reservation.release(diags)
		return createFailed, createdAs{}, *diags
	}
	diags.AddWarning(
		fmt.Sprintf("The %s was created, though the create did not say so", c.kind),
		fmt.Sprintf("The create for %s %q %s. Reading it back found it, and %s, so this apply "+
			"carries on with it rather than creating another.", c.kind, id, why, proof),
	)
	return createDone, createdAs{id: id, uid: l.uid, claimed: true}, *diags
}

func (s *createSubmission) proofAfterSend(l createLookup, a createAnswer) string {
	c := s.c
	if c.requireImport && c.key.generated {
		status := statusOf(a.resp)
		if a.err != nil || status == http.StatusBadGateway || status == http.StatusGatewayTimeout ||
			status == http.StatusConflict && s.lost > 0 {
			proof, _ := c.provenance(c.key.id, l)
			return proof
		}
	}
	return c.proof(c.key.id, l)
}

func (c convergingCreate) proof(id string, l createLookup) string {
	if c.requireImport {
		return ""
	}
	proof, _ := c.provenance(id, l)
	return proof
}

// One of proof and cannot is empty.
func (c convergingCreate) provenance(id string, l createLookup) (proof, cannot string) {
	matched := c.key.sdkKey().MatchesProof(sdk.CreateIdentity{ID: id, Token: l.token})
	derived := c.provesDerivedID(id, l.token)
	switch {
	case l.bodyID != nil && *l.bodyID == "":
		return "", "the read names no ID"
	case l.bodyID != nil && *l.bodyID != id:
		return "", fmt.Sprintf("the read answered with another ID, %q", *l.bodyID)
	case matched:
		return "its create token matches the one this apply sent", ""
	case derived:
		return "its id is the one derived from the configured create token and scope", ""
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

// A derived ID without a token is evidence only for a kind that has to be imported.
func (c convergingCreate) provesDerivedID(id, observedToken string) bool {
	return c.requireImport && c.key.derived && c.key.token == "" && id == c.key.id && observedToken == ""
}

func (c convergingCreate) addNotOurs(diags *diag.Diagnostics, id string, l createLookup, why string, a createAnswer) {
	summary := fmt.Sprintf("%s named %q already exists", aKind(c.kind), id)
	var detail string
	if l.state == stateDeleting {
		summary = fmt.Sprintf("The %s %q is still being deleted", c.kind, id)
		detail = fmt.Sprintf("The create for %s %q %s. The platform reports the existing one as `deleting`, and its id "+
			"stays taken until that finishes. Nothing is recorded in state. Wait until reading it answers 404, then "+
			"apply again, or choose another `id`.", c.kind, id, why)
	} else if c.requireImport {
		detail = "The existing object has to be imported before this configuration can manage it.\n\n" +
			createRecoveryAdvice(c.kind, c.resourceName, c.importID(id), false)
		if _, cannot := c.provenance(id, l); cannot != "" {
			detail = fmt.Sprintf("The create can't show it made the object, since %s. ", cannot) + detail
		}
	} else {
		_, cannot := c.provenance(id, l)
		causes := ""
		if c.key.token != "" && l.token != "" {
			causes = tokenMismatchCauses
		}
		detail = fmt.Sprintf("The create for %s %q %s. Reading it back found one this apply cannot "+
			"show it created, since %s, so it is not taken over.%s\n\n", c.kind, id, why, cannot, causes)
		detail += createRecoveryAdvice(c.kind, c.resourceName, c.importID(id), c.key.durableToken)
	}
	// Unguided: the platform's next step might bypass the ownership check.
	var apiErr *k0rdent.APIError
	if errors.As(k0rdent.CheckResponse(a.resp, a.body), &apiErr) {
		detail += "\n\n" + apiErrorDetailGuided(apiErr, false)
	}
	diags.AddError(summary, redactDiagnosticText(detail))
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
	if advice := unansweredMintAdvice(sendErr); advice != "" {
		detail += "\n\n" + advice
	}
	if c.requireImport && !c.key.generated {
		detail += fmt.Sprintf("\n\nNothing is recorded in state. Check the original scope and parent. If a new create finds the object, verify ownership and import it with `terraform import <address> %s`. A retry cannot adopt it by token.", c.importID(c.key.id))
	} else if c.key.durableToken {
		detail += "\n\nNothing is recorded. Plan again with the same `id`, `region`, `project`, and `create_token`. The provider can recover the " + c.kind + " only if identity and claim checks pass."
	} else if c.key.generated {
		detail += "\n\n" + keptUnprovenIDAdvice
	} else {
		detail += fmt.Sprintf("\n\nNothing is recorded in state, because %q was set in configuration "+
			"and may name a %s this state does not manage. The next run's create answers 409 and gives the import command when it reaches that conflict. A preflight refusal can happen first.", c.key.id, c.kind)
	}
	diags.AddError(fmt.Sprintf("Could not confirm the %s was created", c.kind), redactDiagnosticText(detail))
}

// provenance says why the object is this create's, or why nothing shows that.
// One of the two is empty.
func (k createKey) provenance(kind, id string, l createLookup) (proof, cannot string) {
	if proof = k.proves(id, l); proof != "" {
		return proof, ""
	}
	switch {
	case l.owner != "":
		return "", "the platform made it"
	case l.bodyID != nil && *l.bodyID == "":
		return "", "the read names no ID"
	case l.bodyID != nil && *l.bodyID != id:
		return "", fmt.Sprintf("the read answered with another ID, %q", *l.bodyID)
	case k.token == "" && k.hasTags:
		return "", "this configuration sets no `create_token`, so nothing shows that the object is its own"
	case k.token == "":
		return "", aKindMidSentence(kind) + " has no tags to carry a create token, and its id was set in configuration"
	case !k.durableToken:
		return "", "it carries no create token from this apply"
	case l.token == "":
		return "", "it carries no create token, so it cannot exactly match the `create_token` this configuration supplied"
	default:
		return "", "its create token does not exactly match the `create_token` this configuration supplied"
	}
}

// proves is the proof that the object is this create's, or "". What the
// platform made for itself is nobody's, whatever it carries.
func (k createKey) proves(id string, l createLookup) string {
	switch {
	case l.owner != "", l.bodyID != nil && *l.bodyID != id:
		return ""
	case k.sdkKey().MatchesProof(sdk.CreateIdentity{ID: id, Token: l.token}):
		return "its create token matches the one this apply sent"
	case k.provesDerivedID(id, l.token):
		return "its id is the one derived from the configured create token and scope"
	case k.adopts(l.uid, l.token):
		return "its UID is the one in `adopt_uid`"
	}
	return ""
}

// provesDerivedID accepts the ID derived from the token as proof for a kind
// that has no tags. A kind with tags has to show the token itself.
func (k createKey) provesDerivedID(id, observedToken string) bool {
	return k.derived && k.token == "" && id == k.id && observedToken == ""
}

// unnamedReadAdvice is for a read whose body doesn't name the ID it was asked
// for. Nothing can prove what it shows, `adopt_uid` included.
const unnamedReadAdvice = "Nothing can take it over while its read doesn't name this ID. Plan again. If the read stays " +
	"like that, report it to whoever runs the landscape, or choose another `id`."

// notOursAdvice says what to do about an object under the create's name that
// nothing shows to be this configuration's.
func notOursAdvice(kind string, key createKey, l createLookup) string {
	const elsewhere = "If another configuration or workspace manages it, choose another `id` for this one."
	if l.bodyID != nil && *l.bodyID != key.id {
		return unnamedReadAdvice
	}
	if key.contradicts(l.token) {
		return otherTokenAdvice(key.id, l.uid, l.token) + " " + elsewhere
	}
	if key.adoptUID != "" && l.uid != "" {
		return fmt.Sprintf("`adopt_uid` names another %s, with UID %q. This one has UID %q. ", kind, key.adoptUID, l.uid) +
			adoptAdvice(kind, l.uid, key.durableToken)
	}
	return adoptAdvice(kind, l.uid, key.durableToken)
}

// takeOverAdvice ends a sentence about an object that `adopt_uid` can take over.
func takeOverAdvice(uid string) string {
	if uid == "" {
		return "take it over with `adopt_uid` set to its UID in the resource, and apply again."
	}
	return "take it over with this line in the resource, and apply again:\n\n" + adoptLine(uid)
}

// otherTokenAdvice is for an object with another create token than the
// configured one. v0.1.0 made one up if none was set. Its user never saw it and
// can't set it back, so `adopt_uid` is the way then.
func otherTokenAdvice(id, uid, token string) string {
	if uid == "" || !legacyToken.MatchString(token) {
		return "Set `create_token` back to the token this object was made with, if this configuration made it. " +
			"`adopt_uid` doesn't help while the tokens differ."
	}
	return fmt.Sprintf("Version 0.1.0 made up a create token like the one it carries when `create_token` wasn't set. "+
		"If this configuration made it that way, and no other configuration or workspace manages it, "+
		"remove `create_token`, put these lines in the resource, and apply again:\n\n    id        = %q\n%s\n\n"+
		"If this configuration did set that token, set `create_token` back to it.", id, adoptLine(uid))
}

// adoptAdvice is createRecoveryAdvice for an object whose UID may be unknown.
func adoptAdvice(kind, uid string, durableToken bool) string {
	advice := "If another configuration or workspace manages it, choose another `id` for this one. If none does, "
	advice += takeOverAdvice(uid)
	if durableToken {
		return fmt.Sprintf("To recover a run interrupted while creating this %s, pass the same `create_token` "+
			"it used, with the same `id`, `region`, and `project`. %s", kind, advice)
	}
	return advice
}

// platformOwned is the summary and detail for an object the platform made.
func platformOwned(kind string, l createLookup, id, importID string) (summary, detail string) {
	return fmt.Sprintf("The %s %q is owned by the platform", kind, id),
		redactDiagnosticText(fmt.Sprintf("The platform reports %s %q with `%s` %q, so the platform provisioned "+
			"it, and the tenant API rejects any write to it or delete of it. Apply refuses a create under this ID and sends nothing. "+
			"A destroy-first replacement is refused before its delete, and a create-before-destroy replacement at its create. "+
			"Both keep the row.\n\n"+
			"If this state holds it, as it does for `terraform apply -replace=<address>`, apply without `-replace`. If it "+
			"doesn't, you can only track it: import it with `terraform import <address> %s`. Otherwise choose another `id`.",
			aKindMidSentence(kind), id, l.ownedBy, l.owner, importID))
}
