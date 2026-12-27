package provider

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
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
