package acceptance

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
)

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

	tr.config("edit user tags with the token still set", strings.Replace(tokenConfig, "team-a", "team-b", 1))
	tr.expect(0, "apply", "-auto-approve")
	tr.checkTokenArtifacts(token, "retag.tfplan")
	tr.config("remove the token setting and edit user tags again", strings.Replace(config, "team-a", "team-c", 1))
	tr.expect(0, "apply", "-auto-approve")
	tr.checkTokenArtifacts(token, "retag.tfplan")
	platformTags := fakeTags(tr.t, path)
	if platformTags[createTokenKey] != token || platformTags["owner"] != "team-c" {
		tr.t.Error("the platform didn't retain the reserved token tag alongside the updated user tag")
	}
	tr.note("verified the reserved token tag remains and state and plan contain no raw token")
	tr.expect(0, "destroy", "-auto-approve")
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
			if bytes.Contains(instance.Private, []byte(token)) {
				tr.t.Errorf("%s contains the create token in private state", part)
			}
			var private map[string]json.RawMessage
			if json.Unmarshal(instance.Private, &private) != nil {
				continue
			}
			for key, value := range private {
				var decoded string
				if json.Unmarshal(value, &decoded) != nil {
					continue
				}
				data, err := base64.StdEncoding.DecodeString(decoded)
				if err == nil && bytes.Contains(data, []byte(token)) {
					tr.t.Errorf("%s contains the create token in private key %s", part, key)
				}
			}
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
