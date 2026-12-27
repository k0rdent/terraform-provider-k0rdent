package testmatrix

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// bindingServer answers like a resource with no id attribute, such as the
// VPC security groups binding: its objects are told apart by vpc, project and
// region. secret_wo is write-only, and label changes in place. With replace, a
// change of security_groups replaces it. A plan to attach "bad" fails.
type bindingServer struct {
	server
	replace             bool
	applyError, partial bool
	plannedPrivate      []byte
	applyWarning        string
}

const bindingType = "test_binding"

var bindingSchema = &tfprotov6.Schema{Block: &tfprotov6.SchemaBlock{Attributes: []*tfprotov6.SchemaAttribute{
	{Name: "vpc", Type: tftypes.String, Required: true},
	{Name: "project", Type: tftypes.String, Optional: true, Computed: true},
	{Name: "region", Type: tftypes.String, Optional: true, Computed: true},
	{Name: "security_groups", Type: tftypes.Set{ElementType: tftypes.String}, Required: true},
	{Name: "secret_wo", Type: tftypes.String, Optional: true, WriteOnly: true},
	{Name: "label", Type: tftypes.String, Optional: true},
}}}

func (bindingServer) GetProviderSchema(context.Context, *tfprotov6.GetProviderSchemaRequest) (*tfprotov6.GetProviderSchemaResponse, error) {
	return &tfprotov6.GetProviderSchemaResponse{ResourceSchemas: map[string]*tfprotov6.Schema{bindingType: bindingSchema}}, nil
}

func (bindingServer) GetResourceIdentitySchemas(context.Context, *tfprotov6.GetResourceIdentitySchemasRequest) (*tfprotov6.GetResourceIdentitySchemasResponse, error) {
	return &tfprotov6.GetResourceIdentitySchemasResponse{IdentitySchemas: map[string]*tfprotov6.ResourceIdentitySchema{
		bindingType: {IdentityAttributes: []*tfprotov6.ResourceIdentitySchemaAttribute{
			{Name: "vpc", Type: tftypes.String, RequiredForImport: true},
			{Name: "project", Type: tftypes.String, OptionalForImport: true},
			{Name: "region", Type: tftypes.String, OptionalForImport: true},
		}},
	}}, nil
}

func (bindingServer) ImportResourceState(_ context.Context, req *tfprotov6.ImportResourceStateRequest) (*tfprotov6.ImportResourceStateResponse, error) {
	state, err := bindingValue(req.ID, "", "default", "")
	if err != nil {
		return nil, err
	}
	return &tfprotov6.ImportResourceStateResponse{ImportedResources: []*tfprotov6.ImportedResource{{TypeName: req.TypeName, State: &state}}}, nil
}

func (bindingServer) ReadResource(_ context.Context, req *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
	return &tfprotov6.ReadResourceResponse{NewState: req.CurrentState}, nil
}

func (b bindingServer) PlanResourceChange(_ context.Context, req *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	bad, err := bindingValue("vpc-a", "", "bad", "")
	if err != nil {
		return nil, err
	}
	resp := &tfprotov6.PlanResourceChangeResponse{PlannedState: req.ProposedNewState, PlannedPrivate: b.plannedPrivate}
	if b.replace {
		resp.RequiresReplace = []*tftypes.AttributePath{tftypes.NewAttributePath().WithAttributeName("security_groups")}
	}
	if bytes.Equal(req.ProposedNewState.MsgPack, bad.MsgPack) {
		resp.Diagnostics = []*tfprotov6.Diagnostic{{Severity: tfprotov6.DiagnosticSeverityError, Summary: "bad"}}
	}
	return resp, nil
}

func (b bindingServer) ApplyResourceChange(_ context.Context, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	if b.applyError {
		newState := req.PriorState
		if b.partial {
			newState = req.PlannedState
		}
		return &tfprotov6.ApplyResourceChangeResponse{NewState: newState,
			Diagnostics: []*tfprotov6.Diagnostic{{Severity: tfprotov6.DiagnosticSeverityError, Summary: "apply failed"}}}, nil
	}
	resp := &tfprotov6.ApplyResourceChangeResponse{NewState: req.PlannedState}
	if b.applyWarning != "" {
		resp.Diagnostics = []*tfprotov6.Diagnostic{{Severity: tfprotov6.DiagnosticSeverityWarning, Summary: "kept failed cluster", Detail: b.applyWarning}}
	}
	return resp, nil
}

