package acceptance

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestPlanTokenAuditDecodesPrivateResourceChanges(t *testing.T) {
	const helper = "ACC_PLAN_TOKEN_AUDIT_HELPER"
	if field := os.Getenv(helper); field != "" {
		const token = "encoded-plan-private-token"
		value, err := json.Marshal(token)
		if err != nil {
			t.Fatal(err)
		}
		private, err := json.Marshal(map[string]string{
			"cluster_create": base64.StdEncoding.EncodeToString(value),
		})
		if err != nil {
			t.Fatal(err)
		}
		change := protowire.AppendTag(nil, 10, protowire.BytesType)
		change = protowire.AppendBytes(change, private)
		number := protowire.Number(3)
		switch field {
		case "resource_drift":
			number = 18
		case "deferred_changes":
			number = 27
			deferred := protowire.AppendTag(nil, 2, protowire.BytesType)
			change = protowire.AppendBytes(deferred, change)
		case "resource_changes":
		default:
			t.Fatalf("unknown plan field fixture %q", field)
		}
		plan := protowire.AppendTag(nil, number, protowire.BytesType)
		plan = protowire.AppendBytes(plan, change)
		tr := lifecycleTrace{t: t}
		tr.checkTokenBytes(token, "tfplan", plan)
		return
	}
	t.Setenv("TF_ACC", "1")
	t.Setenv("WALKTHROUGH_API_ONLY", "1")
	t.Setenv(realConfirm, "example.invalid")
	for _, field := range []string{"resource_changes", "resource_drift", "deferred_changes"} {
		t.Run(field, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestPlanTokenAuditDecodesPrivateResourceChanges$")
			cmd.Env = append(environWithout("TF_ACC"), helper+"="+field)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("the plan token audit passed encoded private data in %s:\n%s", field, out)
			}
			if !strings.Contains(string(out), "private key cluster_create") {
				t.Fatalf("the plan token audit failed for another reason:\n%s", out)
			}
		})
	}
}

func TestLegacyTokenTraceAuditsEachSavedPlan(t *testing.T) {
	t.Parallel()
	files := token.NewFileSet()
	src, err := parser.ParseFile(files, "lifecycle_compatibility_trace_test.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var statements []string
	for _, decl := range src.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "traceLegacyToken" {
			continue
		}
		for _, stmt := range fn.Body.List {
			var text bytes.Buffer
			if err := format.Node(&text, files, stmt); err != nil {
				t.Fatal(err)
			}
			statements = append(statements, text.String())
		}
	}
	for _, plan := range []string{"retag-team-b.tfplan", "retag-team-c.tfplan"} {
		audit := `tr.checkTokenArtifacts(token, "` + plan + `")`
		want := []string{`tr.savePlanForTokenAudit("` + plan + `")`, audit, `tr.expect(0, "apply", "-auto-approve")`, audit}
		if !strings.Contains("\n"+strings.Join(statements, "\n")+"\n", "\n"+strings.Join(want, "\n")+"\n") {
			t.Errorf("trace must save %s and audit it before and after apply", plan)
		}
	}
}

func traceLegacyToken(tr *lifecycleTrace) {
	const name, token = "lc-legacy", "trace-legacy-token-fixture"
	path := clusterAPIPath(name)
	uid := seedCluster(tr.t, clusterCollection, name, "legacy", "", "active")
	const tags = "  tags = { owner = \"team-a\" }\n"
	config := slowObject(clusterType, name, "legacy", `create = "2m"`)
	config = strings.Replace(config, "  timeouts", tags+"  timeouts", 1)
	tr.config("import a cluster without a create record", config)
	tr.expect(0, "import", clusterType+".test", accRegion+"/"+accProject+"/"+name)
	pushLegacyClusterState(tr.t, tr.c)
	tr.note("older Terraform row with no private keys")
	tr.writeState()
	tr.expect(0, "apply", "-refresh-only", "-auto-approve")
	assertClusterInstance(tr.t, tr.c, uid, "active", false)
	pushLegacyClusterState(tr.t, tr.c, "cluster_create")
	tr.note("older Terraform row with a private UID and no create record")
	tr.writeState()

	tr.c.addEnv("TF_VAR_create_token", token)
	withToken := "  create_token = var.create_token\n" + strings.Replace(tags, "tags =", "tags         =", 1)
	tokenConfig := strings.Replace(config, tags, withToken, 1) + `
variable "create_token" {
  type      = string
  ephemeral = true
}
`
	tr.config("add a token to the bound row", tokenConfig)
	tr.expect(0, "plan", "-out=retag.tfplan")
	tr.checkTokenArtifacts(token, "retag.tfplan")
	tr.expect(0, "apply", "retag.tfplan")
	tr.checkTokenArtifacts(token, "retag.tfplan")
	tr.keepsTheToken(path, token)

	tr.config("edit user tags with the token still set", strings.Replace(tokenConfig, "team-a", "team-b", 1))
	tr.savePlanForTokenAudit("retag-team-b.tfplan")
	tr.checkTokenArtifacts(token, "retag-team-b.tfplan")
	tr.expect(0, "apply", "-auto-approve")
	tr.checkTokenArtifacts(token, "retag-team-b.tfplan")
	tr.keepsTheToken(path, token)
	tr.config("remove the token setting and edit user tags again", strings.Replace(config, "team-a", "team-c", 1))
	tr.savePlanForTokenAudit("retag-team-c.tfplan")
	tr.checkTokenArtifacts(token, "retag-team-c.tfplan")
	tr.expect(0, "apply", "-auto-approve")
	tr.checkTokenArtifacts(token, "retag-team-c.tfplan")
	tr.keepsTheToken(path, token)
	platformTags := fakeTags(tr.t, path)
	if platformTags[createTokenKey] != token || platformTags["owner"] != "team-c" {
		tr.t.Error("the platform didn't retain the reserved token tag alongside the updated user tag")
	}
	tr.note("verified the reserved token tag remains and state and plan contain no raw token")
	tr.expect(0, "destroy", "-auto-approve")
}

