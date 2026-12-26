package provider

import (
	"context"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/terraform-plugin-framework/diag"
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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider/schemaprose"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider/schemawalk"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/schemadocs"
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
	for _, s := range schemadocs.Surfaces(ctx, New("docs")()) {
		checkDocumentedSurface(ctx, t, s, samples)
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

func checkDocumentedSurface(ctx context.Context, t *testing.T, s schemadocs.Surface, samples map[string]string) {
	prefix := s.Kind + " " + s.Name
	if strings.TrimSpace(s.Description) == "" {
		t.Errorf("%s: no description", prefix)
	}
	writer := testFactWriter(t, s.Kind)
	if s.Kind == nameResource {
		writer.guarded = s.Attributes.MapIndex(reflect.ValueOf(allowReplaceAttribute)).IsValid()
	}
	for i, m := range []reflect.Value{s.Attributes, s.Blocks} {
		attributes := map[string]reflect.Value{}
		expectedSchemaAttributes(m, "", attributes)
		for path, v := range attributes {
			scope := scopeOf(m, path, s.Kind == "resource" && i == 0)
			key := prefix + "." + path
			var expected []string
			if s.Kind != "provider" {
				expected = writer.facts(ctx, v, scope)
			}
			checkAttributeProse(ctx, t, key, v, scope, s.Kind == "provider", samples[key], expected)
			delete(samples, key)
		}
	}
}

func testFactWriter(t *testing.T, kind string) factWriter {
	t.Helper()
	var diags diag.Diagnostics
	t.Cleanup(func() {
		if diags.HasError() {
			t.Errorf("describe schema: %v", diags)
		}
	})
	return factWriter{kind: kind, diags: &diags}
}

// expectedSchemaAttributes enumerates the schema directly, independently of the renderer's walk.
func expectedSchemaAttributes(m reflect.Value, prefix string, out map[string]reflect.Value) {
	if !m.IsValid() {
		return
	}
	for _, key := range m.MapKeys() {
		v, ok := concreteSchemaValue(m.MapIndex(key))
		if !ok {
			continue
		}
		path := prefix + key.String()
		out[path] = v
		expectedSchemaChildren(v, path, out)
	}
}

func concreteSchemaValue(v reflect.Value) (reflect.Value, bool) {
	for v.IsValid() && (v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer) {
		v = v.Elem()
	}
	return v, v.IsValid() && v.Kind() == reflect.Struct
}

func expectedSchemaChildren(v reflect.Value, path string, out map[string]reflect.Value) {
	holders := []reflect.Value{v}
	if nested := v.FieldByName("NestedObject"); nested.IsValid() {
		holders = append(holders, nested)
	}
	for _, holder := range holders {
		for _, name := range []string{"Attributes", "Blocks"} {
			if nested := holder.FieldByName(name); nested.IsValid() {
				expectedSchemaAttributes(nested, path+".", out)
			}
		}
	}
}

func TestReviewWebhookPageIncludesSchemaFacts(t *testing.T) {
	page, err := os.ReadFile("../../docs/data-sources/webhook_subscription.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(page), "**Constraints:** Must be a lower-case UUID.") {
		t.Error("checked-in webhook data-source page omits the generated UUID constraint")
	}
}

var unreadableConstraint = regexp.MustCompile(`\b1 elements\b| \+ |satisfy all validations|-1\.5h`)

func checkAttributeProse(ctx context.Context, t *testing.T, key string, v reflect.Value, scope scopeRole, providerConfig bool, want string, expectedFacts []string) {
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
	replacement := testFactWriter(t, "").replacementSentence(ctx, v, scope)
	if problem := proseProblem(doc, replacement); problem != "" {
		t.Errorf("%s: %s", key, problem)
	}
	if want != "" && !strings.Contains(doc, want) {
		t.Errorf("%s: missing %q", key, want)
	}
	if problem := renderedDefaultProblem(ctx, key, v, providerConfig, doc); problem != "" {
		t.Error(problem)
	}
	for _, fact := range expectedFacts {
		if !strings.Contains(doc, fact) {
			t.Errorf("%s: missing generated fact %q", key, fact)
		}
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
	registered := schemadocs.RegisteredPages(t.Context(), New("docs")())
	extra := relatedPagesForTest(t)
	for page := range extra {
		if _, ok := registered[page]; !ok {
			t.Errorf("%s: listed in relatedPages, and nothing registers it", page)
		}
	}
	for page := range registered {
		links := schemadocs.RelatedLinks(page, registered, extra[page])
		if len(links) == 0 {
			t.Errorf("%s: links to nothing related", page)
		}
		for _, l := range links {
			if _, ok := registered[l.Page]; !ok {
				t.Errorf("%s: links to %s, and nothing registers it", page, l.Page)
			}
		}
	}
}

func TestClusterEmptyPoolAdviceMatchesScaleBehavior(t *testing.T) {
	page := pageSections(t)["resources/"+clusterResourceSuffix]
	r := withMeta(&clusterResource{}, &Meta{apiVersion: "v1.3.1"})
	warning := r.emptyPoolScaleAdvice("worker")
	for name, text := range map[string]string{"registry page": page, "plan warning": warning} {
		for _, want := range []string{"last read reports zero", "replace the whole cluster", "positive", "destroys the cluster and its workloads"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s doesn't state %q", name, want)
			}
		}
		if strings.Contains(text, "recreate the pool") {
			t.Errorf("%s advises pool recreation that Terraform can't perform", name)
		}
		if strings.Contains(text, "If an existing pool was omitted") {
			t.Errorf("%s limits the replacement remedy to an omitted pool instead of the blocked pool: %s", name, text)
		}
	}
	checkedIn, err := os.ReadFile("../../docs/resources/kubernetes_cluster.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(checkedIn), "replace the whole cluster") || strings.Contains(string(checkedIn), "recreate the pool") {
		t.Error("checked-in cluster page does not give the whole-cluster replacement remedy")
	}
	if !strings.Contains(page, "Set a positive count when creating the cluster") {
		t.Error("registry page dropped the positive-count creation advice")
	}
	if got := emptyPoolsGrowing(map[string]int{"worker": 1}, map[string]int{}); !slices.Equal(got, []string{"worker"}) {
		t.Errorf("expected the guard to block growth without a confirmed count for worker, got %v", got)
	}
}

func checkTimeoutExample(t *testing.T, s schemadocs.Surface, rendered string) {
	t.Helper()
	_, section, _ := strings.Cut(rendered, "## Timeouts\n")
	_, example, _ := strings.Cut(section, "```terraform\n")
	src, _, closed := strings.Cut(example, "\n```")
	if !closed {
		t.Fatal("Missing Terraform example in the Timeouts section")
	}
	body := timeoutExampleBody(t, s, src)
	for _, problem := range checkBody(body, s.Attributes, s.Blocks, false) {
		t.Errorf("%s%s", s.Name, problem)
	}
	for name, attr := range body.Attributes {
		if len(attr.Expr.Variables()) != 0 {
			t.Errorf("%s depends on a reference outside the example", name)
		}
	}
	if s.Page == "resources/network" {
		fabrics := 0
		for _, name := range []string{"evpn", "infiniband", "nvlink"} {
			if body.Attributes[name] != nil {
				fabrics++
			}
		}
		if fabrics != 1 {
			t.Error("The network example must select exactly one fabric")
		}
	}
}

func timeoutExampleBody(t *testing.T, s schemadocs.Surface, src string) *hclsyntax.Body {
	t.Helper()
	file, diags := hclsyntax.ParseConfig([]byte(src), s.Page+".tf", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}
	root, ok := file.Body.(*hclsyntax.Body)
	if !ok || len(root.Blocks) != 1 {
		t.Fatalf("Expected one block for %s", s.Name)
	}
	block := root.Blocks[0]
	if block.Type != blockType(s.Kind) || len(block.Labels) != 2 || block.Labels[0] != s.Name {
		t.Fatalf("Expected a %s block for %s", blockType(s.Kind), s.Name)
	}
	body := block.Body
	if s.Kind == nameAction {
		if len(body.Blocks) != 1 || body.Blocks[0].Type != "config" || len(body.Attributes) != 0 {
			t.Fatal("Put the action arguments and timeouts in one config block")
		}
		body = body.Blocks[0].Body
	}
	if len(body.Blocks) != 1 || body.Blocks[0].Type != "timeouts" {
		t.Fatal("Expected one timeouts block")
	}
	return body
}

func TestEveryTimeoutsBlockGetsASection(t *testing.T) {
	ctx := context.Background()
	sections := pageSections(t)
	withBlock := 0
	for page, s := range schemadocs.RegisteredPages(ctx, New("docs")()) {
		ops := schemaTimeoutsForTest(t, s)
		got := sections[page]
		if strings.Contains(got, "## Timeouts\n") != (len(ops) != 0) {
			t.Errorf("%s: Timeouts section and timeouts block disagree", page)
		}
		if len(ops) == 0 {
			continue
		}
		withBlock++
		checkDocumentedTimeoutDefaults(t, page, got, s, ops)
		t.Run(page, func(t *testing.T) {
			checkTimeoutExample(t, s, got)
		})
	}
	if withBlock < 10 {
		t.Fatalf("only %d surfaces have a timeouts block", withBlock)
	}
}

func TestDeleteRetryDocumentationNamesTheDestroyCommand(t *testing.T) {
	ctx := context.Background()
	var cluster resource.SchemaResponse
	(&clusterResource{}).Schema(ctx, resource.SchemaRequest{}, &cluster)
	for name, text := range map[string]string{
		"resource description": cluster.Schema.MarkdownDescription,
		"timeouts section":     pageSections(t)["resources/"+clusterResourceSuffix],
	} {
		if !strings.Contains(text, "next `terraform destroy` waits for the same delete") {
			t.Errorf("%s doesn't explain how to retry the destroy:\n%s", name, text)
		}
	}
}

const (
	forcesReplacementMarker   = "**Forces replacement**"
	canForceReplacementMarker = "**Can force replacement**"
)

type documentedTimeout struct {
	name string
	long bool
}

func pageSections(t *testing.T) map[string]string {
	t.Helper()
	sections, err := schemadocs.PageSections(t.Context(), New("docs")(), os.DirFS("../../templates/_partials"), timeoutProse(false))
	if err != nil {
		t.Fatal(err)
	}
	return sections
}

func relatedPagesForTest(t *testing.T) map[string][]schemadocs.RelatedLink {
	t.Helper()
	links, err := schemadocs.ReadRelatedPages(os.DirFS("../../templates/_partials"))
	if err != nil {
		t.Fatal(err)
	}
	return links
}

func schemaTimeoutsForTest(t *testing.T, s schemadocs.Surface) []documentedTimeout {
	block := timeoutBlock(s.Blocks)
	if !block.IsValid() {
		return nil
	}
	attrs := block.FieldByName("Attributes")
	longSentence, err := schemaprose.Render("timeout-long-default", timeoutProse(true))
	if err != nil {
		t.Fatal(err)
	}
	var ops []documentedTimeout
	for it := attrs.MapRange(); it.Next(); {
		op := schemawalk.Concrete(it.Value())
		ops = append(ops, documentedTimeout{
			name: it.Key().String(),
			long: strings.Contains(op.FieldByName("MarkdownDescription").String(), longSentence),
		})
	}
	return ops
}

func TestShortDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{30 * time.Minute: "30m", time.Hour: "1h", 90 * time.Minute: "1h30m", 45 * time.Second: "45s"} {
		if got := schemaprose.ShortDuration(d); got != want {
			t.Errorf("schemaprose.ShortDuration(%s) = %s, want %s", d, got, want)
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

func checkDocumentedTimeoutDefaults(t *testing.T, page, got string, s schemadocs.Surface, ops []documentedTimeout) {
	t.Helper()
	hardware := s.Kind == "resource" &&
		(s.Name == ResourceName(clusterResourceSuffix) || s.Name == ResourceName(instanceGroupResourceSuffix))
	for _, op := range ops {
		def := DefaultOperationTimeout
		if hardware && (op.name == "create" || op.name == "delete") {
			def = DefaultLongOperationTimeout
		}
		if want := "- `" + op.name + "` (default `" + schemaprose.ShortDuration(def) + "`)"; !strings.Contains(got, want) {
			t.Errorf("%s: Timeouts section doesn't contain %q", page, want)
		}
		foundExample := false
		for _, line := range strings.Split(got, "\n") {
			fields := strings.Fields(line)
			foundExample = foundExample || len(fields) == 3 && fields[0] == op.name && fields[1] == "=" && fields[2] == strconv.Quote(schemaprose.ShortDuration(def))
		}
		if !foundExample {
			t.Errorf("%s: timeout example doesn't set %q to its default, %s", page, op.name, schemaprose.ShortDuration(def))
		}
	}
}
