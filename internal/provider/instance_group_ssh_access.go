package provider

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// An instance group's `sshAccess`: the Linux users written into every host's
// cloud-init at provisioning time, each with the public keys allowed to log
// in as that user.
//
// A group created without it can fail with INVALID_CONFIGURATION. The contract
// calls the field optional, so the provider does too, and
// missingSSHAccessAdvice names the likely cause beside the platform's answer.
//
// The platform returns entries sorted by username, each user's keys in the
// order they were sent.
// So the entries are a set, and the keys inside one are a list.

var sshUsernamePattern = regexp.MustCompile(k0rdent.SshUserUsernamePattern)

// sshKeyPattern is one line with no whitespace at either end. The platform
// trims each key when it stores it and again when it reads it back
// (on a k0rdent API build from main), so a key sent
// with the trailing newline that `file()` keeps from a .pub file reads back
// different. The create would fail as an inconsistent result after the hosts
// were provisioned, and the next plan would replace the group. Refusing it at
// plan time costs a `trimspace()`.
var sshKeyPattern = regexp.MustCompile(`^\S(.*\S)?$`)

// Descriptions shared by the resource and the data source. The pattern and
// the bounds are the client's, the ones the validators check.
var (
	sshUsernameDescription = "Linux username to provision on every host. Must match " +
		"`" + k0rdent.SshUserUsernamePattern + "`."
	sshPublicKeysDescription = fmt.Sprintf("Public keys, each one `authorized_keys` line, allowed to log in as this "+
		"user. From %d to %d. The platform accepts `ssh-ed25519`, `ecdsa-sha2-nistp256/384/521`, "+
		"`ssh-rsa` of at least 2048 bits, and the `sk-` security-key variants. Kept in the order written. "+
		"A key must not start or end with whitespace, since the platform trims it: read one from a file "+
		"with `trimspace(file(...))`, because `file()` keeps the trailing newline.",
		k0rdent.SshUserSshPublicKeysMinItems, k0rdent.SshUserSshPublicKeysMaxItems)
)

const (
	sshCredentialsDescription = "References to the `ssh_public_key` credentials holding this user's keys, as " +
		"the platform reports them. Keys given as text are registered as credentials when the cluster or " +
		"group is created, and read back here. Give references instead of keys to use credentials that " +
		"already exist; an import fills them in."
	sshSudoDescription        = "A sudo fragment granting this user privileges, such as `ALL=(ALL) NOPASSWD:ALL`."
	sshDisplayNameDescription = "Human-friendly name for this entry."
)

// missingSSHAccessAdvice names the likely cause when a group created with no
// `ssh_access` users, left out or `[]`, settles `failed` with reason
// INVALID_CONFIGURATION, since the platform's answer doesn't name it. last is
// the final body the wait read, and the reason is taken from it, not from any
// message.
// Any other failure, or a group that had users, gets no advice.
func missingSSHAccessAdvice(access types.Set, last *k0rdent.InstanceGroup) string {
	if last == nil || last.State == nil || *last.State != k0rdent.InstanceGroupStateFailed ||
		last.StateReason == nil || *last.StateReason != k0rdent.StateReasonINVALIDCONFIGURATION {
		return ""
	}
	if access.IsUnknown() || (!access.IsNull() && len(access.Elements()) > 0) {
		return ""
	}
	return "This group has no `ssh_access`, a common cause of this failure. Add a user and key, " +
		"then apply again, which replaces the group."
}

// sshAccessRequiresReplace makes every change to `ssh_access` a replacement
// but two, which record the change in place and send nothing. One is a
// configuration with no users, planned against a group whose last read held
// users the platform had released (teardown_read.go): the platform and the
// configuration agree there are none. The other is keys written for users an
// import read with none, or keys moved to or from `ssh_public_keys_wo`: see
// keysOnlyMoved.
func sshAccessRequiresReplace(ctx context.Context, req planmodifier.SetRequest, resp *setplanmodifier.RequiresReplaceIfFuncResponse) {
	if keysOnlyMoved(ctx, req, &resp.Diagnostics) {
		return
	}
	none := req.ConfigValue.IsNull() || (!req.ConfigValue.IsUnknown() && len(req.ConfigValue.Elements()) == 0)
	resp.RequiresReplace = !none || !wasReleased(ctx, req.Private)
}

