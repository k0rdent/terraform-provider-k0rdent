package provider

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

var (
	sshKeysUncheckedKey = privateKey[map[string]string]{"ssh_keys_unchecked", "the unchecked SSH keys"}
	sshKeysRevokedKey   = privateKey[[]string]{"ssh_keys_revoked", "the revoked SSH keys"}
)

func holdPlatformFingerprints(ctx context.Context, meta *Meta, private interface {
	privateState
	privateWriter
}, access types.Set, imported bool) diag.Diagnostics {
	if absent(private) ||
		meta == nil || meta.Client == nil || access.IsNull() || access.IsUnknown() {
		return nil
	}
	var users []sshUserModel
	if access.ElementsAs(ctx, &users, false).HasError() {
		return nil
	}
	held := loadFingerprints(ctx, private)
	if held == nil {
		held = map[string][]string{}
	}
	unchecked := map[string]string{}
	revoked := []string{}
	for _, u := range users {
		name := u.Username.ValueString()
		var refs []string
		if u.Credentials.IsNull() || u.Credentials.IsUnknown() ||
			u.Credentials.ElementsAs(ctx, &refs, false).HasError() || len(refs) == 0 {
			continue
		}
		fps, gone, why := readFingerprints(ctx, meta, refs)
		if gone {
			revoked = append(revoked, name)
		}
		switch {
		case why != "":
			if _, ok := held[name]; !ok {
				unchecked[name] = why
			}
		default:
			held[name] = fps
		}
	}
	slices.Sort(revoked)
	var diags diag.Diagnostics
	diags.Append(saveFingerprints(ctx, private, held)...)
	diags.Append(sshKeysUncheckedKey.set(ctx, private, unchecked)...)
	diags.Append(sshKeysRevokedKey.set(ctx, private, revoked)...)
	if imported && len(unchecked) > 0 {
		diags.AddWarning("The SSH keys can't be checked",
			fmt.Sprintf("The platform answers the keys of %s only as references, and the provider couldn't "+
				"read their fingerprints: %s. An apply that configures keys for them will stop until it can, "+
				"since it couldn't tell a changed key from the one on the nodes. %s",
				strings.Join(slices.Sorted(maps.Keys(unchecked)), ", "), describeUnchecked(unchecked), keysNeedRole))
	}
	return diags
}

func readFingerprints(ctx context.Context, meta *Meta, refs []string) (fps []string, revoked bool, why string) {
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		p, ok := routeOf("getProjectCredential").params(ref)
		if !ok {
			return nil, false, fmt.Sprintf("the reference %q isn't one the provider can read", ref)
		}
		got, err := meta.Client.GetProjectCredentialWithResponse(ctx, p[nameRegion], p[nameProject], p["id"])
		switch {
		case err != nil:
			return nil, false, redactDiagnosticText(fmt.Sprintf("reading %s failed: %v", ref, err))
		case got.JSON200 == nil:
			return nil, false, fmt.Sprintf("HTTP %d reading %s", got.StatusCode(), ref)
		}
		if credentialRevoked(got.JSON200) {
			revoked = true
		}
		fp := ""
		if a := got.JSON200.MaterialAttributes; a != nil && a.Fingerprint != nil {
			fp = *a.Fingerprint
		}
		if fp == "" {
			return nil, revoked, fmt.Sprintf("%s has no fingerprint", ref)
		}
		out = append(out, fp)
	}
	return out, revoked, ""
}

func credentialRevoked(c *k0rdent.CredentialRecord) bool {
	if c.State != k0rdent.CredentialRecordStateACTIVE && c.State != k0rdent.CredentialRecordStatePENDING {
		return true
	}
	op := c.Operation
	return op != nil && op.Type != nil && op.Status != nil &&
		(*op.Type == k0rdent.CredentialOperationTypeRevocation || *op.Type == k0rdent.CredentialOperationTypeResourcerevocation) &&
		*op.Status != k0rdent.CredentialOperationStatusFailed
}

func warnRevokedKeys(diags *diag.Diagnostics, users []string) {
	if len(users) == 0 {
		return
	}
	diags.AddWarning("An SSH key's credential is revoked, and the nodes still take the key",
		fmt.Sprintf("The platform reports a revoked key for %s. A revocation can't take a key off nodes that "+
			"are running, so they still accept it. To remove the key, change it in the configuration: the "+
			"platform sets keys only when nodes are made, so the change replaces the resource.",
			strings.Join(users, ", ")))
}

