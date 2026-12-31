package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// NodeLabels declares `maxProperties: 64`, which the generator doesn't emit.
const nodeLabelsMaxProperties = 64

var (
	nodeLabelKeyPattern   = regexp.MustCompile(k0rdent.NodeTaintKeyPattern)
	nodeLabelValuePattern = regexp.MustCompile(k0rdent.NodeLabelsValuePattern)
	nodeTaintValuePattern = regexp.MustCompile(k0rdent.NodeTaintValuePattern)
	// NodeLabels.propertyNames: a key in these namespaces must be one a node may register with.
	kubernetesKeyPattern = regexp.MustCompile(`^([^/]*\.)?(kubernetes\.io|k8s\.io)/`)
	kubeletKeyPattern    = regexp.MustCompile(`^([^/]*\.)?(kubelet|node)\.kubernetes\.io/`)
	wellKnownKeyPattern  = regexp.MustCompile(`^(kubernetes\.io/(hostname|os|arch)|beta\.kubernetes\.io/(os|arch|instance-type)|` +
		`topology\.kubernetes\.io/(zone|region)|failure-domain\.beta\.kubernetes\.io/(zone|region))$`)
)

const (
	invalidLabelKey = "Invalid node label key"
	invalidTaintKey = "Invalid node taint key"
)

const keySyntax = "Use Kubernetes label key syntax. An optional prefix is a DNS subdomain of at most 253 characters, then `/`. " +
	"The name is 1 to 63 letters, digits, `-`, `_` or `.`, starting and ending with a letter or digit."

const valueSyntax = "Use at most 63 letters, digits, `-`, `_` or `.`, starting and ending with a letter or digit, or leave it empty."

func qualifiedKeyProblem(key string) string {
	prefix, _, hasPrefix := strings.Cut(key, "/")
	if len(key) > k0rdent.NodeTaintKeyMaxLength || !nodeLabelKeyPattern.MatchString(key) || hasPrefix && len(prefix) > 253 {
		return keySyntax
	}
	return ""
}

func labelKeyProblem(key string) string {
	if machineReservedLabel(key) {
		return "The platform reserves this key on the pool's machines."
	}
	if kubernetesKeyPattern.MatchString(key) && !kubeletKeyPattern.MatchString(key) && !wellKnownKeyPattern.MatchString(key) {
		return "A node can't register with this key, so it would never join. In the `kubernetes.io` and `k8s.io` namespaces, " +
			"use a key in `node.kubernetes.io` or `kubelet.kubernetes.io`, or a well-known one such as `topology.kubernetes.io/zone`."
	}
	return ""
}

func taintKeyProblem(key string) string {
	if machineReservedTaint(key) {
		return "Kubernetes and the platform's node management set this taint themselves."
	}
	return ""
}

// machineReservedLabel reports a label key the platform reserves on a pool's machines.
func machineReservedLabel(key string) bool {
	return strings.HasPrefix(key, "cluster.x-k8s.io/") || strings.HasPrefix(key, "topology.cluster.x-k8s.io/") ||
		key == "machine-template-hash" || key == "ufo.mirantis.com/networkbundle"
}

// machineReservedTaint reports a taint key that Kubernetes or the platform's
// node management sets on a pool's machines.
func machineReservedTaint(key string) bool {
	switch {
	case key == "node.kubernetes.io/out-of-service":
		return false
	case strings.HasPrefix(key, "node.kubernetes.io/"), strings.HasPrefix(key, "node.cloudprovider.kubernetes.io/"):
		return true
	}
	return key == "node-role.kubernetes.io/master" || key == "node.cluster.x-k8s.io/uninitialized" || key == "node.cluster.x-k8s.io/outdated-revision"
}

func reservedKeyIn(m poolMetadata) (field, key string) {
	for _, k := range sortedKeys(derefMap(m.labels)) {
		if machineReservedLabel(k) {
			return nameLabels, k
		}
	}
	for _, t := range derefOrNil(m.taints) {
		if machineReservedTaint(t.Key) {
			return nameTaints, t.Key
		}
	}
	return "", ""
}

// labelValuesSet refuses a null label value, which the platform refuses
// and the provider can't send.
type labelValuesSet struct{ described }

func (labelValuesSet) ValidateMap(_ context.Context, req validator.MapRequest, resp *validator.MapResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	refuseNullValues(req, resp, "Null node label value", "Label")
}

type labelKeys struct{ described }

func (labelKeys) ValidateMap(_ context.Context, req validator.MapRequest, resp *validator.MapResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	for _, key := range sortedKeys(req.ConfigValue.Elements()) {
		if problem := qualifiedKeyProblem(key); problem != "" {
			resp.Diagnostics.AddAttributeError(req.Path.AtMapKey(key), invalidLabelKey, fmt.Sprintf("%q: %s", key, problem))
		}
	}
}

// uniqueTaints refuses two taints with one key and effect: Kubernetes
// refuses a node that repeats one.
type uniqueTaints struct{ described }