// keepsTheToken checks that the cluster has the token, that the row records its
// digest, and that no receipt is recorded beside it.
func (tr *lifecycleTrace) keepsTheToken(path, token string) {
	tr.t.Helper()
	if held := fakeTags(tr.t, path)[createTokenKey]; held != token {
		tr.t.Errorf("the cluster's token tag is %q, want %q", held, token)
	}
	private := tr.c.privateState(clusterType + ".test")
	var record struct {
		TagDigest string `json:"tagDigest"`
	}
	err := json.Unmarshal(private["cluster_create"], &record)
	if want := fmt.Sprintf("%x", sha256.Sum256([]byte(token))); err != nil || record.TagDigest != want {
		tr.t.Errorf("the row records token digest %q, want %q (%v)", record.TagDigest, want, err)
	}
	if digests, found := private["ownership_digests"]; found {
		tr.t.Errorf("the row records ownership_digests %s, want none", digests)
	}
}

// It runs outside the trace, whose golden records these edits as
// apply -auto-approve, and the next recorded command drops its requests.
func (tr *lifecycleTrace) savePlanForTokenAudit(file string) {
	tr.t.Helper()
	if out, err := tr.command("plan", "-no-color", "-out="+file).CombinedOutput(); err != nil {
		tr.t.Fatalf("terraform plan -out=%s: %v\n%s", file, err, out)
	}
}

func (tr *lifecycleTrace) checkTokenArtifacts(token, plan string) {
	tr.t.Helper()
	state, err := tr.command("state", "pull").Output()
	if err != nil {
		tr.t.Fatal(err)
	}
	tr.checkTokenBytes(token, "state", state)
	artifact, err := zip.OpenReader(filepath.Join(tr.c.dir, plan))
	if err != nil {
		tr.t.Fatal(err)
	}
	defer artifact.Close()
	for _, entry := range artifact.File {
		r, err := entry.Open()
		if err != nil {
			tr.t.Fatal(err)
		}
		raw, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			tr.t.Fatal(err)
		}
		tr.checkTokenBytes(token, entry.Name, raw)
	}
}

func (tr *lifecycleTrace) checkTokenBytes(token, part string, raw []byte) {
	tr.t.Helper()
	if bytes.Contains(raw, []byte(token)) {
		tr.t.Errorf("%s contains the raw create token", part)
	}
	if !json.Valid(raw) {
		tr.checkBinaryPlanToken(token, part, raw)
	}

	var state struct {
		Resources []struct {
			Instances []struct {
				Private []byte
			}
		}
	}
	if json.Unmarshal(raw, &state) != nil {
		return
	}
	for _, resource := range state.Resources {
		for _, instance := range resource.Instances {
			tr.checkPrivateToken(token, part, instance.Private)
		}
	}

	var plan struct {
		ResourceChanges []struct {
			Change struct {
				BeforePrivate []byte `json:"before_private"`
				AfterPrivate  []byte `json:"after_private"`
			} `json:"change"`
		} `json:"resource_changes"`
	}
	if json.Unmarshal(raw, &plan) != nil {
		return
	}
	for _, resource := range plan.ResourceChanges {
		tr.checkPrivateToken(token, part, resource.Change.BeforePrivate)
		tr.checkPrivateToken(token, part, resource.Change.AfterPrivate)
	}
}