// binding is the binding on vpc with group attached, and secret as its
// write-only value when it's a configuration.
func binding(t *testing.T, vpc, secret, group string) *tfprotov6.DynamicValue {
	t.Helper()
	return labelled(t, vpc, secret, group, "")
}

// labelled is binding with label set, when it isn't empty.
func labelled(t *testing.T, vpc, secret, group, label string) *tfprotov6.DynamicValue {
	t.Helper()
	dv, err := bindingValue(vpc, secret, group, label)
	if err != nil {
		t.Fatal(err)
	}
	return &dv
}

func bindingValue(vpc, secret, group, label string) (tfprotov6.DynamicValue, error) {
	typ := bindingSchema.ValueType()
	str := func(s string) tftypes.Value {
		if s == "" {
			return tftypes.NewValue(tftypes.String, nil)
		}
		return tftypes.NewValue(tftypes.String, s)
	}
	return tfprotov6.NewDynamicValue(typ, tftypes.NewValue(typ, map[string]tftypes.Value{
		"vpc":     tftypes.NewValue(tftypes.String, vpc),
		"project": tftypes.NewValue(tftypes.String, "p"),
		"region":  tftypes.NewValue(tftypes.String, "r"),
		"security_groups": tftypes.NewValue(tftypes.Set{ElementType: tftypes.String}, []tftypes.Value{
			tftypes.NewValue(tftypes.String, group),
		}),
		"secret_wo": str(secret),
		"label":     str(label),
	}))
}

// command is one recorder around bindingServer: one Terraform command.
type command struct {
	t *testing.T
	s tfprotov6.ProviderServer
}

func start(t *testing.T, file string) command {
	t.Helper()
	return startWith(t, file, bindingServer{})
}

func startWith(t *testing.T, file string, b bindingServer) command {
	t.Helper()
	s, err := Wrap(b, file, "TestBindings", "")
	if err != nil {
		t.Fatal(err)
	}
	return command{t, s}
}

func TestMainInstallsPlannedPrivateTokenGuard(t *testing.T) {
	source, err := os.ReadFile("../../testmatrix_enabled.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(source), "os.Getenv(testmatrix.RejectPlannedPrivateTokenEnv)") {
		t.Fatal("the provider's no-matrix path doesn't install the planned-private token guard")
	}
}

func TestPlanRejectsConfiguredTokenInPrivate(t *testing.T) {
	const token = "synthetic-planned-private-token"
	t.Setenv("K0RDENT_TEST_REJECT_PLANNED_PRIVATE_TOKEN", token)
	private, err := json.Marshal(map[string][]byte{"cluster_create": []byte(`{"token":"` + token + `"}`)})
	if err != nil {
		t.Fatal(err)
	}
	c := startWith(t, filepath.Join(t.TempDir(), "record.jsonl"), bindingServer{plannedPrivate: private})
	_, err = c.s.PlanResourceChange(context.Background(), &tfprotov6.PlanResourceChangeRequest{
		TypeName:         bindingType,
		PriorState:       binding(t, "vpc-a", "", "default"),
		ProposedNewState: binding(t, "vpc-a", "", "default"),
		Config:           binding(t, "vpc-a", "", "default"),
	})
	if err == nil {
		t.Fatal("a plan response carrying the configured create token in provider-private data was accepted")
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("planned-private finding repeated the token: %v", err)
	}
}

func TestPlanRejectsTokenInPrivateWithoutRecorder(t *testing.T) {
	const token = "synthetic-unrecorded-private-token"
	private, err := json.Marshal(map[string][]byte{"cluster_create": []byte(`{"token":"` + token + `"}`)})
	if err != nil {
		t.Fatal(err)
	}
	s, err := WrapPlannedPrivateToken(bindingServer{plannedPrivate: private}, token)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.PlanResourceChange(context.Background(), &tfprotov6.PlanResourceChangeRequest{
		TypeName:         bindingType,
		PriorState:       binding(t, "vpc-a", "", "default"),
		ProposedNewState: binding(t, "vpc-a", "", "default"),
		Config:           binding(t, "vpc-a", "", "default"),
	})
	if err == nil {
		t.Fatal("the no-recorder guard accepted provider-private token data")
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("the no-recorder finding repeated the token: %v", err)
	}
}