// keysUnknown reports whether a user's keys aren't all known at plan: the
// list, or any key in it, such as a key another resource makes in the same
// apply. Either way there's nothing to compare yet.
func keysUnknown(keys types.List) bool {
	if keys.IsUnknown() {
		return true
	}
	for _, k := range keys.Elements() {
		if k.IsUnknown() {
			return true
		}
	}
	return false
}

// keysOnlyMoved reports whether only where the keys are written changed: keys
// written over none after an import, moved between `ssh_public_keys` and
// `ssh_public_keys_wo`, or left out. Keys are compared by fingerprint, and
// ones with nothing to compare against are recorded with a warning.
func keysOnlyMoved(ctx context.Context, req planmodifier.SetRequest, diags *diag.Diagnostics) bool {
	writeOnly, unknown, d := configuredWriteOnlyKeys(ctx, req.Config)
	if d.HasError() || unknown {
		return false
	}
	return keysMoved(ctx, req.StateValue, req.PlanValue, writeOnly, loadFingerprints(ctx, req.Private), diags)
}

// keysMoved is keysOnlyMoved given the write-only keys configured and the
// fingerprints of the keys the nodes were made with. Keys with none to check
// against are recorded in place here, and so are the references of a user
// with none, which only planUncheckedKeys plans unknown: the update it plans
// stops at the apply, so nothing is ever recorded unchecked, and it's no
// replacement.
func keysMoved(ctx context.Context, state, plan types.Set, writeOnly, madeWith map[string][]string, diags *diag.Diagnostics) bool {
	if state.IsNull() || state.IsUnknown() || plan.IsNull() || plan.IsUnknown() || state.Equal(plan) {
		return false
	}
	var held, planned []sshUserModel
	if state.ElementsAs(ctx, &held, false).HasError() || plan.ElementsAs(ctx, &planned, false).HasError() ||
		len(held) != len(planned) {
		return false
	}
	byName := make(map[string]sshUserModel, len(held))
	for _, u := range held {
		byName[u.Username.ValueString()] = u
	}
	for _, p := range planned {
		name := p.Username.ValueString()
		h, ok := byName[name]
		_, checked := madeWith[name]
		blocked := !checked && p.Credentials.IsUnknown()
		if !ok || !h.Sudo.Equal(p.Sudo) || !h.DisplayName.Equal(p.DisplayName) ||
			(!blocked && (p.Credentials.IsUnknown() || !h.Credentials.Equal(p.Credentials))) {
			return false
		}
		// Each held user once, so a username written twice can't stand in
		// for a user the plan drops.
		delete(byName, name)
		if h.SSHPublicKeys.Equal(p.SSHPublicKeys) {
			continue
		}
		// What the nodes were made with: the fingerprints held from the create
		// or the import, or the keys state holds. With neither, nothing can be
		// compared, and planUncheckedKeys plans the update the apply stops,
		// whether the configured key is known yet or not.
		have, known := madeWith[name]
		if !known && !keysUnknown(h.SSHPublicKeys) && len(h.SSHPublicKeys.Elements()) > 0 {
			var keys []string
			diags.Append(h.SSHPublicKeys.ElementsAs(ctx, &keys, false)...)
			have, known = fingerprintList(keys), true
		}
		if keysUnknown(p.SSHPublicKeys) || keysUnknown(h.SSHPublicKeys) {
			if !known {
				continue
			}
			return false // not known until the apply, so it can't be the key held
		}
		want, ok := writeOnly[name]
		if ok && want == nil {
			return false // not known until the apply
		}
		if !ok {
			diags.Append(p.SSHPublicKeys.ElementsAs(ctx, &want, false)...)
		}
		if len(want) > 0 && known && !sameFingerprints(fingerprintList(want), have) {
			return false
		}
	}
	return true
}

