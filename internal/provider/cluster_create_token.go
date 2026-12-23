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
		MarkdownDescription: "Keep an existing cluster unchanged during recovery. Requires a non-empty `create_token` and `on_create_timeout = \"keep\"`. " +
			"Direct adopt-only creation always fails, even with an exact token match, because another row could still authorize deletion. " +
			"If state has no row, verify the cluster and check for another owner first. " +
			"Explicit import establishes the state row and records the platform UID and current state, including `creating` or `failed`. " +
			"Use the `" + ResourceName(clusterDataSourceSuffix+"s") + "` lookup with import and resource `for_each`, as the recovery guide shows. " +
			"This skips absent clusters. With an existing untainted row and matching ownership evidence, an adopt-only apply sends no platform writes and skips the wait. " +
			"The plan keeps the observed values and warns about configured changes, including a different `cluster_type` version. " +
			"Missing or different provenance is refused. A later destroy checks the recorded UID. " +
			"After state loss, a copied token cannot prove the original UID.",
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
			"Adoption requires the original token and scope, a consistent returned UID and applicable claim checks. A token cannot prove the original UID after state loss. A retry requires the same count in each node pool you name. A pool you leave out must have the default count from the cluster's ClusterType version. A pool mismatch requires import. A successful regular claim verifies the new receipt on the live cluster. " +
			"Cleanup of an older copy with the superseded receipt then leaves that cluster in place. A missing or different token is refused, with import advice when recovery can identify an import candidate. " +
			"Without `create_token`, a new random token can also fail proof and produce import advice. Empty or whitespace-only strings are refused.\n\n" +
			"An interrupted wait for an accepted create with a verified UID records the last confirmed state without taint, with or without a token. An unsettled claim fails without a new row before transfer. Retry with the original token after settlement. `on_create_timeout = \"keep\"` does the same for a timeout. " +
			"Apply waits when the plan schedules recovery. With unchanged inputs, an active cluster with no ownership work can have an empty plan. " +
			"A `failed` refresh follows `on_failed`. A failed create can taint a retained row unless `keep` applies. " +
			"After state loss, check for another owner before using `adopt_only`. If none exists, use explicit import even for a matching `failed` cluster.\n\n" +
			"The token links a retry to its first create. It isn't a secret credential because the platform returns the tag on reads. " +
			"Use a new token for each new cluster, including after a destroy. Recovery checks only settings the platform returns. " +
			"It can't check create-only settings such as the API-server audit policy. Terraform passes the token to Create without writing it to plan or state. " +
			"Use an ephemeral input variable for saved plans. Adding a token to an existing cluster plans an update that writes the tag on the recorded UID. " +
			"Other tags stay as they are. Removing the attribute affects only future creates. Never sent except in that tag.",
	}
}
