package acceptance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
)

const sshWithoutSudo = `
  ssh_access = [{ username = "ops" }]
  ssh_public_keys_wo = { ops = ["` + normalizedKey + `"] }
`

func TestAccSSHAccess_CreateReportsUnconfiguredSudo(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it adds a sudo grant to the fake's create request")
	const name = "acc-ssh-reported-sudo"
	const grant = "ALL=(ALL) NOPASSWD:ALL"
	for _, tc := range []struct{ kind, collection, pool string }{
		{clusterType, clusterCollection, "node_count"},
		{instanceGroupType, projectAPIPath("/compute/instance-groups"), "size"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodPost || r.URL.Path != tc.collection {
					return false
				}
				if err := addSSHGrant(r, grant); err != nil {
					t.Error(err)
					http.Error(w, err.Error(), http.StatusBadRequest)
					return true
				}
				return false
			})
			c.write(fmt.Sprintf(`
resource %q "test" {
  id = %q
  cluster_type = %q
  node_pool = { %q = { %s = 1 } }
  %s
  lifecycle {
    postcondition {
      condition     = one(self.ssh_access).sudo == null
      error_message = "The platform granted unconfigured sudo access."
    }
  }
}
`, tc.kind, name, clusterTypeRef, accWorkerPool, tc.pool, sshWithoutSudo))
			c.destroyOnCleanup()
			c.step("apply with a reported grant", 1, "Error: Resource postcondition failed", "apply", "-auto-approve")
			mustSay(t, "state after apply", c.must("state", "show", tc.kind+".test"), grant)
		})
	}
}

func addSSHGrant(r *http.Request, grant string) error {
	original := r.Body
	defer original.Close()
	var body map[string]json.RawMessage
	if err := json.NewDecoder(original).Decode(&body); err != nil {
		return err
	}
	var users []map[string]any
	if err := json.Unmarshal(body["sshAccess"], &users); err != nil {
		return err
	}
	if len(users) != 1 || users[0]["username"] != "ops" || users[0]["sudo"] != nil {
		return fmt.Errorf("expected one SSH user without sudo, got %v", users)
	}
	users[0]["sudo"] = grant
	var err error
	if body["sshAccess"], err = json.Marshal(users); err != nil {
		return err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.ContentLength = int64(len(raw))
	r.Header.Set("Content-Length", fmt.Sprint(len(raw)))
	return nil
}

func TestAccSSHAccess_ReplaceWithChangedEphemeralToken(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it uses the fake's cluster type and node pool")
	const name = "acc-ssh-ephemeral-token"
	c := newCLIRun(t)
	c.write(fmt.Sprintf(`
variable "token" {
  type      = string
  ephemeral = true
}

resource %q "test" {
  id                  = %q
  cluster_type        = %q
  node_pool           = { %q = { node_count = 1 } }
  security_groups     = []
  storage_ceiling_gib = 100
  create_token        = var.token == "off" ? null : var.token
  %s
}
`, clusterType, name, clusterTypeRef, accWorkerPool, sshWithoutSudo))
	c.addEnv("TF_VAR_token", "off")
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	c.must("plan", "-replace="+clusterAddr, "-out=replace.tfplan")
	c.addEnv("TF_VAR_token", "replacement-token")
	c.replacesOnce(clusterAddr, clusterAPIPath(name), "apply", "replace.tfplan")
}