// sshAccessRequest turns the configured set into the create body's list. Nil
// when the configuration has none, so the field is left out of the request.
func sshAccessRequest(ctx context.Context, v types.Set, writeOnly map[string][]string) (*[]k0rdent.SshUser, diag.Diagnostics) {
	var diags diag.Diagnostics
	if v.IsNull() || v.IsUnknown() {
		return nil, diags
	}
	var users []sshUserModel
	diags.Append(v.ElementsAs(ctx, &users, false)...)
	if diags.HasError() {
		return nil, diags
	}
	out := make([]k0rdent.SshUser, 0, len(users))
	for _, u := range users {
		user := k0rdent.SshUser{
			Username:    u.Username.ValueString(),
			Sudo:        optionalString(u.Sudo),
			DisplayName: optionalString(u.DisplayName),
		}
		switch keys, ok := writeOnly[u.Username.ValueString()]; {
		case ok:
			user.SshPublicKeys = &keys
		case !u.SSHPublicKeys.IsNull() && !u.SSHPublicKeys.IsUnknown():
			keys := []string{}
			diags.Append(u.SSHPublicKeys.ElementsAs(ctx, &keys, false)...)
			user.SshPublicKeys = &keys
		case !u.Credentials.IsNull() && !u.Credentials.IsUnknown():
			refs := []string{}
			diags.Append(u.Credentials.ElementsAs(ctx, &refs, false)...)
			user.SshPublicKeyCredentials = &refs
		}
		out = append(out, user)
	}
	return &out, diags
}

// sshAccessValue maps the platform's echo to a set. An absent or empty echo
// is null.
func sshAccessValue(ctx context.Context, echo *[]k0rdent.SshUser) (types.Set, diag.Diagnostics) {
	return sshAccessValueOver(ctx, echo, nil)
}

// sshAccessValueOver is sshAccessValue with each user's prior keys, by
// username, for a user echoed without keys. A user always has at least one
// key, so an echo with none says nothing about them: an API that registers
// the keys as SSH key credentials answers with references to those instead
// (the k0rdent API v1.3.0-rc.1 on clusters). Taking that as "no keys" would plan a
// replacement on every refresh.
func sshAccessValueOver(ctx context.Context, echo *[]k0rdent.SshUser, priorKeys map[string]types.List) (types.Set, diag.Diagnostics) {
	var diags diag.Diagnostics
	if echo == nil || len(*echo) == 0 {
		return types.SetNull(sshUserObjectType()), diags
	}
	users := make([]sshUserModel, 0, len(*echo))
	for _, u := range *echo {
		echoed := []string{}
		if u.SshPublicKeys != nil {
			echoed = *u.SshPublicKeys
		}
		keys, d := types.ListValueFrom(ctx, types.StringType, echoed)
		diags.Append(d...)
		if len(echoed) == 0 {
			keys = types.ListNull(types.StringType)
		}
		if prior, ok := priorKeys[u.Username]; ok && len(echoed) == 0 {
			keys = prior
		}
		refs := types.ListNull(types.StringType)
		if u.SshPublicKeyCredentials != nil && len(*u.SshPublicKeyCredentials) > 0 {
			refs, d = types.ListValueFrom(ctx, types.StringType, *u.SshPublicKeyCredentials)
			diags.Append(d...)
		}
		users = append(users, sshUserModel{
			Username:      types.StringValue(u.Username),
			SSHPublicKeys: keys,
			Credentials:   refs,
			Sudo:          stringOrNull(u.Sudo),
			DisplayName:   stringOrNull(u.DisplayName),
		})
	}
	set, d := types.SetValueFrom(ctx, sshUserObjectType(), users)
	diags.Append(d...)
	return set, diags
}

// sshAccessState is the resource's reading of the echo against what state
// held before.
//
//   - An echo with entries is the value. A set compares without order, so the
//     platform sorting the entries is no change.
//   - No echo at all, with a known value in state, keeps that value. An API
//     that does not echo the field says nothing about it, and treating that as
//     "removed" would plan a replacement of every group on each refresh.
//   - An empty echo, or none, with nothing in state, is null. An empty echo
//     keeps a state that was itself an empty set, so `ssh_access = []` plans
//     clean.
//   - A user echoed without keys keeps the keys state held for that username.
func sshAccessState(ctx context.Context, echo *[]k0rdent.SshUser, prior types.Set) (types.Set, diag.Diagnostics) {
	priorKnown := !prior.IsNull() && !prior.IsUnknown()
	switch {
	case echo == nil && priorKnown:
		return prior, nil
	case echo != nil && len(*echo) == 0 && priorKnown && len(prior.Elements()) == 0:
		return prior, nil
	}
	var priorKeys map[string]types.List
	if priorKnown {
		var users []sshUserModel
		if d := prior.ElementsAs(ctx, &users, false); !d.HasError() {
			priorKeys = make(map[string]types.List, len(users))
			for _, u := range users {
				if !u.SSHPublicKeys.IsNull() && !u.SSHPublicKeys.IsUnknown() {
					priorKeys[u.Username.ValueString()] = u.SSHPublicKeys
				}
			}
		}
	}
	return sshAccessValueOver(ctx, echo, priorKeys)
}

