package realapi

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

func TestStorageClaimChecksFailOnEmptySpec(t *testing.T) {
	const path = "../../examples/live/storage/main.tf"
	const spec = "data.kubernetes_persistent_volume_claim_v1.probe.spec"

	src, err := os.ReadFile(path) //nolint:gosec // the checked-in live example
	if err != nil {
		t.Fatal(err)
	}
	file, diags := hclsyntax.ParseConfig(src, path, hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatalf("%s does not parse: %s", path, diags.Error())
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		t.Fatalf("%s is not native HCL syntax", path)
	}

	var conditions []string
	for _, block := range body.Blocks {
		if block.Type != "check" || len(block.Labels) != 1 || block.Labels[0] != "claim_bound" {
			continue
		}
		for _, assertion := range block.Body.Blocks {
			if assertion.Type != "assert" {
				continue
			}
			attribute, ok := assertion.Body.Attributes["condition"]
			if !ok {
				t.Errorf("claim_bound assertion at line %d has no condition", assertion.DefRange().Start.Line)
				continue
			}
			r := attribute.Expr.Range()
			condition := string(src[r.Start.Byte:r.End.Byte])
			if !strings.Contains(condition, spec) {
				t.Errorf("claim_bound condition at line %d no longer reads %s", r.Start.Line, spec)
				continue
			}
			conditions = append(conditions, strings.ReplaceAll(condition, spec, "local.probe_spec"))
		}
	}
	if len(conditions) != 2 {
		t.Fatalf("claim_bound has %d testable conditions, want 2", len(conditions))
	}

	bin, err := terraformBin()
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("Terraform is required in CI to evaluate the live check conditions. Install Terraform or OpenTofu and put terraform or tofu on PATH: %v", err)
		}
		t.Skipf("Terraform is needed to evaluate the live check conditions: %v", err)
	}
	dir := t.TempDir()
	config := []byte("locals {\n  probe_spec = []\n}\n")
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, condition := range conditions {
		cmd := exec.Command(bin, "console") //nolint:gosec // the Terraform CLI under test
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(condition + "\n")
		cmd.Env = env(map[string]string{
			"CHECKPOINT_DISABLE": "1",
			"TF_DATA_DIR":        filepath.Join(dir, "tfdata"),
			"TF_IN_AUTOMATION":   "1",
		})
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("terraform console failed for %s: %v\n%s", condition, err, out)
			continue
		}
		if got := strings.TrimSpace(string(out)); got != "false" {
			t.Errorf("empty spec returns %s, want false\ncondition: %s", got, condition)
		}
	}
}