func (uniqueTaints) ValidateList(ctx context.Context, req validator.ListRequest, resp *validator.ListResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	var taints []nodeTaintModel
	if req.ConfigValue.ElementsAs(ctx, &taints, false).HasError() {
		return
	}
	seen := make(map[[2]string]bool, len(taints))
	for i, taint := range taints {
		if taint.Key.IsUnknown() || taint.Effect.IsUnknown() || taint.Key.IsNull() || taint.Effect.IsNull() {
			continue
		}
		id := [2]string{taint.Key.ValueString(), taint.Effect.ValueString()}
		if seen[id] {
			resp.Diagnostics.AddAttributeError(req.Path.AtListIndex(i), "Repeated node taint",
				fmt.Sprintf("Another taint has key %q and effect %s. A pool can hold one taint for each key and effect.", id[0], id[1]))
		}
		seen[id] = true
	}
}

func nodeLabelsAttribute() schema.MapAttribute {
	return schema.MapAttribute{
		Optional:      true,
		Computed:      true,
		ElementType:   types.StringType,
		PlanModifiers: []planmodifier.Map{mapplanmodifier.UseNonNullStateForUnknown()},
		Validators: []validator.Map{
			mapvalidator.SizeAtMost(nodeLabelsMaxProperties),
			labelKeys{described("each key uses Kubernetes label key syntax")},
			labelValuesSet{described("no value is null")},
			describedMap{mapvalidator.ValueStringsAre(
				stringvalidator.LengthAtMost(k0rdent.NodeLabelsValueMaxLength),
				stringvalidator.RegexMatches(nodeLabelValuePattern, valueSyntax),
			), "each value uses Kubernetes label value syntax"},
		},
		MarkdownDescription: "Kubernetes labels this worker pool's nodes register with. " +
			"Left out, the provider sends none and reads the pool's labels without planning a change. " +
			"A new cluster's pool then takes its ClusterType's defaults, and a cluster that the apply takes over keeps its own. " +
			"Set, Terraform owns the pool's whole set, and `{}` removes them all. " +
			"Removing the argument leaves the labels as they are. " +
			"A change is made in place. " +
			"A key that's reserved for the platform, or that a node can't register with, is refused. " +
			"See [Pool labels and taints](#pool-labels-and-taints). " +
			"Labels require a ClusterTemplate built with the `cluster-nico` chart 0.11.2 or later.",
	}
}

func nodeTaintsAttribute() schema.ListNestedAttribute {
	return schema.ListNestedAttribute{
		Optional: true,
		Validators: []validator.List{
			listvalidator.SizeAtMost(k0rdent.ClusterNodePoolCreateRequestTaintsMaxItems),
			uniqueTaints{described("each key and effect pair appears once")},
		},
		MarkdownDescription: "Kubernetes taints this worker pool's nodes register with. " +
			"Left out, the provider sends none and the pool keeps the taints it has, which `effective_taints` reports. " +
			"A new cluster's pool then takes its ClusterType's defaults, and a cluster that the apply takes over keeps its own. " +
			"Set, Terraform owns the pool's whole set, and `[]` removes them all. " +
			"Removing the argument after setting it removes them all too, and so does removing the pool's entry or the whole `node_pool`. " +
			"Import leaves it null. " +
			"A change is made in place. The platform reports taints sorted by key and effect. " +
			"Reordering them in the configuration plans an update that sends nothing. " +
			"If a controller or `kubectl` removes one from a node, the plan stays empty. The provider doesn't send it again until you change this set. " +
			"The taint can still come back on that node, because the pool's set still has it, and nodes that join later start with it. " +
			"No argument limits a taint to a node's start. " +
			"See [Pool labels and taints](#pool-labels-and-taints).",
		NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
			nameTaintKey: schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Taint key, in Kubernetes label key syntax. A key that Kubernetes or the platform sets itself is refused.",
				Validators: []validator.String{
					stringvalidator.LengthAtMost(k0rdent.NodeTaintKeyMaxLength),
					stringvalidator.RegexMatches(nodeLabelKeyPattern, keySyntax),
					stringCheck{described("keeps an optional prefix within 253 characters"), func(raw string) (string, string) {
						if problem := qualifiedKeyProblem(raw); problem != "" {
							return invalidTaintKey, fmt.Sprintf("%q: %s", raw, problem)
						}
						return "", ""
					}},
				},
			},
			nameTaintValue: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Taint value. Leave it out for a taint with no value.",
				Validators: []validator.String{
					stringvalidator.LengthAtMost(k0rdent.NodeTaintValueMaxLength),
					stringvalidator.RegexMatches(nodeTaintValuePattern, valueSyntax),
				},
			},
			nameTaintEffect: schema.StringAttribute{
				Required: true,
				MarkdownDescription: "What happens to pods that don't tolerate this taint: " +
					"`NoSchedule`, `PreferNoSchedule` or `NoExecute`.",
				Validators: []validator.String{stringvalidator.OneOf(
					string(k0rdent.NodeTaintEffectNoSchedule), string(k0rdent.NodeTaintEffectPreferNoSchedule),
					string(k0rdent.NodeTaintEffectNoExecute))},
			},
		}},
	}
}