// sshUserNestedObject is one `ssh_access` entry, the same on an instance
// group and a cluster: a Linux user and the public keys allowed to log in as it.
func sshUserNestedObject() schema.NestedAttributeObject {
	return schema.NestedAttributeObject{
		Attributes: map[string]schema.Attribute{
			nameUsername: schema.StringAttribute{
				Required:            true,
				MarkdownDescription: sshUsernameDescription,
				Validators: []validator.String{stringvalidator.RegexMatches(sshUsernamePattern,
					"must start with a lowercase letter or an underscore, then up to 31 lowercase "+
						"letters, digits, underscores or hyphens")},
			},
			nameSSHPublicKeys: schema.ListAttribute{
				Optional:            true,
				Computed:            true,
				ElementType:         types.StringType,
				MarkdownDescription: sshPublicKeysDescription,
				Validators: []validator.List{
					describedList{listvalidator.SizeBetween(k0rdent.SshUserSshPublicKeysMinItems, k0rdent.SshUserSshPublicKeysMaxItems),
						fmt.Sprintf("must hold from %d to %d keys",
							k0rdent.SshUserSshPublicKeysMinItems, k0rdent.SshUserSshPublicKeysMaxItems)},
					describedList{listvalidator.ValueStringsAre(
						stringvalidator.RegexMatches(sshKeyPattern,
							"must be one line with no whitespace at either end, so read a key from a file "+
								"with trimspace(file(...))"),
						stringvalidator.LengthAtMost(k0rdent.SshUserSshPublicKeysItemMaxLength),
					), fmt.Sprintf("each key must be one line with no whitespace at either end, and at "+
						"most %d characters long. Read one from a file with `trimspace(file(...))`",
						k0rdent.SshUserSshPublicKeysItemMaxLength)},
				},
			},
			nameSSHPublicKeyRefs: schema.ListAttribute{
				Optional:            true,
				Computed:            true,
				ElementType:         types.StringType,
				MarkdownDescription: sshCredentialsDescription,
				Validators: []validator.List{
					describedList{listvalidator.SizeBetween(k0rdent.SshUserSshPublicKeyCredentialsMinItems, k0rdent.SshUserSshPublicKeyCredentialsMaxItems),
						fmt.Sprintf("must hold from %d to %d references",
							k0rdent.SshUserSshPublicKeyCredentialsMinItems, k0rdent.SshUserSshPublicKeyCredentialsMaxItems)},
					describedList{listvalidator.ValueStringsAre(stringvalidator.RegexMatches(
						regexp.MustCompile(k0rdent.SshUserSshPublicKeyCredentialsItemPattern),
						"must be the self-link of an ssh_public_key credential, as an import reads it")),
						"each reference must be the self-link of an `ssh_public_key` credential in this " +
							"project, as an import reads it"},
				},
			},
			"sudo": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: sshSudoDescription,
				Validators:          []validator.String{stringvalidator.LengthAtMost(k0rdent.SshUserSudoMaxLength)},
			},
			nameDisplayName: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: sshDisplayNameDescription,
				Validators:          []validator.String{stringvalidator.LengthAtMost(k0rdent.SshUserDisplayNameMaxLength)},
			},
		},
	}
}

