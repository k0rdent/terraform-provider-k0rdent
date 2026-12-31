package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

type stateStep struct {
	why string

	apply func(state map[string]any) error

	dropped []string
	moved   map[string]string

	addedLater map[string]string
}

type formerName struct {
	providerType string
	typeName     string
}

const preReleaseProviderTypeName = "k0rdentai"

func preReleaseName(suffix string) formerName {
	return formerName{
		providerType: preReleaseProviderTypeName,
		typeName:     preReleaseProviderTypeName + resourceNameSeparator + suffix,
	}
}

type stateHistory struct {
	steps       []stateStep
	formerNames []formerName

	// Never raised: a state at a version it skipped would have nothing to upgrade it.
	firstVersion int64
}

var versionDeclared = stateStep{
	why: "The provider declares schema versions from here on. The shape is the one version 0 already had.",
}

var tagsAllAdded = stateStep{
	why: "Adds the computed `tags_all`, the tags the platform holds with the provider's `default_tags` " +
		"merged in. A state from before it had no defaults to merge, so `tags_all` starts as its `tags`, " +
		"or empty, and the next refresh reads it from the platform.",
	apply: func(state map[string]any) error {
		tags, ok := state["tags"].(map[string]any)
		if !ok {
			tags = nil
		}
		all := make(map[string]any, len(tags))
		maps.Copy(all, tags)
		state[tagsAllAttribute] = all
		return nil
	},
}

func withCreateToken(step stateStep) stateStep {
	step.addedLater = map[string]string{createTokenAttribute: stateTypeString, adoptUIDAttribute: stateTypeString}
	return step
}

// withOnCreateTimeout adds `on_create_timeout`, which a state from before it
// reads as null, the `taint` it always had.
func withOnCreateTimeout(step stateStep) stateStep {
	added := maps.Clone(step.addedLater)
	if added == nil {
		added = map[string]string{}
	}
	added[onCreateTimeoutAttribute] = stateTypeString
	step.addedLater = added
	return step
}

// withOwnership adds the attributes a tainted object's delete checks. A state
// from before them reads null until the next refresh fills them.
func withOwnership(step stateStep, attributes ...string) stateStep {
	added := maps.Clone(step.addedLater)
	if added == nil {
		added = map[string]string{}
	}
	for _, attribute := range append(attributes, "uid") {
		added[attribute] = stateTypeString
	}
	step.addedLater = added
	return step
}

// An added attribute goes in addedLater, not a new step: a raised version blocks downgrades.
var stateHistories = map[string]stateHistory{
	clusterResourceSuffix: {
		steps: []stateStep{versionDeclared, {
			why: "Adds the computed `kubernetes_version`, the Kubernetes version the bound ClusterType " +
				"version carries. A state from before it reads null there until the next refresh fills it.",
		}, {
			why: "Adds `storage_ceiling_gib`, the storage ceiling the API lets a cluster " +
				"declare. A state from before it reads null there until the next refresh fills it, and a " +
				"cluster that declares none keeps the null.",
		}, {
			why: "Adds `on_destroy_busy`, what a destroy does with a cluster mid-operation. A state from " +
				"before it reads null there, which means `cancel`, what every destroy did before.",
		}, tagsAllAdded, {
			why: "Adds `ssh_access`, the users written onto every node at create. A state from before it " +
				"reads null there. Nothing records what such a cluster was created with, so a value added " +
				"later is recorded in place, without a replacement, and the plan warns that the nodes keep " +
				"their users.",
			addedLater: map[string]string{
				"on_failed":                      stateTypeString,
				"on_create_timeout":              stateTypeString,
				"create_token":                   stateTypeString,
				adoptUIDAttribute:                stateTypeString,
				tokenDigestAttribute:             stateTypeString,
				ownedTokenDigestAttribute:        stateTypeString,
				takeoverShrinkAttribute:          stateTypeString,
				doubtfulCreateAttribute:          stateTypeString,
				"adopt_only":                     `"bool"`,
				nameSSHPublicKeysWO:              `["map",["list","string"]]`,
				"ssh_access.ssh_public_key_refs": `["list","string"]`,
				"node_pool.labels":               `["map","string"]`,
				"node_pool.taints":               `["list",["object",{"effect":"string","key":"string","value":"string"}]]`,
				"node_pool.effective_taints":     `["list",["object",{"effect":"string","key":"string","value":"string"}]]`,
				"uid":                            stateTypeString,
				nameAPIEndpoint:                  stateTypeString,
				nameClusterCACertificate:         stateTypeString,
			},
		}},
		formerNames: []formerName{preReleaseName(clusterResourceSuffix)},
	},
	instanceGroupResourceSuffix: {
		steps: []stateStep{{
			why: versionDeclared.why,
			addedLater: map[string]string{
				nameSSHPublicKeysWO:              `["map",["list","string"]]`,
				"ssh_access.ssh_public_key_refs": `["list","string"]`,
				nameGroupReleaseInstances:        `["map",["set","string"]]`,
				"uid":                            stateTypeString,
				onCreateTimeoutAttribute:         stateTypeString,
				adoptUIDAttribute:                stateTypeString,
			},
		}},
		formerNames: []formerName{preReleaseName(instanceGroupResourceSuffix)},
	},
	networkResourceSuffix: {steps: []stateStep{versionDeclared, {
		why:   tagsAllAdded.why,
		apply: tagsAllAdded.apply,
		addedLater: map[string]string{
			createTokenAttribute:     stateTypeString,
			onCreateTimeoutAttribute: stateTypeString,
			adoptUIDAttribute:        stateTypeString,
			"uid":                    stateTypeString,
		},
	}}},
	subnetResourceSuffix:            {steps: []stateStep{withOwnership(withOnCreateTimeout(withCreateToken(versionDeclared)))}},
	securityGroupResourceSuffix:     {steps: []stateStep{versionDeclared, withOwnership(withOnCreateTimeout(withCreateToken(tagsAllAdded)))}},
	vpcPeeringResourceSuffix:        {steps: []stateStep{versionDeclared, withOwnership(withOnCreateTimeout(withCreateToken(tagsAllAdded)))}},
	vpcSecurityGroupsResourceSuffix: {steps: []stateStep{withOwnership(versionDeclared)}},
	fileStoreResourceSuffix: {steps: []stateStep{{
		why: versionDeclared.why,
		addedLater: map[string]string{
			createTokenAttribute:     stateTypeString,
			adoptUIDAttribute:        stateTypeString,
			onCreateTimeoutAttribute: stateTypeString,
			"uid":                    stateTypeString,
			nameCapacityDecrease:     stateTypeString,
		},
	}}},
	projectResourceSuffix: {steps: []stateStep{versionDeclared, {
		why: "Adds `region`, the region the API locks a project to. A state " +
			"from before it reads null there, and the refresh that follows the upgrade fills it from the " +
			"project. A project the platform reports with no region keeps the null.",
		addedLater: map[string]string{createTokenAttribute: stateTypeString, adoptUIDAttribute: stateTypeString, "uid": stateTypeString},
	}}},
	webhookSubscriptionResourceSuffix: {
		steps: []stateStep{{
			why: versionDeclared.why,

			addedLater: map[string]string{nameDisabledAt: stateTypeString, adoptUIDAttribute: stateTypeString},
		}},
		firstVersion: 1,
	},
}

