package provider

import (
	"context"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/dynamicplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/float32planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/float64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int32planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/numberplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestEveryAttributeDescriptionStatesItsSchema(t *testing.T) {
	ctx := context.Background()
	samples := map[string]string{
		"resource k0rdent_webhook_subscription.url":                "**Forces replacement**.",
		"resource k0rdent_kubernetes_cluster.cluster_type":         "**Can force replacement** (needs `allow_replace = true`):",
		"resource k0rdent_kubernetes_cluster.create_token":         "**Write-only:** Terraform sends it to the provider and never writes it to plan or state.",
		"resource k0rdent_kubernetes_cluster.node_pool.node_count": "**Constraints:** Value must be at least 0.",
		"resource k0rdent_subnet.allocate_gateway":                 "Defaults to `false`.",
		"ephemeral resource k0rdent_cluster_kubeconfig.raw":        "**Sensitive:** Terraform hides it in output, and an ephemeral resource's values are never written to plan or state.",
	}
	for _, s := range docSurfaces(ctx) {
		prefix := s.kind + " " + s.name
		if strings.TrimSpace(s.doc) == "" {
			t.Errorf("%s: no description", prefix)
		}
		for i, m := range []reflect.Value{s.attributes, s.blocks} {
			walkSchema(m, "", func(path string, v reflect.Value) reflect.Value {
				scope := scopeOf(m, path, s.kind == "resource" && i == 0)
				key := prefix + "." + path
				checkAttributeProse(ctx, t, key, v, scope, s.kind == "provider", samples[key])
				delete(samples, key)
				return reflect.Value{}
			})
		}
	}
	for key := range samples {
		t.Errorf("%s: sample attribute not found", key)
	}
}

func renderedDefaultProblem(ctx context.Context, key string, v reflect.Value, providerConfig bool, doc string) string {
	if providerConfig {
		return ""
	}
	f := v.FieldByName("Default")
	if !f.IsValid() || f.IsNil() {
		return ""
	}
	def, ok := defaultValue(ctx, v)
	if !ok {
		return key + ": schema default has no derivable sentence"
	}
	if sentence := "Defaults to " + def + "."; !strings.Contains(doc, sentence) {
		return key + ": missing rendered default " + strconv.Quote(sentence)
	}
	return ""
}

func TestRenderedDefaultChecksTheSchemaIndependently(t *testing.T) {
	v := reflect.ValueOf(struct{ Default any }{Default: struct{}{}})
	if got := renderedDefaultProblem(context.Background(), "resource k0rdent_file_store.consumers.access_level", v, false, ""); got == "" {
		t.Fatal("a non-nil schema default with no derivable sentence was accepted")
	}
}

var unreadableConstraint = regexp.MustCompile(`\b1 elements\b| \+ |satisfy all validations|-1\.5h`)

func checkAttributeProse(ctx context.Context, t *testing.T, key string, v reflect.Value, scope scopeRole, providerConfig bool, want string) {
	t.Helper()
	d, ok := v.Interface().(interface {
		GetMarkdownDescription() string
		GetDescription() string
	})
	if !ok {
		t.Fatalf("%s: %T has no description", key, v.Interface())
	}
	doc := d.GetMarkdownDescription()
	if doc == "" {
		doc = d.GetDescription()
	}
	if problem := proseProblem(doc, (factWriter{}).replacementSentence(ctx, v, scope)); problem != "" {
		t.Errorf("%s: %s", key, problem)
	}
	if want != "" && !strings.Contains(doc, want) {
		t.Errorf("%s: missing %q", key, want)
	}
	if problem := renderedDefaultProblem(ctx, key, v, providerConfig, doc); problem != "" {
		t.Error(problem)
	}
	for _, limit := range validatorDescriptions(ctx, v) {
		if unreadableConstraint.MatchString(limit) {
			t.Errorf("%s: %q", key, limit)
		}
		// Provider configuration has no fact pass.
		if providerConfig && !strings.Contains(strings.ToLower(doc), strings.ToLower(strings.TrimSuffix(limit, "."))) {
			t.Errorf("%s: its description doesn't state the validator's limit %q", key, limit)
		}
	}
}

var (
	deniesReplacement = regexp.MustCompile(`(?i)\b(never|doesn't|does not|won't|will not|can't|cannot)\s+(force|replace|be replaced)`)
	claimsAlways      = regexp.MustCompile(`(?i)\bimmutable\b|\bcan(not|'t)\s+(be\s+)?change`)
	claimsReplacement = regexp.MustCompile(`(?i)\bforces? replacement|\breplaces (it|the)\b`)
)

func proseProblem(doc, replacement string) string {
	for _, marker := range []string{forcesReplacementMarker, canForceReplacementMarker, "**Constraints:**", "Defaults to `", "**Sensitive:**", "**Write-only:**"} {
		doc, _, _ = strings.Cut(doc, marker)
	}
	if len(strings.Fields(doc)) < 3 {
		return "description is too short to say what it is for"
	}
	denies, always := deniesReplacement.MatchString(doc), claimsAlways.MatchString(doc)
	switch {
	case strings.HasPrefix(replacement, forcesReplacementMarker) && denies:
		return "forces replacement, and its prose says it doesn't"
	case strings.HasPrefix(replacement, canForceReplacementMarker) && (denies || always):
		return "replaces only sometimes, and its prose says always or never"
	case replacement == "" && (always || claimsReplacement.MatchString(doc)):
		return "changes in place, and its prose says it replaces"
	}
	return ""
}

func TestVPCSecurityGroupsDescriptionCoversAnInitiallyEmptyBinding(t *testing.T) {
	doc := vpcEntryAttributes()[nameSecurityGroups].GetMarkdownDescription()
	for _, want := range []string{"no subnet prefixes", "more than 16", "no default group", "starts with an empty binding"} {
		if !strings.Contains(doc, want) {
			t.Errorf("security_groups description lacks %q: %s", want, doc)
		}
	}
}

func TestMisleadingOrBareDescriptionsFail(t *testing.T) {
	for _, tc := range []struct{ doc, fact, want string }{
		{"The pool to draw from. Changing it never forces replacement.", forcesReplacementMarker, "its prose says it doesn't"},
		{"Users on every host. Immutable.", canForceReplacementMarker, "says always or never"},
		{"Human-friendly name. Immutable once set.", "", "its prose says it replaces"},
		{"Id.", "", "too short"},
	} {
		if got := proseProblem(tc.doc+" "+tc.fact, tc.fact); !strings.Contains(got, tc.want) {
			t.Errorf("%q: want %q, got %q", tc.doc, tc.want, got)
		}
	}
}

func TestEveryPageLinksItsRelated(t *testing.T) {
	registered := registeredDocPages(context.Background())
	for page := range relatedPages {
		if _, ok := registered[page]; !ok {
			t.Errorf("%s: listed in relatedPages, and nothing registers it", page)
		}
	}
	for page := range registered {
		links := relatedLinks(page, registered)
		if len(links) == 0 {
			t.Errorf("%s: links to nothing related", page)
		}
		for _, l := range links {
			if _, ok := registered[l.page]; !ok {
				t.Errorf("%s: links to %s, and nothing registers it", page, l.page)
			}
		}
	}
}

func TestEveryTimeoutsBlockGetsASection(t *testing.T) {
	ctx := context.Background()
	sections := PageSections(ctx)
	withBlock := 0
	for page, s := range registeredDocPages(ctx) {
		ops := documentedTimeouts(s)
		got := sections[page]
		if strings.Contains(got, "## Timeouts\n") != (len(ops) != 0) {
			t.Errorf("%s: Timeouts section and timeouts block disagree", page)
		}
		if len(ops) == 0 {
			continue
		}
		withBlock++
		checkDocumentedTimeoutDefaults(t, page, got, s, ops)
	}
	if withBlock < 10 {
		t.Fatalf("only %d surfaces have a timeouts block", withBlock)
	}
}

func TestShortDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{30 * time.Minute: "30m", time.Hour: "1h", 90 * time.Minute: "1h30m", 45 * time.Second: "45s"} {
		if got := shortDuration(d); got != want {
			t.Errorf("shortDuration(%s) = %s, want %s", d, got, want)
		}
	}
}