// sshFingerprint is a key's SHA-256 fingerprint as `ssh-keygen -l` prints it,
// or "" for a line that isn't a key.
func sshFingerprint(line string) string {
	f := strings.Fields(line)
	if len(f) < 2 {
		return ""
	}
	blob, err := base64.StdEncoding.DecodeString(f[1])
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(blob)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// sshKeyFingerprintsKey holds, by username, the fingerprints of the keys the
// nodes were made with.
var sshKeyFingerprintsKey = privateKey[map[string][]string]{"ssh_key_fingerprints", "the SSH key fingerprints"}

func fingerprintsOf(keys map[string][]string) map[string][]string {
	out := make(map[string][]string, len(keys))
	for user, ks := range keys {
		if ks != nil {
			out[user] = fingerprintList(ks)
		}
	}
	return out
}

func fingerprintList(keys []string) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = sshFingerprint(k)
	}
	return out
}

func saveFingerprints(ctx context.Context, private privateWriter, fps map[string][]string) diag.Diagnostics {
	return sshKeyFingerprintsKey.set(ctx, private, fps)
}

func loadFingerprints(ctx context.Context, private privateState) map[string][]string {
	fps, _ := sshKeyFingerprintsKey.get(ctx, private)
	return fps
}

// writeOnlyKeys reads `ssh_public_keys_wo`. A user whose keys aren't known yet
// maps to nil, and unknown says the whole map isn't.
func writeOnlyKeys(ctx context.Context, v types.Map) (keys map[string][]string, unknown bool, diags diag.Diagnostics) {
	if v.IsNull() || v.IsUnknown() {
		return nil, v.IsUnknown(), nil
	}
	keys = map[string][]string{}
	for user, e := range v.Elements() {
		list, ok := e.(types.List)
		switch {
		case !ok || list.IsNull():
		case list.IsUnknown() || slices.ContainsFunc(list.Elements(), attr.Value.IsUnknown):
			keys[user] = nil
		default:
			ks := []string{}
			diags.Append(list.ElementsAs(ctx, &ks, false)...)
			keys[user] = ks
		}
	}
	return keys, false, diags
}

// sshAccessWithoutUnknownCredentials makes any reference list still unknown
// after an apply null, for a landscape that doesn't report them.
func sshAccessWithoutUnknownCredentials(ctx context.Context, v types.Set, diags *diag.Diagnostics) types.Set {
	if v.IsNull() || v.IsUnknown() {
		return v
	}
	var users []sshUserModel
	diags.Append(v.ElementsAs(ctx, &users, false)...)
	for i := range users {
		if users[i].Credentials.IsUnknown() {
			users[i].Credentials = types.ListNull(types.StringType)
		}
	}
	out, d := types.SetValueFrom(ctx, sshUserObjectType(), users)
	diags.Append(d...)
	return out
}

// configuredWriteOnlyKeys is writeOnlyKeys from a configuration, if there is one.
func configuredWriteOnlyKeys(ctx context.Context, config tfsdk.Config) (map[string][]string, bool, diag.Diagnostics) {
	if config.Raw.IsNull() || !config.Raw.IsKnown() {
		return nil, false, nil
	}
	var v types.Map
	if diags := config.GetAttribute(ctx, path.Root(nameSSHPublicKeysWO), &v); diags.HasError() {
		return nil, false, diags
	}
	return writeOnlyKeys(ctx, v)
}

// refsByUsername keeps each user's keys and references from state, by
// username, where the configuration leaves them out. So moving keys to
// `ssh_public_keys_wo` plans no change. UseStateForUnknown matches set
// elements by position, which swaps them. On a create there's nothing to keep.
type refsByUsername struct{ described }

var keepRefsByUsername = refsByUsername{"keys and references kept from state, by username"}