// Real acceptance runs serve through the guard alone, so it must keep the
// redaction boundary: a platform message quoted in a warning is raw text.
func TestPlannedPrivateTokenGuardRedactsDiagnostics(t *testing.T) {
	const secret = "guard-boundary-secret-0123456789"
	k0rdent.ResetDiagnosticSecrets()
	t.Cleanup(k0rdent.ResetDiagnosticSecrets)
	k0rdent.RegisterDiagnosticSecret(secret)
	s, err := WrapPlannedPrivateToken(bindingServer{
		applyWarning: "stateMessage: " + secret + " Bearer abcdefghijklmnopqrstuvwxyz\x1b[2J\rFAKE",
	}, "synthetic-guard-token")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := s.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName:     bindingType,
		PriorState:   binding(t, "vpc-a", "", "default"),
		PlannedState: binding(t, "vpc-a", "", "default"),
		Config:       binding(t, "vpc-a", "", "default"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Diagnostics) != 1 {
		t.Fatalf("got %d diagnostics, want the one warning", len(resp.Diagnostics))
	}
	want := `stateMessage: [REDACTED] Bearer [REDACTED]\x1b[2J\rFAKE`
	if got := resp.Diagnostics[0].Detail; got != want {
		t.Fatalf("the guard served a diagnostic past the redaction boundary:\ngot  %q\nwant %q", got, want)
	}
}

func (c command) importBinding(vpc string) {
	c.t.Helper()
	if _, err := c.s.ImportResourceState(context.Background(), &tfprotov6.ImportResourceStateRequest{TypeName: bindingType, ID: vpc}); err != nil {
		c.t.Fatal(err)
	}
}

func (c command) read(vpc string) {
	c.t.Helper()
	if _, err := c.s.ReadResource(context.Background(), &tfprotov6.ReadResourceRequest{TypeName: bindingType, CurrentState: binding(c.t, vpc, "", "default")}); err != nil {
		c.t.Fatal(err)
	}
}

// plan plans the binding on vpc, attached to default, with secret in its
// configuration and nothing to change.
func (c command) plan(vpc, secret string) {
	c.t.Helper()
	c.planGroup(vpc, secret, "default", "default")
}

// planGroup plans it with group in its configuration and planned attached.
func (c command) planGroup(vpc, secret, group, planned string) {
	c.t.Helper()
	if _, err := c.s.PlanResourceChange(context.Background(), &tfprotov6.PlanResourceChangeRequest{
		TypeName:         bindingType,
		PriorState:       binding(c.t, vpc, "", "default"),
		ProposedNewState: binding(c.t, vpc, "", planned),
		Config:           binding(c.t, vpc, secret, group),
	}); err != nil {
		c.t.Fatal(err)
	}
}

// planValues plans the binding with these prior, planned and configured
// values.
func (c command) planValues(prior, planned, config *tfprotov6.DynamicValue) {
	c.t.Helper()
	if _, err := c.s.PlanResourceChange(context.Background(), &tfprotov6.PlanResourceChangeRequest{
		TypeName:         bindingType,
		PriorState:       prior,
		ProposedNewState: planned,
		Config:           config,
	}); err != nil {
		c.t.Fatal(err)
	}
}

// apply applies a binding on vpc, attached to group, with secret.
func (c command) apply(vpc, secret, group string) {
	c.t.Helper()
	if _, err := c.s.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName:     bindingType,
		PlannedState: binding(c.t, vpc, "", group),
		Config:       binding(c.t, vpc, secret, group),
	}); err != nil {
		c.t.Fatal(err)
	}
}