// A change to this framework text would label unconditional replacements as conditional.
func TestRequiresReplaceDescriptionIsTheFrameworks(t *testing.T) {
	ctx := context.Background()
	for name, m := range map[string]describer{
		"bool":    boolplanmodifier.RequiresReplace(),
		"dynamic": dynamicplanmodifier.RequiresReplace(),
		"float32": float32planmodifier.RequiresReplace(),
		"float64": float64planmodifier.RequiresReplace(),
		"int32":   int32planmodifier.RequiresReplace(),
		"int64":   int64planmodifier.RequiresReplace(),
		"list":    listplanmodifier.RequiresReplace(),
		"map":     mapplanmodifier.RequiresReplace(),
		"number":  numberplanmodifier.RequiresReplace(),
		"object":  objectplanmodifier.RequiresReplace(),
		"set":     setplanmodifier.RequiresReplace(),
		"string":  stringplanmodifier.RequiresReplace(),
	} {
		if got := m.MarkdownDescription(ctx); got != requiresReplaceDescription {
			t.Errorf("%splanmodifier.RequiresReplace describes itself as %q, not %q", name, got, requiresReplaceDescription)
		}
	}
}

func TestTimeoutsRefuseNonPositiveDurations(t *testing.T) {
	ctx := context.Background()
	var sr resource.SchemaResponse
	newSubnetResource().Schema(ctx, resource.SchemaRequest{}, &sr)
	block, ok := sr.Schema.Blocks["timeouts"].(schema.SingleNestedBlock)
	if !ok {
		t.Fatal("subnet's timeouts block isn't a SingleNestedBlock")
	}
	create, ok := block.Attributes["create"].(schema.StringAttribute)
	if !ok {
		t.Fatal("subnet's create timeout isn't a StringAttribute")
	}
	for value, wantError := range map[string]bool{"45m": false, "2h30m": false, "0s": true, "-1h": true, "soon": true} {
		var resp validator.StringResponse
		for _, v := range create.Validators {
			v.ValidateString(ctx, validator.StringRequest{
				Path: path.Root("timeouts").AtName("create"), ConfigValue: types.StringValue(value),
			}, &resp)
		}
		if resp.Diagnostics.HasError() != wantError {
			t.Errorf("timeouts.create = %q: error %v, want %v (%v)", value, resp.Diagnostics.HasError(), wantError, resp.Diagnostics)
		}
	}
}

func checkDocumentedTimeoutDefaults(t *testing.T, page, got string, s docSurface, ops []documentedTimeout) {
	t.Helper()
	hardware := s.kind == "resource" &&
		(s.name == ResourceName(clusterResourceSuffix) || s.name == ResourceName(instanceGroupResourceSuffix))
	for _, op := range ops {
		def := DefaultOperationTimeout
		if hardware && (op.name == "create" || op.name == "delete") {
			def = DefaultLongOperationTimeout
		}
		if want := "- `" + op.name + "` (default `" + shortDuration(def) + "`)"; !strings.Contains(got, want) {
			t.Errorf("%s: Timeouts section doesn't contain %q", page, want)
		}
	}
}