func (refsByUsername) PlanModifySet(ctx context.Context, req planmodifier.SetRequest, resp *planmodifier.SetResponse) {
	plan, state := resp.PlanValue, req.StateValue
	if plan.IsNull() || plan.IsUnknown() || state.IsUnknown() {
		return
	}
	var planned, held []sshUserModel
	if plan.ElementsAs(ctx, &planned, false).HasError() ||
		(!state.IsNull() && state.ElementsAs(ctx, &held, false).HasError()) {
		return
	}
	byName := make(map[string]sshUserModel, len(held))
	for _, u := range held {
		byName[u.Username.ValueString()] = u
	}
	// Only what the configuration leaves out: a value configured but unknown
	// at plan stays unknown.
	var configured []sshUserModel
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() ||
		req.ConfigValue.ElementsAs(ctx, &configured, false).HasError() {
		return
	}
	leftOut := make(map[string]sshUserModel, len(configured))
	for _, u := range configured {
		if !u.Username.IsUnknown() {
			leftOut[u.Username.ValueString()] = u
		}
	}
	for i, u := range planned {
		if u.Username.IsUnknown() {
			continue
		}
		name := u.Username.ValueString()
		h, ok := byName[name]
		c, inConfig := leftOut[name]
		if !inConfig {
			continue
		}
		if u.Credentials.IsUnknown() && c.Credentials.IsNull() && ok {
			planned[i].Credentials = h.Credentials
		}
		if u.SSHPublicKeys.IsUnknown() && c.SSHPublicKeys.IsNull() {
			planned[i].SSHPublicKeys = types.ListNull(types.StringType)
			if ok {
				planned[i].SSHPublicKeys = h.SSHPublicKeys
			}
		}
	}
	out, d := types.SetValueFrom(ctx, sshUserObjectType(), planned)
	resp.Diagnostics.Append(d...)
	if !d.HasError() {
		resp.PlanValue = out
	}
}

// holdKeysInState holds fingerprints of keys state has as text, for users with
// none held, so a later move to `ssh_public_keys_wo` can still be checked.
func holdKeysInState(ctx context.Context, private interface {
	privateState
	privateWriter
}, access types.Set) diag.Diagnostics {
	if absent(private) ||
		access.IsNull() || access.IsUnknown() {
		return nil
	}
	held := loadFingerprints(ctx, private)
	if held == nil {
		held = map[string][]string{}
	}
	var users []sshUserModel
	if access.ElementsAs(ctx, &users, false).HasError() {
		return nil
	}
	added := false
	for _, u := range users {
		name := u.Username.ValueString()
		var keys []string
		if _, ok := held[name]; ok || u.SSHPublicKeys.IsUnknown() || u.SSHPublicKeys.ElementsAs(ctx, &keys, false).HasError() || len(keys) == 0 {
			continue
		}
		held[name] = fingerprintList(keys)
		added = true
	}
	if !added {
		return nil
	}
	return saveFingerprints(ctx, private, held)
}

// sshPublicKeysWOAttribute is the users' keys by username, sent on the create
// and never stored, so an import plans no change for them.
func sshPublicKeysWOAttribute() schema.MapAttribute {
	return schema.MapAttribute{
		Optional:    true,
		WriteOnly:   true,
		ElementType: types.ListType{ElemType: types.StringType},
		MarkdownDescription: "Public keys for the users in `ssh_access`, by username, sent on the create " +
			"and never stored. Requires Terraform 1.11 or OpenTofu 1.11 or later. Use it in place of a " +
			"user's `ssh_public_keys` so that an import with the same configuration plans no changes: " +
			"the platform reports only references to the keys, which state holds as " +
			"`ssh_public_key_refs`. A changed key is found by its fingerprint and planned as a change " +
			"to `ssh_access`. After a create the provider checks against the " +
			"keys it sent. After an import it reads each key's fingerprint from the platform, which needs " +
			"`credentials.metadata.read` bound in the project. " +
			"Without it, the plan warns and the apply stops: it never plans no change " +
			"over keys it can't check.",
	}
}

// sentKeys is the keys a create body carried, by username.
func sentKeys(users *[]k0rdent.SshUser) map[string][]string {
	out := map[string][]string{}
	if users == nil {
		return out
	}
	for _, u := range *users {
		if u.SshPublicKeys != nil {
			out[u.Username] = *u.SshPublicKeys
		}
	}
	return out
}

