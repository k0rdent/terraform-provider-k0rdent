package acceptance

import (
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestAccPipeline_CreateTokenChecksProjectAndRegion(t *testing.T) {
	if realAPI {
		pipelineTokenScopeReal(t)
		return
	}
	t.Parallel()
	const token = "scoped-token"
	for _, scope := range []string{"id", "project", "region"} {
		t.Run(scope, func(t *testing.T) {
			name := "acc-token-scope-" + scope
			collection, other, region := clusterCollection, name, ""
			switch scope {
			case "id":
				other += "-other"
			case "project":
				collection = strings.Replace(collection, "/demo/", "/example/", 1)
			case "region":
				region = "us-east-1"
			}
			otherPath := collection + "/" + other
			c := newCLIRun(t)
			uid := seedCluster(t, collection, other, "acceptance", token, "active")
			c.addEnv("TF_VAR_create_token", token)
			c.write(createTokenConfig(name, region, "acceptance", ""))
			unchanged := clusterWrites(t, otherPath)
			if scope == "region" {
				out, code := c.runCode("plan")
				if code != 1 {
					t.Fatalf("plan in the wrong region exited %d:\n%s", code, out)
				}
				mustSay(t, "region refusal", out, "another region", `region is "us-east-1"`, accRegion)
				requireNoManagedState(t, c)
			} else {
				t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
				c.must("apply", "-auto-approve")
				if got := assertCreateOutcome(t, c, name, "active", false); got == uid {
					t.Fatalf("adopted the out-of-scope UID %q", got)
				}
			}
			unchanged("scoped lookup")
			if got := fakeUID(t, otherPath); got != uid {
				t.Fatalf("out-of-scope UID changed from %q to %q", uid, got)
			}
		})
	}
}

func pipelineTokenScopeReal(t *testing.T) {
	t.Helper()
	owner := newPipelineRun(t, "token-scope", false)
	defer owner.verifyBackend()
	uid := owner.create(true)

	otherRegion := realOr(realOtherRegion, "eu-west-1")
	if otherRegion == accRegion {
		otherRegion = "us-east-1"
	}
	for _, scope := range []struct {
		name, id, project, region string
	}{
		{name: "id", id: owner.name + "x", project: accProject, region: accRegion},
		{name: "project", id: owner.name, project: os.Getenv("ACC_REAL_TOKEN_SCOPE_PROJECT"), region: accRegion},
		{name: "region", id: owner.name, project: accProject, region: otherRegion},
	} {
		t.Run(scope.name, func(t *testing.T) {
			if scope.project == "" {
				skipTest(t, "the project case needs ACC_REAL_TOKEN_SCOPE_PROJECT naming a second authorized project in the same region")
			}
			if scope.name == "project" && scope.project == accProject {
				t.Fatal("ACC_REAL_TOKEN_SCOPE_PROJECT has to name a different project")
			}
			fresh := owner.newDirectory()
			fresh.t = t
			fresh.backend = newPipelineStateBackend(t)
			fresh.backend.attach(fresh.cliRun, "/"+fresh.name)
			if scope.name == "project" {
				useKindTokenScopeCredential(t, fresh.cliRun)
			}
			fresh.addEnv("TF_VAR_cluster_id", scope.id)
			fresh.addEnv("TF_VAR_project", scope.project)
			fresh.addEnv("TF_VAR_region", scope.region)
			fresh.addEnv("TF_VAR_adopt_only", "true")
			fresh.init()
			fresh.requireNoManagedState()
			start := fresh.recorder.mark()
			if scope.name == "region" {
				fresh.addEnv("TF_VAR_adopt_only", "false")
				out, _ := fresh.plan("wrong-scope", 1)
				mustSay(t, "region refusal", out, "The cluster type is in another region", scope.region, accRegion)
			} else {
				_, plan := fresh.plan("wrong-scope", 0)
				if len(pipelineManagedChanges(plan)) != 0 {
					t.Fatal("the matching token escaped its ID or project and planned an adoption")
				}
				fresh.apply("wrong-scope")
				fresh.requireNoManagedState()
			}
			for _, req := range fresh.recorder.snapshot()[start:] {
				if req.method != http.MethodGet && strings.Contains(req.path, "/compute/clusters") {
					t.Fatalf("the wrong-scope operation sent a cluster write: %v", req)
				}
			}
			if row := owner.observe(); row.UID != uid || row.Tags[createTokenKey] != owner.token {
				t.Fatal("the out-of-scope cluster changed UID or token")
			}
			fresh.verifyBackend()
		})
	}
	owner.adopt()
	owner.destroy(1, uid)
}

func useKindTokenScopeCredential(t *testing.T, run *cliRun) {
	t.Helper()
	if os.Getenv("ACC_REAL_TOKEN_SCOPE_USE_ORG") != "1" {
		return
	}
	id, secret := os.Getenv("REAL_API_ORG_CLIENT_ID"), os.Getenv("REAL_API_ORG_CLIENT_SECRET")
	if id == "" || secret == "" {
		t.Fatal("the kind project scope case needs the organization credential from make test-kind-stack")
	}
	run.addEnv("K0RDENT_CLIENT_ID", id)
	run.addEnv("K0RDENT_CLIENT_SECRET", secret)
	run.addEnv("K0RDENT_API_KEY", "")
}
