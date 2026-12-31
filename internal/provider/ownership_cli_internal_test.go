package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6/tf6server"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// TestAccOwnership_CellsOnTheCLI compares selected ownership table cases on
// ownershipCore and the Terraform CLI to check the model
// used for the full table.
func TestAccOwnership_CellsOnTheCLI(t *testing.T) {
	cli := os.Getenv("TF_ACC_TERRAFORM_PATH")
	if os.Getenv("TF_ACC") == "" || cli == "" {
		t.Skip("set TF_ACC and TF_ACC_TERRAFORM_PATH to run cells on the CLI")
	}
	// The plugin server logs every request to stderr otherwise.
	t.Setenv("TF_LOG_SDK_PROTO", "off")
	t.Setenv("TF_LOG_SDK_FRAMEWORK", "off")
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	for n, cell := range cellsForTheCLI() {
		t.Run(cell.Name(), func(t *testing.T) {
			t.Parallel()
			model := newOwnedWorld(t, cell, 2*n, api)
			model.seed()
			want := model.observe()
			onCLI := newOwnedWorld(t, cell, 2*n+1, api)
			onCLI.seed()
			onCLI.cli = cli
			got := onCLI.observe()
			if got.End != want.End || got.state != want.state {
				t.Errorf("the CLI ended with %+v, the model with %+v", got, want)
			}
		})
	}
}

// cellsForTheCLI selects possible cases from the ownership table for a cluster
// with token proof and a network with a derived ID.
func cellsForTheCLI() []ownership.Cell {
	proof := map[string]ownership.Proof{ownership.Cluster: ownership.TokenProof, ownership.Network: ownership.DerivedProof}
	var out []ownership.Cell
	for _, cell := range ownership.Cells() {
		if cell.Impossible() == "" && cell.Proof == proof[cell.Kind.Name] {
			out = append(out, cell)
		}
	}
	return out
}

// terraformCLI runs commands on the real CLI, each on a provider of its own
// that the test serves.
type terraformCLI struct {
	w    *ownedWorld
	dir  string
	wrap func(tfprotov6.ProviderServer) tfprotov6.ProviderServer
}

// providerSource is the address the configuration and the state name.
const providerSource = "registry.terraform.io/" + RegistryNamespace + "/" + ProviderTypeName

func (w *ownedWorld) onTheCLI() terraformCLI {
	w.t.Helper()
	c := terraformCLI{w: w, dir: w.t.TempDir()}
	c.configure()
	return c
}

// configure writes the current configuration for the test case.
func (c terraformCLI) configure() {
	w := c.w
	w.t.Helper()
	config, sources := w.configOnTheCLI()
	provider := map[string]any{"endpoint": w.p.url, "region": "test", "project": "test", "poll_interval": "5ms"}
	if w.defaults != nil {
		provider[defaultTagsAttribute] = w.defaults
	}
	lifecycle := map[string]any{"create_before_destroy": w.createFirst}
	if w.triggered {
		sources["it"] = map[string]any{"input": "changed"}
		lifecycle["replace_triggered_by"] = []any{bystander + ".it"}
	}
	config["lifecycle"] = lifecycle
	c.write("main.tf.json", map[string]any{
		"terraform": map[string]any{"required_providers": map[string]any{ProviderTypeName: map[string]any{"source": providerSource}}},
		"provider":  map[string]any{ProviderTypeName: provider},
		"resource":  map[string]any{ResourceName(w.kind.suffix): map[string]any{"it": config}, bystander: sources},
	})
}

func (c terraformCLI) write(name string, content any) {
	c.w.t.Helper()
	raw, err := json.Marshal(content)
	if err != nil {
		c.w.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.dir, name), raw, 0o600); err != nil {
		c.w.t.Fatal(err)
	}
}

func (c terraformCLI) server() tfprotov6.ProviderServer {
	c.w.t.Helper()
	server, err := providerserver.NewProtocol6WithError(c.w.provider())()
	if err != nil {
		c.w.t.Fatal(err)
	}
	return WrapProtocolServer(server)
}

func (c terraformCLI) schema() *tfprotov6.Schema {
	c.w.t.Helper()
	return ownershipSchema(c.w.t).response.ResourceSchemas[ResourceName(c.w.kind.suffix)]
}

type stateInstance struct {
	Deposed       string          `json:"deposed,omitempty"`
	Status        string          `json:"status,omitempty"`
	SchemaVersion int64           `json:"schema_version"`
	Attributes    json.RawMessage `json:"attributes"`
	Private       []byte          `json:"private,omitempty"`
}