// recorded finishes the record and gives its cells, as "cell path", sorted.
func recorded(t *testing.T, file string) []string {
	t.Helper()
	if err := Finish(file, true); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	}()
	var cells []string
	finished := false
	s := bufio.NewScanner(f)
	for s.Scan() {
		var l Line
		if err := json.Unmarshal(s.Bytes(), &l); err != nil {
			t.Fatal(err)
		}
		if l.Cell == CellFinished {
			finished = true
			continue
		}
		cells = append(cells, l.Cell+" "+l.Path)
	}
	if !finished {
		t.Error("the record has no finished line")
	}
	slices.Sort(cells)
	return cells
}

func expect(t *testing.T, name string, got []string, want ...string) {
	t.Helper()
	want = slices.Sorted(slices.Values(want))
	if !slices.Equal(got, want) {
		t.Errorf("%s: recorded\n  %s\nwant\n  %s", name, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

var importedBinding = []string{"import project", "import region", "import security_groups", "import vpc"}

// Two bindings imported in one plan, their calls interleaved, are two
// objects, each credited with its import.
func TestTwoObjectsWithNoIDImportedTogetherAreBothCredited(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	c := start(t, file)
	c.importBinding("vpc-a")
	c.importBinding("vpc-b")
	c.read("vpc-a")
	c.read("vpc-b")
	c.plan("vpc-a", "")
	c.plan("vpc-b", "")
	expect(t, "import", recorded(t, file), importedBinding...)

	// Nor is one binding's configuration measured against another's.
	file = filepath.Join(t.TempDir(), "record.jsonl")
	c = start(t, file)
	c.apply("vpc-a", "one", "one")
	c.apply("vpc-b", "two", "two")
	c = start(t, file)
	c.read("vpc-b")
	c.planValues(binding(t, "vpc-b", "", "two"), binding(t, "vpc-b", "", "two"), binding(t, "vpc-b", "two", "two"))
	c.read("vpc-a")
	c.planValues(binding(t, "vpc-a", "", "one"), binding(t, "vpc-a", "", "two"), binding(t, "vpc-a", "one", "two"))
	expect(t, "one object changed to the other's value", recorded(t, file), "update security_groups")
}

func TestPostApplyValueWasNotImported(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	start(t, file).importBinding("vpc-a")
	start(t, file).planGroup("vpc-a", "", "new", "new")
	start(t, file).apply("vpc-a", "", "new")
	start(t, file).planValues(binding(t, "vpc-a", "", "new"), binding(t, "vpc-a", "", "new"), binding(t, "vpc-a", "", "new"))
	got := recorded(t, file)
	if slices.Contains(got, "import security_groups") {
		t.Errorf("the value written by apply was credited as an import: %v", got)
	}
}

func TestReviewFailedApplyKeepsAttribution(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial=%v", partial), func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "record.jsonl")
			start(t, file).importBinding("vpc-a")
			c := startWith(t, file, bindingServer{applyError: true, partial: partial})
			prior := binding(c.t, "vpc-a", "", "default")
			planned := binding(c.t, "vpc-a", "", "new")
			if _, err := c.s.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
				TypeName: bindingType, PriorState: prior, PlannedState: planned, Config: planned,
			}); err != nil {
				t.Fatal(err)
			}
			if partial {
				start(t, file).planValues(planned, planned, planned)
			} else {
				start(t, file).planValues(prior, prior, prior)
			}
			got := recorded(t, file)
			if slices.Contains(got, "import security_groups") == partial {
				t.Errorf("after failed apply with partial=%v, import attribution = %v", partial, got)
			}
		})
	}
}

// A sequence of refresh-free commands still follows the import. An import
// cell observed after its first plan stays an import on the next plan too.
func TestARefreshFreeSequenceAfterImportKeepsImportAttribution(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	start(t, file).importBinding("vpc-a")
	start(t, file).plan("vpc-a", "")
	start(t, file).plan("vpc-a", "s3cret")
	want := append(slices.Clone(importedBinding), "import secret_wo")
	expect(t, "refresh-free sequence", recorded(t, file), want...)
}

