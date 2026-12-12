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
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

var sshUsernamePattern = regexp.MustCompile(k0rdent.SshUserUsernamePattern)

// The platform trims stored keys, so a padded key would read back changed.
var sshKeyPattern = regexp.MustCompile(`^\S(.*\S)?$`)

var (
	sshUsernameDescription = "Linux username to provision on every host. Must match " +
		"`" + k0rdent.SshUserUsernamePattern + "`."
	sshPublicKeysDescription = fmt.Sprintf("Public keys, each one `authorized_keys` line, allowed to log in as this user. From %d to %d. "+
		"The platform accepts `ssh-ed25519`, `ecdsa-sha2-nistp256/384/521`, `ssh-rsa` of at least 2048 "+
		"bits, and the `sk-` security-key variants. Kept in the order written. The platform trims "+
		"leading and trailing whitespace from keys. Use `trimspace(file(...))` to read a key from disk. "+
		"`file()` keeps the trailing newline.",
		k0rdent.SshUserSshPublicKeysMinItems, k0rdent.SshUserSshPublicKeysMaxItems)
)

const (
	sshCredentialsDescription = "References to the `ssh_public_key` credentials holding this user's keys, as " +
		"the platform reports them. Keys given as text are registered as credentials when the cluster or " +
		"group is created, and read back here. Give references instead of keys to use credentials that " +
		"already exist. Import fills in the references."
	sshSudoDescription        = "A sudo fragment granting this user privileges, such as `ALL=(ALL) NOPASSWD:ALL`."
	sshDisplayNameDescription = "Human-friendly name for this entry."
)