// replaceOnChangedKeys replaces the resource when a configured key differs, by
// fingerprint, from the keys the nodes were made with, in either layout. The
// changed users' references are planned unknown, since Terraform drops a
// replacement whose path planned no change.
func replaceOnChangedKeys(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var configured types.Map
	if req.Config.GetAttribute(ctx, path.Root(nameSSHPublicKeysWO), &configured).HasError() {
		return
	}
	keys, unknown, diags := writeOnlyKeys(ctx, configured)
	if diags.HasError() {
		return
	}
	// The marker is a plan's, for its own apply: none carries over.
	if _, held := sshKeysBlockedKey.get(ctx, req.Private); held {
		resp.Diagnostics.Append(sshKeysBlockedKey.clear(ctx, resp.Private)...)
	}
	held := loadFingerprints(ctx, req.Private)
	text := usersWithConfiguredKeys(ctx, req.Config)
	// Keys state holds as text came from a create, this version's or an
	// earlier one's, and are what the nodes were made with.
	inState := usersWithConfiguredKeys(ctx, req.State)
	// Only users the platform holds keys for, by reference, can be checked;
	// any other is an added user, which replaces.
	referenced := usersWithReferences(ctx, req.State)
	var unchecked []string
	// Keys not known until the apply can't be checked at plan either.
	for user := range referenced {
		if _, ok := held[user]; ok {
			continue
		}
		if ks, set := keys[user]; (set && (ks == nil || len(ks) > 0)) || (unknown && !set) {
			unchecked = append(unchecked, user)
		}
	}
	for user, ks := range text {
		if _, ok := held[user]; !ok && (ks == nil || len(ks) > 0) && len(inState[user]) == 0 && referenced[user] &&
			!slices.Contains(unchecked, user) {
			unchecked = append(unchecked, user)
		}
	}
	if len(unchecked) > 0 {
		planUncheckedKeys(ctx, resp, unchecked, loadUnchecked(ctx, req.Private))
		return
	}
	changed := keysChanged(held, fingerprintsOf(keys))
	// Keys unknown at plan may differ.
	for user := range held {
		if ks, ok := keys[user]; unknown || (ok && ks == nil) {
			changed = append(changed, user)
		}
	}
	// Keys written as text are checked the same way, against the platform's
	// fingerprints where a refresh read them.
	for user, ks := range text {
		if have, ok := held[user]; ok && ks != nil && !sameFingerprints(fingerprintList(ks), have) {
			changed = append(changed, user)
		}
	}
	warnRevokedKeys(&resp.Diagnostics, loadRevoked(ctx, req.Private))
	slices.Sort(changed)
	changed = slices.Compact(changed)
	if len(changed) == 0 {
		return
	}
	var planned types.Set
	var users []sshUserModel
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(nameSSHAccess), &planned)...)
	if resp.Diagnostics.HasError() || planned.IsNull() || planned.IsUnknown() {
		return
	}
	resp.Diagnostics.Append(planned.ElementsAs(ctx, &users, false)...)
	for i := range users {
		if slices.Contains(changed, users[i].Username.ValueString()) {
			users[i].Credentials = types.ListUnknown(types.StringType)
		}
	}
	marked, d := types.SetValueFrom(ctx, sshUserObjectType(), users)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameSSHAccess), marked)...)
	resp.RequiresReplace = append(resp.RequiresReplace, path.Root(nameSSHAccess))
}

// usersWithConfiguredKeys is the keys `ssh_access` sets as text in a
// configuration or a state, by username, nil for keys not known until the
// apply.
func usersWithConfiguredKeys(ctx context.Context, config interface {
	GetAttribute(context.Context, path.Path, any) diag.Diagnostics
}) map[string][]string {
	var access types.Set
	var users []sshUserModel
	if config.GetAttribute(ctx, path.Root(nameSSHAccess), &access).HasError() || access.IsNull() ||
		access.IsUnknown() || access.ElementsAs(ctx, &users, false).HasError() {
		return nil
	}
	out := map[string][]string{}
	for _, u := range users {
		if u.Username.IsUnknown() || u.SSHPublicKeys.IsNull() {
			continue
		}
		var ks []string
		if !keysUnknown(u.SSHPublicKeys) && (u.SSHPublicKeys.ElementsAs(ctx, &ks, false).HasError() || len(ks) == 0) {
			continue
		}
		out[u.Username.ValueString()] = ks
	}
	return out
}

// usersWithReferences is the users state holds key references for.
func usersWithReferences(ctx context.Context, state tfsdk.State) map[string]bool {
	var access types.Set
	var users []sshUserModel
	if state.GetAttribute(ctx, path.Root(nameSSHAccess), &access).HasError() || access.IsNull() ||
		access.IsUnknown() || access.ElementsAs(ctx, &users, false).HasError() {
		return nil
	}
	out := map[string]bool{}
	for _, u := range users {
		if !u.Credentials.IsNull() && !u.Credentials.IsUnknown() && len(u.Credentials.Elements()) > 0 {
			out[u.Username.ValueString()] = true
		}
	}
	return out
}

