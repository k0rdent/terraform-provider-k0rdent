package provider

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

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

func holdKeysInState(ctx context.Context, private privateReadWriter, access types.Set) diag.Diagnostics {
	if absent(private) || !hasKnownValue(access) {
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