// terraform-plugin-testing's generate step plans the object twice in one
// command: the copy in state, with the test's configuration, and the
// import, with the generated one, which can't hold a write-only value. In
// either order, only what the import's plan keeps is an import, and the
// copy, whose configuration didn't change, is no update.
func TestTheSameObjectPlannedTwiceInOneCommandRecordsTheSameInAnyOrder(t *testing.T) {
	fromState := func(c command) { c.read("vpc-a"); c.plan("vpc-a", "s3cret") }
	imported := func(c command) { c.importBinding("vpc-a"); c.read("vpc-a"); c.plan("vpc-a", "") }
	for name, order := range map[string][]func(command){
		"state first":  {fromState, imported},
		"import first": {imported, fromState},
	} {
		file := filepath.Join(t.TempDir(), "record.jsonl")
		start(t, file).apply("vpc-a", "s3cret", "default")
		c := start(t, file)
		for _, call := range order {
			call(c)
		}
		expect(t, name, recorded(t, file), importedBinding...)
	}
}

// The query test applies a subscription with a secret in one working
// directory, adopts it in another with generated configuration, which has
// none, then destroys it from the first, whose refresh plans it with the
// secret again. That plan changed nothing of its own configuration.
func TestAdoptingAnObjectIsNoChangeToTheConfigurationThatMadeIt(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	start(t, file).apply("vpc-a", "s3cret", "default")
	adopt := start(t, file)
	adopt.importBinding("vpc-a")
	adopt.read("vpc-a")
	adopt.plan("vpc-a", "")
	destroy := start(t, file)
	destroy.read("vpc-a")
	destroy.plan("vpc-a", "s3cret")
	expect(t, "adopted", recorded(t, file), importedBinding...)
}

// Two working directories that both hold the object each keep their own
// configuration: a plan in one is measured against that one's last. Only a
// built binary runs in its workspace, as t.Chdir has these do.
func TestEachWorkingDirectoryKeepsItsOwnConfiguration(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	a, b := t.TempDir(), t.TempDir()
	t.Chdir(a)
	start(t, file).apply("vpc-a", "one", "default")
	t.Chdir(b)
	other := start(t, file)
	other.read("vpc-a")
	other.plan("vpc-a", "two")
	t.Chdir(a)
	again := start(t, file)
	again.read("vpc-a")
	again.plan("vpc-a", "one")
	expect(t, "two directories", recorded(t, file))
}

func TestReadOnlyCommandPreservesThePreviousConfiguration(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	start(t, file).apply("vpc-a", "", "default")
	start(t, file).read("vpc-a")
	start(t, file).planGroup("vpc-a", "", "new", "new")
	expect(t, "update after a read-only command", recorded(t, file), "update security_groups")
}

// An import in another working directory isn't this one's: a plan here
// with -refresh=false doesn't follow it.
func TestAnImportInAnotherDirectoryIsNotThisOnes(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	a, b := t.TempDir(), t.TempDir()
	t.Chdir(a)
	start(t, file).apply("vpc-a", "", "default")
	t.Chdir(b)
	imp := start(t, file)
	imp.importBinding("vpc-a")
	imp.read("vpc-a")
	t.Chdir(a)
	start(t, file).plan("vpc-a", "")
	expect(t, "other directory", recorded(t, file))
}

// In process every provider runs in the test's directory, so a workspace
// named on Wrap stands for the working directory it can't see: an import
// there isn't followed by a plan in the test's other steps'.
func TestANamedWorkspaceKeepsAnImportToItself(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	start(t, file).apply("vpc-a", "", "default")
	s, err := Wrap(bindingServer{}, file, "TestBindings", "import step 1")
	if err != nil {
		t.Fatal(err)
	}
	imp := command{t, s}
	imp.importBinding("vpc-a")
	imp.read("vpc-a")
	start(t, file).plan("vpc-a", "")
	expect(t, "import step", recorded(t, file))
}

// A plan that moves an imported value doesn't keep it, so it isn't credited
// with importing it.
func TestAnImportedValueThePlanMovesIsNoImport(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	c := start(t, file)
	c.importBinding("vpc-a")
	c.read("vpc-a")
	c.planGroup("vpc-a", "", "web", "web")
	expect(t, "moved", recorded(t, file), "import project", "import region", "import vpc")
}

