package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

// at formats the object type and ID for diagnostics, including the scope when
// an import ID is available.
func (c convergingCreate) at(id string) string {
	if c.importID == nil {
		return fmt.Sprintf("%s %q", c.kind, id)
	}
	return fmt.Sprintf("%s %q", c.kind, c.importID(id))
}

// canProve is false when nothing a read finds could show the object is this
// create's after a 504: no create token, and an ID set in configuration.
func (c convergingCreate) canProve() bool {
	return c.key.token != "" || c.key.derived || c.key.madeUp
}

func (c convergingCreate) addUnprovable(diags *diag.Diagnostics, why string) {
	_, reason := c.provenance(c.key.id, createLookup{})
	diags.AddError(fmt.Sprintf("Could not confirm the new %s is the one this apply made", c.kind),
		redactDiagnosticText(fmt.Sprintf("The create for %s %q %s, without its UID. Since %s, nothing a read "+
			"finds under that ID can show it's the one this apply made, so nothing is recorded in state.\n\nLook for %s. %s",
			c.kind, c.key.id, why, reason, c.at(c.key.id), adoptAdvice(c.kind, "", false))))
}

// proveAfterWait reads id again after a 504 that named it left no proven
// UID, and returns the UID only when the read shows the object is this
// create's.
func (c convergingCreate) proveAfterWait(ctx context.Context, id string, diags *diag.Diagnostics) (uid string) {
	l := c.lookup(ctx, id)
	switch {
	case l.failed() || !l.found:
		detail := fmt.Sprintf("Reading %q after its create's wait found nothing to prove it's the object this apply made", id)
		if l.failed() {
			detail = fmt.Sprintf("Reading %q after its create's wait failed: %s", id, lookupErrorText(l))
		}
		diags.AddError(fmt.Sprintf("Could not confirm the new %s's identity", c.kind), redactDiagnosticText(detail+
			". Nothing from the read was recorded. Run `terraform plan` to refresh state before applying again."))
		return ""
	case c.proof(id, l) == "":
		c.addNotOurs(diags, id, l, "answered 504 naming it as created", createAnswer{})
		return ""
	case refuseAdoptionWithoutUID(diags, c.kind, l.uid):
		return ""
	}
	return l.uid
}

// addUnseen reports a wait that ended before any read proved the object.
func (c convergingCreate) addUnseen(diags *diag.Diagnostics, waitErr error) {
	addAdvisedError(diags, "Could not confirm the "+c.kind+" create", "No state row was recorded. Look for "+c.at(c.key.id)+" before retrying, to see whether the create landed. "+
		c.adoptAdvice(""), waitErr)
}

// adoptAdvice also gives the ID when no configuration has it.
func (c convergingCreate) adoptAdvice(uid string) string {
	if c.key.madeUp {
		return fmt.Sprintf("If it's there, set `id` to %q and %s", c.key.id, takeOverAdvice(uid))
	}
	return adoptAdvice(c.kind, uid, c.key.durableToken)
}

func (c convergingCreate) namedOnTimeout(a createAnswer) string {
	if c.timeoutID == nil || statusOf(a.resp) != http.StatusGatewayTimeout {
		return ""
	}
	return c.timeoutID(a.resp, a.body)
}

func (c convergingCreate) addNamedAnother(diags *diag.Diagnostics, status int, named, uid string) {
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
			"Check which of the two exists. If %q is the one this configuration describes, set `id` to %q and %s\n\nThe platform named %s.",
			c.kind, c.key.id, status, named, named, named, takeOverAdvice(uid), c.at(named))),
	)
}

func (s *createSubmission) claim(l createLookup, why string, a createAnswer) (createOutcome, createdAs, diag.Diagnostics) {
	c := s.c
	id := c.key.id
	diags := &s.diags
	proof := c.proof(id, l)
	if proof == "" {
		c.addNotOurs(diags, id, l, why, a)
		return createFailed, createdAs{}, *diags
	}
	if refuseAdoptionWithoutUID(diags, c.kind, l.uid) {
		return createFailed, createdAs{}, *diags
	}
	diags.AddWarning(
		"The "+c.kind+recoveredCreateWarning,
		fmt.Sprintf("The create for %s %q %s. Reading it back found it, and %s, so this apply "+
			"carries on with it rather than creating another.", c.kind, id, why, proof),
	)
	return createDone, createdAs{id: id, uid: l.uid, claimed: c.madeEarlier(l)}, *diags
}

