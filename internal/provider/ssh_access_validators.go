package provider

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// hideSSHKeys takes the keys out of what a diagnostic makes the CLI print.
// The CLI quotes the source of the attribute a diagnostic points at, and a key
// can be written there. ssh_access is also a set, so the framework's text for a
// path inside it, such as a missing username, spells out the whole user.
func hideSSHKeys(d *tfprotov6.Diagnostic) {
	d.Detail = sshUserInPath.ReplaceAllLiteralString(d.Detail, nameSSHAccess)
	if d.Attribute == nil || len(d.Attribute.Steps()) == 0 {
		return
	}
	switch d.Attribute.Steps()[0] {
	case tftypes.AttributeName(nameSSHAccess), tftypes.AttributeName(nameSSHPublicKeysWO):
		d.Attribute = nil
	}
}

var sshUserInPath = regexp.MustCompile(`(?s)` + nameSSHAccess + `\[Value\(.*\)\]`)

// sshUserPath names an attribute of a user without the user. A path from the
// framework has the user in it, keys included.
func sshUserPath(attribute string) path.Path {
	return path.Root(nameSSHAccess).AtName(attribute)
}

type sshUserString struct {
	validator.String
	attribute string
}

func (v sshUserString) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	req.Path = sshUserPath(v.attribute)
	v.String.ValidateString(ctx, req, resp)
}

type sshUserList struct {
	validator.List
	attribute string
}

func (v sshUserList) ValidateList(ctx context.Context, req validator.ListRequest, resp *validator.ListResponse) {
	req.Path = sshUserPath(v.attribute)
	v.List.ValidateList(ctx, req, resp)
}

var (
	sshUsernamePattern     = regexp.MustCompile(k0rdent.SshUserUsernamePattern)
	sshKeyReferencePattern = regexp.MustCompile(k0rdent.SshUserSshPublicKeyCredentialsItemPattern)

	// The platform trims stored keys, so a padded key would read back changed.
	sshKeyPattern = regexp.MustCompile(`^\S(.*\S)?$`)
)

const sshUsernameRule = "start with a lowercase letter or `_`. Then use up to 31 lowercase letters, digits, `_` or `-`"

var sshUsername = sshUserString{stringCheck{
	described: sshUsernameRule,
	check: func(raw string) (string, string) {
		if sshUsernamePattern.MatchString(raw) {
			return "", ""
		}
		// A key pasted here is longer than any username.
		got := fmt.Sprintf("a value of %d characters", len(raw))
		if len(raw) <= 32 {
			got = fmt.Sprintf("%q", raw)
		}
		return "Not a valid SSH username", "The `username` of a user in `ssh_access` must " + sshUsernameRule + ". Got " + got + "."
	},
}, nameUsername}

// sshUserItems checks each entry of one of a user's lists, and names a refused
// one by its user and position.
type sshUserItems struct {
	described
	attribute, item string
	problem         func(value string) string
}

func (v sshUserItems) ValidateList(ctx context.Context, req validator.ListRequest, resp *validator.ListResponse) {
	for i, element := range req.ConfigValue.Elements() {
		value, ok := element.(types.String)
		if !ok || value.IsNull() || value.IsUnknown() {
			continue
		}
		if problem := v.problem(value.ValueString()); problem != "" {
			resp.Diagnostics.AddAttributeError(sshUserPath(v.attribute), "Not a valid SSH "+v.item,
				fmt.Sprintf("In `ssh_access`, %s %d in the `%s` of %s %s The value isn't shown here.",
					v.item, i+1, v.attribute, sshUserNamed(ctx, req), problem))
		}
	}
}

// sshWriteOnlyKeys checks ssh_public_keys_wo, a map from username to keys.
type sshWriteOnlyKeys struct{ described }

func (sshWriteOnlyKeys) ValidateMap(_ context.Context, req validator.MapRequest, resp *validator.MapResponse) {
	users := req.ConfigValue.Elements()
	for _, user := range slices.Sorted(maps.Keys(users)) {
		keys, ok := users[user].(types.List)
		if !ok {
			continue
		}
		named := "a user whose name isn't a valid username"
		if sshUsernamePattern.MatchString(user) {
			named = fmt.Sprintf("user %q", user)
		}
		for i, element := range keys.Elements() {
			if key, ok := element.(types.String); ok && looksLikePrivateKey(key.ValueString()) {
				resp.Diagnostics.AddAttributeError(path.Root(nameSSHPublicKeysWO), "Not a valid SSH key",
					fmt.Sprintf("Key %d in the `%s` of %s %s The value isn't shown here.",
						i+1, nameSSHPublicKeysWO, named, privateKeyProblem))
			}
		}
	}
}

const privateKeyProblem = "looks like a private key. Give the public key, usually the file that ends in `.pub`, with " +
	"`trimspace(file(...))`."

func looksLikePrivateKey(key string) bool {
	// An ssh.com key starts with "---- BEGIN SSH2 ENCRYPTED PRIVATE KEY ----".
	return strings.Contains(key, "-----BEGIN") && strings.Contains(key, "PRIVATE KEY") ||
		strings.Contains(key, "---- BEGIN ") && strings.Contains(key, "PRIVATE KEY") ||
		strings.HasPrefix(strings.TrimSpace(key), "PuTTY-User-Key-File")
}

func sshUserNamed(ctx context.Context, req validator.ListRequest) string {
	var username types.String
	if req.Config.Schema == nil || req.Config.GetAttribute(ctx, req.Path.ParentPath().AtName(nameUsername), &username).HasError() ||
		!sshUsernamePattern.MatchString(username.ValueString()) {
		return "a user whose `username` isn't valid or known yet"
	}
	return fmt.Sprintf("user %q", username.ValueString())
}

func sshPublicKeyProblem(key string) string {
	switch {
	case looksLikePrivateKey(key):
		return privateKeyProblem
	case !sshKeyPattern.MatchString(key):
		return "must be one line with no whitespace at either end. Read a key from a file with `trimspace(file(...))`."
	case len(key) > k0rdent.SshUserSshPublicKeysItemMaxLength:
		return fmt.Sprintf("is %d characters long, and the limit is %d.", len(key), k0rdent.SshUserSshPublicKeysItemMaxLength)
	}
	return ""
}

func sshKeyReferenceProblem(ref string) string {
	if sshKeyReferencePattern.MatchString(ref) {
		return ""
	}
	return "must be the self-link of an `ssh_public_key` credential, as an import reads it."
}