func (tr *lifecycleTrace) checkBinaryPlanToken(token, part string, raw []byte) {
	tr.t.Helper()
	for len(raw) > 0 {
		number, kind, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return
		}
		raw = raw[n:]
		if (number == 3 || number == 18 || number == 27) && kind == protowire.BytesType {
			change, consumed := protowire.ConsumeBytes(raw)
			if consumed < 0 {
				return
			}
			raw = raw[consumed:]
			if number == 27 {
				change = deferredResourceChange(change)
			}
			tr.checkResourceChangeToken(token, part, change)
			continue
		}
		n = protowire.ConsumeFieldValue(number, kind, raw)
		if n < 0 {
			return
		}
		raw = raw[n:]
	}
}

func deferredResourceChange(raw []byte) []byte {
	for len(raw) > 0 {
		number, kind, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return nil
		}
		raw = raw[n:]
		if number == 2 && kind == protowire.BytesType {
			change, _ := protowire.ConsumeBytes(raw)
			return change
		}
		n = protowire.ConsumeFieldValue(number, kind, raw)
		if n < 0 {
			return nil
		}
		raw = raw[n:]
	}
	return nil
}

func (tr *lifecycleTrace) checkResourceChangeToken(token, part string, raw []byte) {
	tr.t.Helper()
	for len(raw) > 0 {
		number, kind, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return
		}
		raw = raw[n:]
		if number == 10 && kind == protowire.BytesType {
			private, consumed := protowire.ConsumeBytes(raw)
			if consumed < 0 {
				return
			}
			tr.checkPrivateToken(token, part, private)
			raw = raw[consumed:]
			continue
		}
		n = protowire.ConsumeFieldValue(number, kind, raw)
		if n < 0 {
			return
		}
		raw = raw[n:]
	}
}

func (tr *lifecycleTrace) checkPrivateToken(token, part string, raw []byte) {
	tr.t.Helper()
	if bytes.Contains(raw, []byte(token)) {
		tr.t.Errorf("%s contains the create token in private state", part)
	}
	var private map[string]json.RawMessage
	if json.Unmarshal(raw, &private) != nil {
		return
	}
	for key, value := range private {
		var decoded string
		if json.Unmarshal(value, &decoded) != nil {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(decoded)
		if err == nil && json.Valid(data) && bytes.Contains(data, []byte(token)) {
			tr.t.Errorf("%s contains the create token in private key %s", part, key)
		}
	}
}

func traceInstanceGroup(tr *lifecycleTrace) {
	traceSharedCreate(tr, instanceGroupType, func(name, display, budget string) string {
		return slowObject(instanceGroupType, name, display, "create = "+budget)
	})
}

func traceFileStore(tr *lifecycleTrace) {
	traceSharedCreate(tr, fileStoreType, func(name, display, budget string) string {
		return addLifecycleTimeout(fileStoreConfig(name, display, 1024, "{}"), budget)
	})
}

func traceNetwork(tr *lifecycleTrace) {
	traceSharedCreate(tr, networkType, func(name, display, budget string) string {
		return addLifecycleTimeout(evpnConfig(name, display), budget)
	})
}

func addLifecycleTimeout(config, budget string) string {
	return strings.TrimSuffix(config, "}\n") + "  timeouts { create = " + budget + " }\n}\n"
}

func traceSharedCreate(tr *lifecycleTrace, resourceType string, config func(name, display, budget string) string) {
	name := "lc-" + tr.name
	tr.ownProject()
	tr.config("initial create through readiness", config(name+"-fresh", "fresh", `"2m"`))
	tr.expect(0, "apply", "-auto-approve")
	tr.expect(0, "destroy", "-auto-approve")

	tr.config("initial create runs out of time", config(name, createsSlowly, `"1s"`))
	tr.expect(1, "apply", "-auto-approve")
	tr.expect(0, "untaint", resourceType+".test")
	tr.expect(0, "plan", "-out=short-resume.tfplan")
	tr.expect(1, "apply", "short-resume.tfplan")
	tr.config("wait for the same object with a longer create budget", config(name, createsSlowly, `"2m"`))
	tr.expect(0, "plan", "-out=resume.tfplan")
	tr.expect(0, "apply", "resume.tfplan")
	tr.expect(0, "plan", "-detailed-exitcode", "-out=clean.tfplan")
	tr.expect(0, "destroy", "-auto-approve")
}