// keysChanged is the users whose keys differ from the ones held for them. A
// user with none held is replaceOnChangedKeys' error, not a change.
func keysChanged(held, want map[string][]string) []string {
	var changed []string
	for user, fps := range want {
		if have, ok := held[user]; ok && !sameFingerprints(fps, have) {
			changed = append(changed, user)
		}
	}
	slices.Sort(changed)
	return changed
}

// checkConfiguredKeys fails a create's plan on a user with no keys, keys
// written both ways, or write-only keys for a user `ssh_access` lacks. On an
// existing resource they warn, so a plan before a destroy still runs.
func checkConfiguredKeys(ctx context.Context, req resource.ModifyPlanRequest, diags *diag.Diagnostics) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var access types.Set
	var configured types.Map
	if req.Config.GetAttribute(ctx, path.Root(nameSSHAccess), &access).HasError() ||
		req.Config.GetAttribute(ctx, path.Root(nameSSHPublicKeysWO), &configured).HasError() ||
		access.IsUnknown() || configured.IsUnknown() {
		return
	}
	keys, _, d := writeOnlyKeys(ctx, configured)
	var users []sshUserModel
	if d.HasError() || (!access.IsNull() && access.ElementsAs(ctx, &users, false).HasError()) {
		return
	}
	creating := req.State.Raw.IsNull()
	report := diags.AddAttributeWarning
	if creating {
		report = diags.AddAttributeError
	}
	named, allKnown := map[string]bool{}, true
	for _, u := range users {
		if u.Username.IsUnknown() {
			allKnown = false
			continue
		}
		name := u.Username.ValueString()
		if named[name] {
			report(path.Root(nameSSHAccess), "An SSH user is written twice",
				fmt.Sprintf("`ssh_access` names %q more than once. Write each user once.", name))
		}
		named[name] = true
		wo, written := keys[name]
		// Unknown at plan counts as given.
		inline := u.SSHPublicKeys.IsUnknown() || len(u.SSHPublicKeys.Elements()) > 0
		refs := u.Credentials.IsUnknown() || len(u.Credentials.Elements()) > 0
		switch {
		case creating && !inline && !refs && (!written || (wo != nil && len(wo) == 0)):
			report(path.Root(nameSSHAccess), "An SSH user has no keys",
				fmt.Sprintf("`ssh_access` names %q with no keys, and the platform refuses a user without one. "+
					"Write the user's keys in `ssh_public_keys_wo`, as `%s = [...]`, or in the user's "+
					"`ssh_public_keys`, or give `ssh_public_key_refs`.", name, name))
		case inline && written:
			report(path.Root(nameSSHPublicKeysWO), "An SSH user's keys are written twice",
				fmt.Sprintf("%q has keys in both its `ssh_public_keys` and `ssh_public_keys_wo`. A create "+
					"sends only the write-only ones. Keep one of the two.", name))
		case (inline || written) && refs:
			report(path.Root(nameSSHAccess), "An SSH user has both keys and references",
				fmt.Sprintf("%q has keys and `ssh_public_key_refs`. A create sends one or the other, and "+
					"the platform makes new references from keys. Keep the keys, or the references.", name))
		}
	}
	if !allKnown {
		return
	}
	for _, user := range slices.Sorted(maps.Keys(keys)) {
		if !named[user] {
			report(path.Root(nameSSHPublicKeysWO), "Keys for a user `ssh_access` doesn't name",
				fmt.Sprintf("`ssh_public_keys_wo` has keys for %q, but `ssh_access` has no user of that name, so "+
					"the keys would go nowhere. Add the user to `ssh_access`, or correct the name.", user))
		}
	}
}

// planNoUsersWhenLeftOut plans `ssh_access` null on a create that leaves it
// out, which is what the platform reports back.
func planNoUsersWhenLeftOut(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if !req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var configured types.Set
	if req.Config.GetAttribute(ctx, path.Root(nameSSHAccess), &configured).HasError() || !configured.IsNull() {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameSSHAccess), types.SetNull(sshUserObjectType()))...)
}