type stateResource struct {
	Mode      string          `json:"mode"`
	Type      string          `json:"type"`
	Name      string          `json:"name"`
	Provider  string          `json:"provider"`
	Instances []stateInstance `json:"instances"`
}

type stateFile struct {
	Version   int             `json:"version"`
	Terraform string          `json:"terraform_version"`
	Serial    int             `json:"serial"`
	Lineage   string          `json:"lineage"`
	Outputs   map[string]any  `json:"outputs"`
	Resources []stateResource `json:"resources"`
}

const (
	taintedStatus = "tainted"
	// bystander is another resource in the state. A destroy of an empty state
	// skips the normal plan that ownershipCore makes.
	bystander = "terraform_data"
)

func (c terraformCLI) save(row *coreRow) {
	c.w.t.Helper()
	state := stateFile{
		Version: 4, Terraform: "1.0.0", Serial: 1, Lineage: "table", Outputs: map[string]any{},
		Resources: []stateResource{{
			Mode: "managed", Type: bystander, Name: "it", Provider: `provider["terraform.io/builtin/terraform"]`,
			Instances: []stateInstance{{Attributes: json.RawMessage(`{"id":"bystander"}`)}},
		}},
	}
	if row == nil {
		c.write("terraform.tfstate", state)
		return
	}
	attributes, err := json.Marshal(plainValue(c.w.t, row.value))
	if err != nil {
		c.w.t.Fatal(err)
	}
	held := stateInstance{SchemaVersion: c.schema().Version, Attributes: attributes, Private: row.private}
	if row.tainted {
		held.Status = taintedStatus
	}
	state.Resources = append(state.Resources, stateResource{
		Mode: "managed", Type: ResourceName(c.w.kind.suffix), Name: "it",
		Provider: fmt.Sprintf("provider[%q]", providerSource), Instances: []stateInstance{held},
	})
	c.write("terraform.tfstate", state)
}

// rows are what the state file holds now: the row, and a deposed one.
func (c terraformCLI) rows() (row, deposed *coreRow) {
	c.w.t.Helper()
	raw, err := os.ReadFile(filepath.Join(c.dir, "terraform.tfstate"))
	if err != nil {
		c.w.t.Fatal(err)
	}
	var state stateFile
	if err = json.Unmarshal(raw, &state); err != nil {
		c.w.t.Fatal(err)
	}
	at := slices.IndexFunc(state.Resources, func(r stateResource) bool { return r.Type == ResourceName(c.w.kind.suffix) })
	if at < 0 {
		return nil, nil
	}
	for _, held := range state.Resources[at].Instances {
		if held.Deposed == "" {
			row = c.read(held)
		} else {
			deposed = c.read(held)
		}
	}
	return row, deposed
}

func (c terraformCLI) read(held stateInstance) *coreRow {
	c.w.t.Helper()
	value, err := tfprotov6.RawState{JSON: held.Attributes}.UnmarshalWithOpts(c.schema().ValueType(),
		tfprotov6.UnmarshalOpts{ValueFromJSONOpts: tftypes.ValueFromJSONOpts{IgnoreUndefinedAttributes: true}})
	if err != nil {
		c.w.t.Fatal(err)
	}
	return &coreRow{value: value, private: held.Private, tainted: held.Status == taintedStatus}
}

// plainValue is v as encoding/json writes it.
func plainValue(t *testing.T, v tftypes.Value) any {
	t.Helper()
	if v.IsNull() {
		return nil
	}
	var err error
	defer func() {
		if err != nil {
			t.Fatal(err)
		}
	}()
	switch typ := v.Type(); {
	case typ.Is(tftypes.String):
		var out string
		err = v.As(&out)
		return out
	case typ.Is(tftypes.Bool):
		var out bool
		err = v.As(&out)
		return out
	case typ.Is(tftypes.Number):
		var out big.Float
		err = v.As(&out)
		return json.Number(out.Text('f', -1))
	case typ.Is(tftypes.Object{}), typ.Is(tftypes.Map{}):
		var set map[string]tftypes.Value
		err = v.As(&set)
		out := make(map[string]any, len(set))
		for name, item := range set {
			out[name] = plainValue(t, item)
		}
		return out
	}
	var items []tftypes.Value
	err = v.As(&items)
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = plainValue(t, item)
	}
	return out
}