func missingSSHAccessAdvice(access types.Set, last *instancegroup.Group) string {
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

func sshAccessRequiresReplace(ctx context.Context, req planmodifier.SetRequest, resp *setplanmodifier.RequiresReplaceIfFuncResponse) {
	if keysOnlyMoved(ctx, req, &resp.Diagnostics) {
		return
	}
	none := req.ConfigValue.IsNull() || (!req.ConfigValue.IsUnknown() && len(req.ConfigValue.Elements()) == 0)
	resp.RequiresReplace = !none || !wasReleased(ctx, req.Private)
}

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

func keysOnlyMoved(ctx context.Context, req planmodifier.SetRequest, diags *diag.Diagnostics) bool {
	writeOnly, unknown, d := configuredWriteOnlyKeys(ctx, req.Config)
	if d.HasError() || unknown {
		return false
	}
	return keysMoved(ctx, req.StateValue, req.PlanValue, writeOnly, loadFingerprints(ctx, req.Private), diags)
}

func keysMoved(ctx context.Context, state, plan types.Set, writeOnly, madeWith map[string][]string, diags *diag.Diagnostics) bool {
	if state.IsNull() || state.IsUnknown() || plan.IsNull() || plan.IsUnknown() || state.Equal(plan) {
		return false
	}
	var held, planned []sshUserModel
	if state.ElementsAs(ctx, &held, false).HasError() || plan.ElementsAs(ctx, &planned, false).HasError() ||
		len(held) != len(planned) {
		return false
	}
	byName := sshUsersByName(held)
	for _, p := range planned {
		name := p.Username.ValueString()
		h, ok := byName[name]
		_, checked := madeWith[name]
		blocked := !checked && p.Credentials.IsUnknown()
		if !ok || !h.Sudo.Equal(p.Sudo) || !h.DisplayName.Equal(p.DisplayName) ||
			(!blocked && (p.Credentials.IsUnknown() || !h.Credentials.Equal(p.Credentials))) {
			return false
		}
		// Each held user once, so a duplicate username can't replace a dropped one.
		delete(byName, name)
		if h.SSHPublicKeys.Equal(p.SSHPublicKeys) {
			continue
		}
		if !sshKeysMatchMove(ctx, h, p, writeOnly, madeWith, diags) {
			return false
		}
	}
	return true
}

func sshKeysMatchMove(ctx context.Context, held, planned sshUserModel, writeOnly, madeWith map[string][]string, diags *diag.Diagnostics) bool {
	name := planned.Username.ValueString()
	have, known := madeWith[name]
	heldUnknown := keysUnknown(held.SSHPublicKeys)
	if !known && !heldUnknown && len(held.SSHPublicKeys.Elements()) > 0 {
		var keys []string
		diags.Append(held.SSHPublicKeys.ElementsAs(ctx, &keys, false)...)
		have, known = fingerprintList(keys), true
	}
	if keysUnknown(planned.SSHPublicKeys) || heldUnknown {
		return !known
	}
	want, supplied := writeOnly[name]
	if supplied && want == nil {
		return false
	}
	if !supplied {
		diags.Append(planned.SSHPublicKeys.ElementsAs(ctx, &want, false)...)
	}
	return len(want) == 0 || !known || sameFingerprints(fingerprintList(want), have)
}

func sshUsersByName(users []sshUserModel) map[string]sshUserModel {
	byName := make(map[string]sshUserModel, len(users))
	for _, user := range users {
		byName[user.Username.ValueString()] = user
	}
	return byName
}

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

func sshAccessValue(ctx context.Context, echo *[]k0rdent.SshUser) (types.Set, diag.Diagnostics) {
	return sshAccessValueOver(ctx, echo, nil)
}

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
		// An echo of references without keys says nothing about the keys.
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

func sshAccessState(ctx context.Context, echo *[]k0rdent.SshUser, prior types.Set) (types.Set, diag.Diagnostics) {
	priorKnown := !prior.IsNull() && !prior.IsUnknown()
	switch {
	// An API that doesn't echo the field says nothing about it.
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

func sshUserNestedObject() schema.NestedAttributeObject {
	return schema.NestedAttributeObject{
		Attributes: map[string]schema.Attribute{
			nameUsername: schema.StringAttribute{
				Required:            true,
				MarkdownDescription: sshUsernameDescription,
				Validators: []validator.String{stringvalidator.RegexMatches(sshUsernamePattern,
					"start with a lowercase letter or `_`. Then use up to 31 lowercase "+
						"letters, digits, `_` or `-`")},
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

// UseStateForUnknown matches set elements by position, which swaps users.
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
	byName := sshUsersByName(held)
	var configured []sshUserModel
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() ||
		req.ConfigValue.ElementsAs(ctx, &configured, false).HasError() {
		return
	}
	leftOut := sshUsersByName(slices.DeleteFunc(configured, func(u sshUserModel) bool { return u.Username.IsUnknown() }))
	for i, u := range planned {
		if u.Username.IsUnknown() {
			continue
		}
		name := u.Username.ValueString()
		c, inConfig := leftOut[name]
		if !inConfig {
			continue
		}
		h, held := byName[name]
		planned[i] = retainOmittedUserFields(u, c, h, held)
	}
	out, d := types.SetValueFrom(ctx, sshUserObjectType(), planned)
	resp.Diagnostics.Append(d...)
	if !d.HasError() {
		resp.PlanValue = out
	}
}

func retainOmittedUserFields(planned, configured, held sshUserModel, hasHeld bool) sshUserModel {
	if !hasHeld {
		held.Credentials = planned.Credentials
		held.SSHPublicKeys = types.ListNull(types.StringType)
	}
	planned.Credentials = inheritOmittedSSHList(planned.Credentials, configured.Credentials, held.Credentials)
	planned.SSHPublicKeys = inheritOmittedSSHList(planned.SSHPublicKeys, configured.SSHPublicKeys, held.SSHPublicKeys)
	return planned
}

func inheritOmittedSSHList(planned, configured, held types.List) types.List {
	if planned.IsUnknown() && configured.IsNull() {
		return held
	}
	return planned
}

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

func sshPublicKeysWOAttribute() schema.MapAttribute {
	return schema.MapAttribute{
		Optional:    true,
		WriteOnly:   true,
		ElementType: types.ListType{ElemType: types.StringType},
		MarkdownDescription: "Public keys for the users in `ssh_access`, by username, sent on the create and never stored. " +
			"Requires Terraform 1.11 or OpenTofu 1.11 or later. For an import that plans no changes, use " +
			"this in place of the user's `ssh_public_keys`. The platform reports key references only. State " +
			"keeps them as `ssh_public_key_refs`. A changed key is found by its fingerprint and planned as " +
			"a change to `ssh_access`. After a create the provider checks against the keys it sent. After " +
			"an import it reads each key's fingerprint from the platform, which needs " +
			"`credentials.metadata.read` bound in the project. Without it, the plan warns and the apply " +
			"stops: it never plans no change over keys it can't check.",
	}
}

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
	if _, held := sshKeysBlockedKey.get(ctx, req.Private); held {
		resp.Diagnostics.Append(sshKeysBlockedKey.clear(ctx, resp.Private)...)
	}
	held := loadFingerprints(ctx, req.Private)
	text := usersWithConfiguredKeys(ctx, sshAccessUsers(ctx, req.Config))
	stateUsers := sshAccessUsers(ctx, req.State)
	inState := usersWithConfiguredKeys(ctx, stateUsers)
	referenced := usersWithReferences(stateUsers)
	unchecked := uncheckedSSHUsers(referenced, held, keys, text, inState, unknown)
	if len(unchecked) > 0 {
		planUncheckedKeys(ctx, resp, unchecked, loadUnchecked(ctx, req.Private))
		return
	}
	changed := changedSSHUsers(held, keys, text, unknown)
	warnRevokedKeys(&resp.Diagnostics, loadRevoked(ctx, req.Private))
	if len(changed) == 0 {
		return
	}
	// Terraform drops a replacement whose path planned no change.
	if markSSHReferencesUnknown(ctx, resp, changed) {
		resp.RequiresReplace = append(resp.RequiresReplace, path.Root(nameSSHAccess))
	}
}

type sshAccessReader interface {
	GetAttribute(context.Context, path.Path, any) diag.Diagnostics
}

func sshAccessUsers(ctx context.Context, value sshAccessReader) []sshUserModel {
	var access types.Set
	var users []sshUserModel
	if value.GetAttribute(ctx, path.Root(nameSSHAccess), &access).HasError() || access.IsNull() ||
		access.IsUnknown() || access.ElementsAs(ctx, &users, false).HasError() {
		return nil
	}
	return users
}

func usersWithConfiguredKeys(ctx context.Context, users []sshUserModel) map[string][]string {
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

func usersWithReferences(users []sshUserModel) map[string]bool {
	out := map[string]bool{}
	for _, u := range users {
		if !u.Credentials.IsNull() && !u.Credentials.IsUnknown() && len(u.Credentials.Elements()) > 0 {
			out[u.Username.ValueString()] = true
		}
	}
	return out
}

func uncheckedSSHUsers(referenced map[string]bool, held, writeOnly, inline, priorInline map[string][]string, allUnknown bool) []string {
	var unchecked []string
	for user := range referenced {
		if _, checked := held[user]; checked {
			continue
		}
		keys, configured := writeOnly[user]
		wantsWriteOnly := (configured && (keys == nil || len(keys) > 0)) || (allUnknown && !configured)
		_, wantsInline := inline[user]
		if wantsWriteOnly || (wantsInline && len(priorInline[user]) == 0) {
			unchecked = append(unchecked, user)
		}
	}
	return unchecked
}

func changedSSHUsers(held, writeOnly, inline map[string][]string, allUnknown bool) []string {
	var changed []string
	for user, have := range held {
		wo, configured := writeOnly[user]
		if allUnknown || (configured && (wo == nil || !sameFingerprints(fingerprintList(wo), have))) ||
			(inline[user] != nil && !sameFingerprints(fingerprintList(inline[user]), have)) {
			changed = append(changed, user)
		}
	}
	slices.Sort(changed)
	return changed
}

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
	named, allKnown := checkNamedSSHUsers(users, keys, creating, report)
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

func checkNamedSSHUsers(users []sshUserModel, keys map[string][]string, creating bool,
	report func(path.Path, string, string),
) (map[string]bool, bool) {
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
		checkSSHUserKeyInputs(name, u, wo, written, creating, report)
	}
	return named, allKnown
}

func checkSSHUserKeyInputs(name string, u sshUserModel, wo []string, written, creating bool,
	report func(path.Path, string, string),
) {
	inline := suppliedSSHList(u.SSHPublicKeys)
	refs := suppliedSSHList(u.Credentials)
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

func suppliedSSHList(value types.List) bool {
	return value.IsUnknown() || len(value.Elements()) > 0
}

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