// A plan after an import is an import, never an update, even when its
// configuration differs from the one before.
func TestAPlanAfterAnImportIsNoUpdate(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	start(t, file).apply("vpc-a", "one", "default")
	c := start(t, file)
	c.importBinding("vpc-a")
	c.read("vpc-a")
	c.plan("vpc-a", "two")
	expect(t, "imported", recorded(t, file), append([]string{"import secret_wo"}, importedBinding...)...)
}

// A change the RequiresReplace paths cover is a replace.
func TestAChangeThatReplacesIsAReplace(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	start(t, file).apply("vpc-a", "", "default")
	startWith(t, file, bindingServer{replace: true}).planGroup("vpc-a", "", "web", "web")
	expect(t, "replace", recorded(t, file), "replace security_groups")
}

// A plan that fails, as an ExpectError step's does, credits nothing.
func TestAPlanThatFailsCreditsNothing(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	start(t, file).apply("vpc-a", "", "default")
	start(t, file).planGroup("vpc-a", "", "bad", "bad")
	expect(t, "failed", recorded(t, file))
}

// A plan is measured against the last command's configuration, not every
// earlier one: changing a value back is a change.
func TestChangingAValueBackIsAnUpdate(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	start(t, file).apply("vpc-a", "", "default")
	start(t, file).planGroup("vpc-a", "", "web", "default") // a change the plan doesn't move
	start(t, file).planGroup("vpc-a", "", "default", "web")
	expect(t, "back", recorded(t, file), "update security_groups")
}

// Only a whole run that passed ends the record with the line the check needs.
func TestRecorderWritesStayInItsRecordDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.jsonl")
	if err := os.WriteFile(outside, []byte("unrelated content"), 0o600); err != nil {
		t.Fatal(err)
	}
	name := "record.jsonl"
	if err := os.Symlink(outside, filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
	if err := appendJSON(dir, name, []any{Line{Cell: CellFinished}}); err == nil {
		t.Fatal("recorder followed a link outside its directory")
	}
	contents, err := os.ReadFile(outside)
	if err != nil || string(contents) != "unrelated content" {
		t.Fatalf("outside file changed: %q, %v", contents, err)
	}
}