// serve starts a provider process for one command, and returns what tells the
// CLI to use it.
func (c terraformCLI) serve(ctx context.Context) string {
	c.w.t.Helper()
	config, closed := make(chan *plugin.ReattachConfig), make(chan struct{})
	server := c.server()
	if c.wrap != nil {
		server = c.wrap(server)
	}
	go func() {
		err := tf6server.Serve(providerSource, func() tfprotov6.ProviderServer { return server },
			tf6server.WithDebug(ctx, config, closed), tf6server.WithoutLogStderrOverride(),
			tf6server.WithGoPluginLogger(hclog.New(&hclog.LoggerOptions{Output: io.Discard})))
		if err != nil {
			c.w.t.Errorf("serve the provider: %v", err)
		}
	}()
	at := <-config
	c.w.t.Cleanup(func() { <-closed })
	raw, err := json.Marshal(map[string]any{providerSource: map[string]any{
		"Protocol": string(at.Protocol), "ProtocolVersion": at.ProtocolVersion, "Pid": at.Pid, "Test": true,
		"Addr": map[string]string{"Network": at.Addr.Network(), "String": at.Addr.String()},
	}})
	if err != nil {
		c.w.t.Fatal(err)
	}
	return string(raw)
}

type cliMessage struct {
	Type       string `json:"type"`
	Diagnostic struct {
		Severity string `json:"severity"`
		Summary  string `json:"summary"`
		Detail   string `json:"detail"`
	} `json:"diagnostic"`
	Change struct {
		Action   string `json:"action"`
		Resource struct {
			Type string `json:"resource_type"`
		} `json:"resource"`
	} `json:"change"`
}

// run executes one command and returns its errors,
// warnings, and planned action.
func (c terraformCLI) run(ctx context.Context, args ...string) (errs, warns []string, action string) {
	c.w.t.Helper()
	serving, stop := context.WithCancel(c.w.t.Context())
	defer stop()
	cmd := exec.CommandContext(ctx, c.w.cli, append([]string{args[0], "-json", "-input=false"}, args[1:]...)...)
	cmd.Dir = c.dir
	cmd.Env = append(os.Environ(), "TF_REATTACH_PROVIDERS="+c.serve(serving), "CHECKPOINT_DISABLE=1", "TF_IN_AUTOMATION=1")
	raw, runErr := cmd.Output()
	action = coreNoOp
	for line := range bytes.Lines(raw) {
		var m cliMessage
		if json.Unmarshal(line, &m) != nil {
			c.w.t.Fatalf("terraform %s printed %s", args[0], line)
		}
		text := m.Diagnostic.Summary + ": " + m.Diagnostic.Detail
		switch {
		case m.Type == "planned_change" && m.Change.Resource.Type != bystander:
			action = m.Change.Action
		case m.Diagnostic.Severity == "error":
			errs = append(errs, text)
		case m.Diagnostic.Severity == "warning":
			warns = append(warns, text)
		}
	}
	var exit *exec.ExitError
	if runErr != nil && !errors.As(runErr, &exit) || (runErr != nil) != (len(errs) > 0) {
		c.w.t.Fatalf("terraform %s: %v, with the errors %q", strings.Join(args, " "), runErr, errs)
	}
	return errs, warns, action
}

func (c terraformCLI) planAndApply(ctx context.Context, row *coreRow, args ...string) coreRun {
	c.w.t.Helper()
	c.save(row)
	return c.next(ctx, args...)
}

// next plans and applies over the state that the last command left.
func (c terraformCLI) next(ctx context.Context, args ...string) coreRun {
	c.w.t.Helper()
	if c.w.skipRefresh {
		args = append(args, "-refresh=false")
	}
	if c.w.replace {
		args = append(args, "-replace="+ResourceName(c.w.kind.suffix)+".it")
	}
	var out coreRun
	out.planErrs, out.planWarns, out.action = c.run(ctx, append([]string{"plan", "-out=planned"}, args...)...)
	if len(out.planErrs) == 0 {
		c.w.planned()
		out.applyErrs, out.applyWarn, _ = c.run(ctx, "apply", "planned")
	}
	out.row, out.deposed = c.rows()
	return out
}

func (c terraformCLI) apply(ctx context.Context, row *coreRow) coreRun {
	return c.planAndApply(ctx, row)
}

func (c terraformCLI) destroy(ctx context.Context, row *coreRow) coreRun {
	return c.planAndApply(ctx, row, "-destroy")
}

// destroyNow is `terraform destroy`, which plans and applies in one command.
func (c terraformCLI) destroyNow(ctx context.Context, row *coreRow) coreRun {
	c.w.t.Helper()
	c.save(row)
	args := []string{"destroy", "-auto-approve"}
	if c.w.skipRefresh {
		args = append(args, "-refresh=false")
	}
	var out coreRun
	out.applyErrs, out.applyWarn, out.action = c.run(ctx, args...)
	out.row, out.deposed = c.rows()
	return out
}

func (c terraformCLI) refreshOnly(row *coreRow) coreRun {
	return c.planAndApply(c.w.t.Context(), row, "-refresh-only")
}
