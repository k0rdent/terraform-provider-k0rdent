package provider

import (
	"context"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const createTokenAttribute = "create_token"
const ownedTokenDigestAttribute = "owned_create_token_digest"

const adoptOnlyAttribute = "adopt_only"

func configuredCreateToken(ctx context.Context, config tfsdk.Config, diags *diag.Diagnostics) types.String {
	token := types.StringNull()
	if config.Schema != nil && !config.Raw.IsNull() {
		diags.Append(config.GetAttribute(ctx, path.Root(createTokenAttribute), &token)...)
	}
	return token
}

func matchesCreateToken(configured, actual string) bool {
	return configured != "" && actual == configured
}

func adoptOnlySchemaAttribute() schema.BoolAttribute {
	return schema.BoolAttribute{
		Optional: true,
		MarkdownDescription: "Record the cluster and change nothing. An apply with `adopt_only = true` sends no create, update or delete, and doesn't wait. " +
			"It records the cluster under `id`, also one that is `creating` or `failed`, if `create_token` or `adopt_uid` shows that it's this configuration's. " +
			"If there is no cluster, or nothing shows that, it saves a row whose `uid` is null. The next refresh drops that row, and its destroy sends nothing. " +
			"So a teardown can run `terraform apply` with `adopt_only = true` and then `terraform destroy`, even if the state was lost. " +
			"It needs no import and no lookup before it. A read that fails is still an error.\n\n" +
			"With a row in state, the row's `uid` decides, and neither proof is needed. An apply over a tainted row clears the taint and keeps the cluster. " +
			"With `create_before_destroy`, that takes `create_token` or `adopt_uid`. " +
			"A change that needs another cluster, such as a different `id`, is refused. The plan warns about every setting that differs from the cluster, " +
			"and the next apply without `adopt_only` sends those. The value has to be known at plan time.",
	}
}

func createTokenNonBlankValidator() validator.String {
	return stringvalidator.RegexMatches(regexp.MustCompile(`\S`), "must contain at least one non-whitespace character")
}

func createTokenSchemaAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		Optional:   true,
		WriteOnly:  true,
		Validators: []validator.String{createTokenNonBlankValidator()},
		MarkdownDescription: "An optional durable token that links a retry to its first cluster create. Generate " +
			"it before the first apply and pass the same value on every retry. The provider sends it in its " +
			"own `terraform-provider-k0rdent/create-token` tag instead of making a per-call random token. " +
			"If a runner dies after acceptance, the next apply looks up the configured `id` in the same `region` and `project`. " +
			"If the cluster there has this token, the apply takes it over. It waits until the cluster is ready and sends the changes that are still open, such as node counts, version or tags. It saves the row last. " +
			"It removes nodes only if the plan showed that in `takeover_shrink`. A setting that's fixed once the cluster exists has to match, and one you leave out stays as it is. " +
			"If anything stops the takeover, no row is saved, and the next apply tries again. The exception is a cluster whose create failed. " +
			"The apply records it and fails, and the next plan proposes a replacement. With `create_before_destroy` that finds the same failed cluster again, so remove that setting first. " +
			"A cluster with another token, or with none, isn't taken over by this token. The message says what to do, which can be the `adopt_uid` line. " +
			"A token cannot prove the original UID after state loss. Without `create_token`, only `adopt_uid` can take over a cluster that exists. Empty or whitespace-only strings are refused.\n\n" +
			"An interrupted wait for an accepted create with a verified UID records the last confirmed state without taint, with or without a token. `on_create_timeout = \"keep\"` does the same for a timeout. " +
			"Apply waits when the plan schedules recovery. With unchanged inputs, an active cluster with no ownership work can have an empty plan. " +
			"A `failed` refresh follows `on_failed`. A failed create can taint a retained row unless `keep` applies. " +
			"After state loss, an apply with `adopt_only` records the cluster that has this token, even a `failed` one, and sends nothing.\n\n" +
			"The token links a retry to its first create. It isn't a secret credential because the platform returns the tag on reads. " +
			"Use a new token for each new cluster, including after a destroy. Recovery checks only settings the platform returns. " +
			"It can't check create-only settings such as the API-server audit policy. Terraform passes the token to Create without writing it to plan or state. " +
			"Use an ephemeral input variable for saved plans. Adding a token to an existing cluster plans an update that writes the tag on the recorded UID, after every other change. " +
			"Other tags stay as they are. Removing the attribute affects only future creates. Never sent except in that tag.",
	}
}
