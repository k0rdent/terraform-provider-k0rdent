package provider

import (
	"fmt"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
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