func (h stateHistory) version() int64 { return int64(len(h.steps)) }

func (h stateHistory) upgraders() map[int64]resource.StateUpgrader {
	out := make(map[int64]resource.StateUpgrader, len(h.steps))
	for v := h.firstVersion; v < h.version(); v++ {
		out[v] = resource.StateUpgrader{
			StateUpgrader: func(ctx context.Context, req resource.UpgradeStateRequest, resp *resource.UpgradeStateResponse) {
				resp.Diagnostics.Append(h.migrate(ctx, req.RawState, v, &resp.State)...)
			},
		}
	}
	return out
}

func (h stateHistory) movers() []resource.StateMover {
	return []resource.StateMover{{
		StateMover: func(ctx context.Context, req resource.MoveStateRequest, resp *resource.MoveStateResponse) {
			// Left alone, the framework answers an error naming the source.
			if !h.formerlyNamed(req.SourceProviderAddress, req.SourceTypeName) {
				return
			}
			resp.Diagnostics.Append(h.migrate(ctx, req.SourceRawState, req.SourceSchemaVersion, &resp.TargetState)...)
			resp.TargetPrivate = req.SourcePrivate
		},
	}}
}

func (h stateHistory) formerlyNamed(providerAddress, typeName string) bool {
	providerType := providerAddress[strings.LastIndex(providerAddress, "/")+1:]
	for _, f := range h.formerNames {
		// `terraform state replace-provider` leaves the old type name under this provider.
		if f.typeName == typeName && (providerType == f.providerType || providerType == ProviderTypeName) {
			return true
		}
	}
	return false
}

func (h stateHistory) migrate(ctx context.Context, raw *tfprotov6.RawState, from int64, out *tfsdk.State) diag.Diagnostics {
	var diags diag.Diagnostics
	if problem := h.upgrade(ctx, raw, from, out); problem != "" {
		diags.AddError("Unable to upgrade resource state", problem)
	}
	return diags
}

func (h stateHistory) upgrade(ctx context.Context, raw *tfprotov6.RawState, from int64, out *tfsdk.State) string {
	if from > h.version() {
		return fmt.Sprintf("The state is at schema version %d and this build knows versions %d to %d. "+
			"A newer build of the provider wrote it, and this one can't read it.", from, h.firstVersion, h.version())
	}
	if from < h.firstVersion {
		return fmt.Sprintf("The state is at schema version %d, and no build of the provider ever stored this resource "+
			"below version %d, so it wasn't written by this provider.", from, h.firstVersion)
	}
	if raw == nil || raw.JSON == nil {
		return "The state isn't stored as JSON, so it predates Terraform 0.12 and no build of this provider wrote it."
	}

	dec := json.NewDecoder(bytes.NewReader(raw.JSON))
	dec.UseNumber()
	var state map[string]any
	if err := dec.Decode(&state); err != nil {
		return fmt.Sprintf("The version %d state isn't a JSON object: %v", from, err)
	}
	for v := from; v < h.version(); v++ {
		step := h.steps[v]
		if step.apply == nil {
			continue
		}
		if err := step.apply(state); err != nil {
			return fmt.Sprintf("Migrating the state from schema version %d to %d (%s) failed: %v. "+
				"This is a bug in the provider. The state file hasn't been changed.", v, v+1, step.why, err)
		}
	}

	upgraded, err := json.Marshal(state)
	if err != nil {
		return err.Error()
	}
	value, err := tftypes.ValueFromJSONWithOpts(upgraded, out.Schema.Type().TerraformType(ctx),
		tftypes.ValueFromJSONOpts{IgnoreUndefinedAttributes: true})
	if err != nil {
		return fmt.Sprintf("After migrating from schema version %d the state doesn't fit the current schema: %v. "+
			"This is a bug in the provider: the shape changed without a step that migrates it.", from, err)
	}
	out.Raw = value
	return ""
}
