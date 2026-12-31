package provider

import (
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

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
	sshTakeoverField          = " Left out, a takeover keeps the user's current setting. Set it in configuration to keep it in later plans."
)

func sshUserNestedObject() schema.NestedAttributeObject {
	return schema.NestedAttributeObject{
		Attributes: map[string]schema.Attribute{
			nameUsername: schema.StringAttribute{
				Required:            true,
				MarkdownDescription: sshUsernameDescription,
				Validators:          []validator.String{sshUsername},
			},
			nameSSHPublicKeys: schema.ListAttribute{
				Optional:            true,
				Computed:            true,
				ElementType:         types.StringType,
				MarkdownDescription: sshPublicKeysDescription,
				Validators: []validator.List{
					describedList{sshUserList{listvalidator.SizeBetween(k0rdent.SshUserSshPublicKeysMinItems, k0rdent.SshUserSshPublicKeysMaxItems), nameSSHPublicKeys},
						fmt.Sprintf("must hold from %d to %d keys",
							k0rdent.SshUserSshPublicKeysMinItems, k0rdent.SshUserSshPublicKeysMaxItems)},
					sshUserItems{
						described(fmt.Sprintf("each key must be one line with no whitespace at either end, and at "+
							"most %d characters long. Read one from a file with `trimspace(file(...))`",
							k0rdent.SshUserSshPublicKeysItemMaxLength)),
						nameSSHPublicKeys, "key", sshPublicKeyProblem,
					},
				},
			},
			nameSSHPublicKeyRefs: schema.ListAttribute{
				Optional:            true,
				Computed:            true,
				ElementType:         types.StringType,
				MarkdownDescription: sshCredentialsDescription,
				Validators: []validator.List{
					describedList{sshUserList{listvalidator.SizeBetween(k0rdent.SshUserSshPublicKeyCredentialsMinItems, k0rdent.SshUserSshPublicKeyCredentialsMaxItems), nameSSHPublicKeyRefs},
						fmt.Sprintf("must hold from %d to %d references",
							k0rdent.SshUserSshPublicKeyCredentialsMinItems, k0rdent.SshUserSshPublicKeyCredentialsMaxItems)},
					sshUserItems{
						"each reference must be the self-link of an `ssh_public_key` credential in this " +
							"project, as an import reads it",
						nameSSHPublicKeyRefs, "reference", sshKeyReferenceProblem,
					},
				},
			},
			"sudo": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: sshSudoDescription + sshTakeoverField,
				Validators:          []validator.String{sshUserString{stringvalidator.LengthAtMost(k0rdent.SshUserSudoMaxLength), "sudo"}},
			},
			nameDisplayName: schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: sshDisplayNameDescription + sshTakeoverField,
				Validators:          []validator.String{sshUserString{stringvalidator.LengthAtMost(k0rdent.SshUserDisplayNameMaxLength), nameDisplayName}},
			},
		},
	}
}

func sshPublicKeysWOAttribute() schema.MapAttribute {
	return schema.MapAttribute{
		Optional:    true,
		WriteOnly:   true,
		ElementType: types.ListType{ElemType: types.StringType},
		Validators:  []validator.Map{sshWriteOnlyKeys{"each key must be a public key"}},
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