func TestRecorderReadsStayInItsFactsDirectory(t *testing.T) {
	t.Parallel()
	for _, escape := range []string{"facts directory", "fact file"} {
		t.Run(escape, func(t *testing.T) {
			t.Parallel()
			file := filepath.Join(t.TempDir(), "record.jsonl")
			outside := t.TempDir()
			record := filepath.Join(outside, "fact.jsonl")
			if err := os.WriteFile(record, []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			link, target := factsDir(file), outside
			if escape == "fact file" {
				if err := os.Mkdir(factsDir(file), 0o700); err != nil {
					t.Fatal(err)
				}
				link, target = filepath.Join(factsDir(file), filepath.Base(record)), record
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if _, err := readFacts(file); err == nil {
				t.Fatal("recorder read a fact outside its directory")
			}
		})
	}
}

func TestOnlyACompleteRunIsFinished(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	start(t, file).apply("vpc-a", "", "default")
	if err := Finish(file, false); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(file)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if strings.Contains(string(b), CellFinished) {
		t.Errorf("an incomplete run's record is finished:\n%s", b)
	}
}

// A test that skipped left its cells out, so the run isn't the whole
// suite's, even though it passed: the record names the test and isn't
// finished.
func TestARunWhereATestSkippedIsNotFinished(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	start(t, file).apply("vpc-a", "", "default")
	Skipped(file, "TestQuery", "terraform 1.13.0 has no `terraform query`")
	Skipped(file, "TestQuery", "terraform 1.13.0 has no `terraform query`")
	if err := Finish(file, true); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"test":"TestQuery","resource":"","path":"","cell":"skipped","why":"terraform 1.13.0 has no ` + "`terraform query`" + `"}` + "\n"
	if string(b) != want {
		t.Errorf("recorded\n%s\nwant\n%s", b, want)
	}
}

// Every plan of one command is measured against the commands before it,
// never against another plan of the same command, so their order doesn't
// matter.
func TestEveryPlanOfOneCommandIsMeasuredAgainstTheOnesBefore(t *testing.T) {
	still := func(c command) { c.planGroup("vpc-a", "", "web", "default") }
	moves := func(c command) { c.planGroup("vpc-a", "", "web", "web") }
	for name, order := range map[string][]func(command){
		"still first": {still, moves},
		"moves first": {moves, still},
	} {
		file := filepath.Join(t.TempDir(), "record.jsonl")
		start(t, file).apply("vpc-a", "", "default")
		c := start(t, file)
		for _, call := range order {
			call(c)
		}
		expect(t, name, recorded(t, file), "update security_groups")
	}
}

// A write-only value is never in state, so a change to it alone plans no
// change, Terraform applies nothing, and the provider never gets it: no
// update. Beside a change Terraform applies, it's an update, once.
func TestAWriteOnlyValueChangedAloneIsNoUpdate(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	start(t, file).apply("vpc-a", "one", "default")
	c := start(t, file)
	c.plan("vpc-a", "two")
	c.plan("vpc-a", "two")
	expect(t, "alone", recorded(t, file))

	file = filepath.Join(t.TempDir(), "record.jsonl")
	start(t, file).apply("vpc-a", "one", "default")
	c = start(t, file)
	c.planValues(binding(t, "vpc-a", "", "default"), labelled(t, "vpc-a", "", "default", "web"), labelled(t, "vpc-a", "two", "default", "web"))
	c.planValues(binding(t, "vpc-a", "", "default"), labelled(t, "vpc-a", "", "default", "web"), labelled(t, "vpc-a", "two", "default", "web"))
	expect(t, "beside an update", recorded(t, file), "update label", "update secret_wo")
}

// A plan that replaces the object updates nothing in place: what else it
// changes, write-only values included, is part of the new object.
func TestAReplacingPlanUpdatesNothingInPlace(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	start(t, file).apply("vpc-a", "one", "default")
	startWith(t, file, bindingServer{replace: true}).planValues(
		binding(t, "vpc-a", "", "default"), labelled(t, "vpc-a", "", "web", "new"), labelled(t, "vpc-a", "two", "web", "new"))
	expect(t, "replace", recorded(t, file), "replace security_groups")
}

// A plan after an import that replaces the object keeps nothing it
// imported, not even the write-only value its configuration sets.
func TestAReplacingPlanAfterAnImportIsNoImport(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	c := startWith(t, file, bindingServer{replace: true})
	c.importBinding("vpc-a")
	c.read("vpc-a")
	c.planGroup("vpc-a", "s3cret", "web", "web")
	expect(t, "replaced", recorded(t, file))
}

// `terraform import`, then a plan with -refresh=false: the plan is the first
// thing after the import, in the next command. A plan that reads the object
// again first is a plan of what it read.
func TestAPlanInTheCommandAfterAnImportFollowsIt(t *testing.T) {
	for _, refresh := range []bool{false, true} {
		file := filepath.Join(t.TempDir(), "record.jsonl")
		imp := start(t, file)
		imp.importBinding("vpc-a")
		imp.read("vpc-a")
		plan := start(t, file)
		if refresh {
			plan.read("vpc-a")
			plan.plan("vpc-a", "")
			expect(t, "refreshed", recorded(t, file))
		} else {
			plan.plan("vpc-a", "")
			expect(t, "not refreshed", recorded(t, file), importedBinding...)
		}
	}
}

// A resource with no identity schema can't be told apart from its other
// objects, so the recorder refuses it rather than mixing them up.
func TestAResourceWithNoIdentityFailsTheRecord(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record.jsonl")
	s, err := Wrap(noIdentityServer{}, file, "TestBindings", "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.ImportResourceState(context.Background(), &tfprotov6.ImportResourceStateRequest{TypeName: bindingType, ID: "vpc-a"})
	if err == nil || !strings.Contains(err.Error(), "has no identity schema") {
		t.Fatalf("import error = %v, want a missing identity schema error", err)
	}
}

type noIdentityServer struct {
	bindingServer
}

func (noIdentityServer) GetResourceIdentitySchemas(context.Context, *tfprotov6.GetResourceIdentitySchemasRequest) (*tfprotov6.GetResourceIdentitySchemasResponse, error) {
	return &tfprotov6.GetResourceIdentitySchemasResponse{}, nil
}