const recoveredCreateWarning = " was created, though the create did not say so"

func (c convergingCreate) proof(id string, l createLookup) string {
	proof, _ := c.provenance(id, l)
	return proof
}

func (c convergingCreate) provenance(id string, l createLookup) (proof, cannot string) {
	return c.key.provenance(c.kind, id, l)
}

// provenance returns either evidence that the create may adopt the object or a
// reason that evidence is missing. The other result is empty.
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
		return "", "this configuration sets no `create_token`"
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

// proves returns evidence that the create may adopt the object, or "". Tags
// can't authorize adoption of an object the platform created for its own use.
func (k createKey) proves(id string, l createLookup) string {
	switch {
	case l.owner != "", l.bodyID != nil && *l.bodyID != id:
		return ""
	case k.sdkKey().MatchesProof(sdk.CreateIdentity{ID: id, Token: l.token}):
		return "its create token matches the one this apply sent"
	case k.madeUp && id == k.id && l.token == k.token:
		return "its id is the one this apply made up"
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

func (c convergingCreate) addNotOurs(diags *diag.Diagnostics, id string, l createLookup, why string, a createAnswer) {
	if l.owner != "" {
		diags.AddError(platformOwned(c.kind, l, c.key.id, c.importID(c.key.id)))
		return
	}
	summary := fmt.Sprintf("%s named %q already exists", aKind(c.kind), id)
	var detail string
	if goingAway(l.state) {
		summary, detail = c.stillDeleting(id, why)
	} else {
		_, cannot := c.provenance(id, l)
		detail = fmt.Sprintf("Nothing shows that this configuration created %s: %s.", c.at(id), cannot)
		if why != "" {
			detail = fmt.Sprintf("The create for %s %s. ", c.at(id), why) + detail
		}
		detail += "\n\n" + ownerAdvice(c.kind, c.key, l)
	}
	// Unguided: the platform's next step might bypass the ownership check.
	var apiErr *k0rdent.APIError
	if errors.As(k0rdent.CheckResponse(a.resp, a.body), &apiErr) {
		detail += "\n\n" + apiErrorDetailGuided(apiErr, false)
	}
	diags.AddError(summary, redactDiagnosticText(detail))
}

func (c convergingCreate) stillDeleting(id, why string) (summary, detail string) {
	detail = fmt.Sprintf("The platform reports the existing %s as `deleting`, and its `id` stays taken until that finishes. "+
		"Nothing is recorded in state. Apply again once it's gone, or choose another `id`.", c.kind)
	if why != "" {
		detail = fmt.Sprintf("The create for %s %q %s. ", c.kind, id, why) + detail
	}
	return fmt.Sprintf("The %s %q is still being deleted", c.kind, id), detail
}

// addStillDeleting reports a wait for the name that ended before it was free.
func (c convergingCreate) addStillDeleting(diags *diag.Diagnostics, id string, err error) {
	if !stillRunning(err) {
		addWaitError(diags, fmt.Sprintf("The %s did not finish deleting before create", c.kind), err)
		return
	}
	summary, advice := c.stillDeleting(id, "")
	addAdvisedError(diags, summary, advice, err)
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

func (c convergingCreate) addUnconfirmed(diags *diag.Diagnostics, unanswered, sendErr error, l *createLookup) {
	detail := fmt.Sprintf("The create for %s %q got no answer: %s", c.kind, c.key.id, cmp.Or(unanswered, sendErr))
	second := secondCreateOf(unanswered, sendErr)
	if second != secondNotTried {
		detail += "\n\n" + second.said(sendErr)
	}
	switch {
	case l == nil:
	case l.absent():
		detail += "\n\n" + c.unseenDetail(second)
	default:
		detail += fmt.Sprintf("\n\nReading %q back to see whether it landed failed too: %s",
			c.key.id, lookupErrorText(*l))
	}
	if advice := unansweredMintAdvice(sendErr); advice != "" {
		detail += "\n\n" + advice
	}
	if c.key.durableToken {
		detail += "\n\nNothing is recorded. Plan again with the same `id`, `region`, `project`, and `create_token`. The provider can recover the " + c.kind + " only if identity and claim checks pass."
	} else if c.key.madeUp {
		detail += fmt.Sprintf("\n\nNothing is recorded in state, and the next apply makes up another name. Look for %s. %s", c.at(c.key.id), c.adoptAdvice(""))
	} else {
		detail += fmt.Sprintf("\n\nNothing is recorded in state, because %q was set in configuration "+
			"and may name a %s this state does not manage. The next plan reads it, and gives the `adopt_uid` line if it's there.", c.key.id, c.kind)
	}
	diags.AddError(fmt.Sprintf("Could not confirm the %s was created", c.kind), redactDiagnosticText(detail))
}

// unseenDetail says what was done about a create that wasn't found.
func (c convergingCreate) unseenDetail(second secondCreate) string {
	switch second {
	case secondNotSent:
		return fmt.Sprintf("Reading %q back found nothing. The platform may still have accepted the first create.", c.key.id)
	case secondRefused:
		return fmt.Sprintf("Reading %q back found nothing, before and after it was sent again. The platform may still have accepted the first one.", c.key.id)
	case secondUnclear:
		return fmt.Sprintf("Reading %q back found nothing, before and after it was sent again. The platform may still have accepted one of them.", c.key.id)
	}
	return fmt.Sprintf("Reading %q back found nothing. The platform may still have accepted the create, so the provider didn't send it again.", c.key.id)
}

// matchesClaimedCreate checks an object being taken over. A kind without tags
// has only its derived ID to show.
func matchesClaimedCreate(key createKey, made createdAs, id, uid, remoteToken string) bool {
	if id != made.id || uid == "" || uid != made.uid {
		return false
	}
	return key.adopts(uid, remoteToken) || key.durableToken &&
		(key.provesDerivedID(id, remoteToken) || key.sdkKey().Owns(sdk.CreateIdentity{ID: id, UID: uid, Token: remoteToken}))
}

// madeEarlier reports whether an earlier run can have made the object that a
// read found. Only this run knows the token it made up itself.
func (c convergingCreate) madeEarlier(l createLookup) bool {
	return !c.key.madeUp && (c.key.durableToken || c.key.token == "") || l.token != c.key.token
}

// unnamedReadAdvice covers a read response that omits the requested ID. Even
// `adopt_uid` can't establish which object the response describes.
const unnamedReadAdvice = "Nothing can take it over while its read doesn't name this ID. Plan again. If the read stays " +
	"like that, report it to whoever runs the landscape, or choose another `id`."

// movedAdvice covers a plan that also gives the object up at another address,
// as a rename without a `moved` block or a shifted list does. Each provider alias
// runs as its own process, so the plan of the create can't see the delete. That
// plan is also the last one that can warn of a second address under another
// alias: the later delete sees only its own row.
//
// Terraform ignores a `moved` block if the new address already has an entry in
// the state. occupied says that it has a row for another object, and only then
// the text gives the command that edits the state. Every other takeover prints
// this too, also in a pipeline that nobody watches, and must not ask for that. A
// stopped apply can leave an entry without an object. Terraform doesn't tell the
// provider about that one, so the guide has those steps.
func movedAdvice(kind string, occupied bool) string {
	own := "Give this resource its own `id`, its own `create_token` if it sets one, and no `adopt_uid`"
	if kind == webhookSubscriptionKind {
		own = "Remove `adopt_uid` here, so that this resource creates its own"
	}
	return movedAdviceOr(kind, occupied, own)
}

// ownClusterAdvice is for `adopt_only`, which never creates a cluster.
const ownClusterAdvice = "Remove this resource if it's new, or give it back the `id` that it had. " +
	"For a cluster of its own, it needs another `id` and no `adopt_only`"

// movedAdviceOr is movedAdvice with own as the way out if another address keeps
// the object.
func movedAdviceOr(kind string, occupied bool, own string) string {
	return elsewhereAdvice(kind, occupied) + fmt.Sprintf("\n\nIf another address keeps the %s, don't apply this plan either. "+
		"Removing one of them later can delete it without another warning. %s.", kind, own)
}

// elsewhereAdvice is for a plan that also gives the object up at another address.
func elsewhereAdvice(kind string, occupied bool) string {
	what := fmt.Sprintf("If this plan also destroys or replaces the %s at another address, also under another provider alias, don't apply it. "+
		"The apply can delete the %[1]s. ", kind)
	if occupied {
		return what + "Take that address out of the state, and plan again:\n\n" + shellCommands("    terraform state rm '<old address>'")
	}
	return what + fmt.Sprintf("Add a `moved` block from that address to this one, and plan again. "+
		"The section \"Two addresses for one object\" of the guide \"Known limitations\" has the steps that keep the %s "+
		"if the next plan still destroys or replaces it.", kind)
}

// notOursAdvice gives a plan's recovery steps when an object has the requested
// name but the configuration can't establish ownership.
func notOursAdvice(kind string, key createKey, l createLookup) string {
	advice := ownerAdvice(kind, key, l)
	if advice == unnamedReadAdvice {
		return advice
	}
	if key.adoptOnly {
		return advice + "\n\n" + movedAdviceOr(kind, key.from.needsStateRM(l.uid), ownClusterAdvice)
	}
	return advice + "\n\n" + elsewhereAdvice(kind, key.from.needsStateRM(l.uid))
}

// ownerAdvice is notOursAdvice for an apply, which is past the approval.
func ownerAdvice(kind string, key createKey, l createLookup) string {
	if l.bodyID != nil && *l.bodyID != key.id {
		return unnamedReadAdvice
	}
	if key.contradicts(l.token) {
		return otherTokenAdvice(key.id, l.uid, l.token) + " If another configuration or workspace manages it, choose another `id` for this one."
	}
	advice := adoptAdvice(kind, l.uid, key.durableToken)
	if key.adoptUID != "" && l.uid != "" {
		return fmt.Sprintf("`adopt_uid` names another %s, with UID %q. This one has UID %q. ", kind, key.adoptUID, l.uid) + advice
	}
	return advice
}

// takeOverAdvice ends a sentence about an object that `adopt_uid` can take over.
func takeOverAdvice(uid string) string {
	if uid == "" {
		return "take it over with `adopt_uid` set to its UID in the resource, and apply again."
	}
	return "take it over with this line in the resource, and apply again:\n\n" + adoptLine(uid)
}

// otherTokenAdvice explains a create token mismatch. If the UID is known and
// the live token looks like one the provider made up, the diagnostic also
// explains how to use `adopt_uid`, since nobody has seen that token.
func otherTokenAdvice(id, uid, token string) string {
	maker := madeUpTokenBy(token)
	if uid == "" || maker == "" {
		return "Set `create_token` back to the token this object was made with, if this configuration made it. " +
			"`adopt_uid` doesn't help while the tokens differ."
	}
	return fmt.Sprintf("%s a create token like the one it carries when `create_token` wasn't set. "+
		"If this configuration made it that way, and no other configuration or workspace manages it, "+
		"remove `create_token`, put these lines in the resource, and apply again:\n\n    id        = %q\n%s\n\n"+
		"If this configuration did set that token, set `create_token` back to it.", maker, id, adoptLine(uid))
}

// madeUpTokenBy says who made up a token of this form. It returns "" for a
// token that a configuration set.
func madeUpTokenBy(token string) string {
	if legacyToken.MatchString(token) {
		return "Version 0.1.0 made up"
	}
	if currentGeneratedToken(token) {
		return "The provider made up"
	}
	return ""
}

func currentGeneratedToken(token string) bool {
	generated, found := strings.CutPrefix(token, randomTokenPrefix)
	return found && legacyToken.MatchString(generated)
}

// adoptAdvice says how to take over an object whose UID may be unknown. If the
// UID is known, its token was read too, and no other `create_token` matches it.
func adoptAdvice(kind, uid string, durableToken bool) string {
	if uid != "" {
		return "If nothing else manages it, put this line in the resource, and apply again. Otherwise choose another `id`.\n\n" + adoptLine(uid)
	}
	advice := "If nothing else manages it, set `adopt_uid` to its UID in the resource, and apply again. Otherwise choose another `id`."
	if durableToken {
		return fmt.Sprintf("If an interrupted run created this %s, pass the `create_token` that it used, with the same `id`, `region`, and `project`. ", kind) + advice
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
			"If this state holds it, as it does for "+shellCommands("terraform apply -replace='<address>'")+", apply without `-replace`. If it "+
			"doesn't, you can only track it: import it with %s. Otherwise choose another `id`.",
			aKindMidSentence(kind), id, l.ownedBy, l.owner, shellCommands("terraform import '<address>' "+importID)))
}