func loadRevoked(ctx context.Context, private privateState) []string {
	users, _ := sshKeysRevokedKey.get(ctx, private)
	return users
}

func loadUnchecked(ctx context.Context, private privateState) map[string]string {
	why, _ := sshKeysUncheckedKey.get(ctx, private)
	return why
}

func describeUnchecked(why map[string]string) string {
	var parts []string
	for _, user := range slices.Sorted(maps.Keys(why)) {
		parts = append(parts, user+": "+why[user])
	}
	return strings.Join(parts, "; ")
}

var sshKeysBlockedKey = privateKey[string]{"ssh_keys_blocked", "why the SSH keys can't be checked"}

const keysNeedRole = "The read needs `credentials.metadata.read` bound in the resource's project. A " +
	"custom role holding only that permission is enough. The built-in `credentials-admin` has it " +
	"too, but can also change and revoke credentials. An organization-scoped account needs the " +
	"role bound in each project it imports into: the platform passes only compute roles from an " +
	"organization down to its projects."

func uncheckedKeysText(users []string, why map[string]string) string {
	slices.Sort(users)
	reason := "the last refresh read none: plan with a refresh"
	refused := len(why) == 0
	if known := map[string]string{}; why != nil {
		for _, u := range users {
			if w, ok := why[u]; ok {
				known[u] = w
				refused = refused || strings.Contains(w, "HTTP 403")
			}
		}
		if len(known) > 0 {
			reason = describeUnchecked(known)
		} else {
			refused = true
		}
	}
	advice := ""
	if refused {
		advice = keysNeedRole + " "
	}
	return fmt.Sprintf("The configuration sets keys for %s, and the platform answers keys only as references. "+
		"Checking them takes each key's fingerprint, which the provider couldn't read (%s). Without it a "+
		"changed key would plan no change and the nodes would keep the old one.\n\n%sOr leave those keys "+
		"out of the configuration: `ssh_access` then keeps the platform's users and keys, and nothing is "+
		"checked or sent.", strings.Join(users, ", "), reason, advice)
}

// A warning, not an error: `terraform destroy` plans first and has to get past it.
func planUncheckedKeys(ctx context.Context, resp *resource.ModifyPlanResponse, users []string, why map[string]string) {
	if len(users) == 0 {
		return
	}
	text := uncheckedKeysText(users, why)
	resp.Diagnostics.AddWarning("The SSH keys can't be checked, so the apply will stop",
		text+"\n\nThe plan shows an update so that the apply runs and stops with this message: no "+
			"change is made. A destroy isn't affected.")
	if markSSHReferencesUnknown(ctx, resp, users) {
		resp.Diagnostics.Append(sshKeysBlockedKey.set(ctx, resp.Private, text)...)
	}
}

func refuseUncheckedKeys(ctx context.Context, private privateState, diags *diag.Diagnostics) bool {
	text, _ := sshKeysBlockedKey.get(ctx, private)
	if text == "" {
		return false
	}
	diags.AddError("The SSH keys can't be checked", text)
	return true
}

func sameFingerprints(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func saveFingerprints(ctx context.Context, private privateWriter, fps map[string][]string) diag.Diagnostics {
	return sshKeyFingerprintsKey.set(ctx, private, fps)
}

func loadFingerprints(ctx context.Context, private privateState) map[string][]string {
	fps, _ := sshKeyFingerprintsKey.get(ctx, private)
	return fps
}

func markSSHReferencesUnknown(ctx context.Context, resp *resource.ModifyPlanResponse, users []string) bool {
	var planned types.Set
	var all []sshUserModel
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(nameSSHAccess), &planned)...)
	if resp.Diagnostics.HasError() || planned.IsNull() || planned.IsUnknown() {
		return false
	}
	resp.Diagnostics.Append(planned.ElementsAs(ctx, &all, false)...)
	for i := range all {
		if slices.Contains(users, all[i].Username.ValueString()) {
			all[i].Credentials = types.ListUnknown(types.StringType)
		}
	}
	marked, d := types.SetValueFrom(ctx, sshUserObjectType(), all)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return false
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameSSHAccess), marked)...)
	return true
}

var sshKeyFingerprintsKey = privateKey[map[string][]string]{"ssh_key_fingerprints", "the SSH key fingerprints"}
