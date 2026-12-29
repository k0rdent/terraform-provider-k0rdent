package acceptance

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func generatedPrivateKey(t *testing.T) (block, body string) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	block = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	return block, strings.Split(block, "\n")[1]
}

// TestAccSSHAccess_PrivateKeyGivenByMistakeIsNotPrinted checks that diagnostics
// don't expose a private key in CI logs when a user supplies it in place of the
// .pub file.
func TestAccSSHAccess_PrivateKeyGivenByMistakeIsNotPrinted(t *testing.T) {
	fakeOnly(t, "it gives a private key where a public one belongs")
	t.Parallel()
	block, body := generatedPrivateKey(t)
	const good = `"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILtyRynZeYirXq5ccQxlj1Yu9ZEKlIxD2TfRiRXiGlgB zed"`
	resources := map[string]string{
		"cluster":        fmt.Sprintf("resource %q \"x\" {\nid = \"ssh-mistake\"\ncluster_type = %q\nnode_pool = { %q = { node_count = 1 } }\n", clusterType, clusterTypeRef, accWorkerPool),
		"instance group": fmt.Sprintf("resource %q \"x\" {\nid = \"ssh-mistake\"\ncluster_type = %q\nnode_pool = { %q = { size = 1 } }\n", instanceGroupType, clusterTypeRef, accWorkerPool),
	}
	for name, tc := range map[string]struct {
		users string
		wants []string
	}{
		"among a user's keys": {
			`{ username = "zoe", ssh_public_keys = [` + good + `] }, { username = "ops", ssh_public_keys = [` + good + `, var.key] }`,
			[]string{"key 2 in the `ssh_public_keys` of user \"ops\" looks like a private key", ".pub"},
		},
		"on one line": {
			`{ username = "ops", ssh_public_keys = [replace(var.key, "\n", " ")] }`,
			[]string{"key 1 in the `ssh_public_keys` of user \"ops\" looks like a private key"},
		},
		"as a reference": {
			`{ username = "ops", ssh_public_key_refs = [var.key] }`,
			[]string{"reference 1 in the `ssh_public_key_refs` of user \"ops\" must be the self-link"},
		},
		"as the username": {
			`{ username = var.key, ssh_public_keys = [` + good + `] }`,
			[]string{"Not a valid SSH username"},
		},
		"beside another mistake": {
			`{ username = "Ops", display_name = join("", range(400)), sudo = join("", range(1000), range(1000)), ssh_public_keys = [file("id_ed25519")] }`,
			[]string{`Got "Ops".`, "ssh_access.display_name", "ssh_access.sudo", "key 1 in the `ssh_public_keys` of a user whose `username` isn't valid"},
		},
		"written in the configuration": {
			"{ username = \"ops\", ssh_public_keys = [<<EOK\n" + block + "EOK\n] }",
			[]string{"key 1 in the `ssh_public_keys` of user \"ops\" looks like a private key"},
		},
		"written beside a wrong username": {
			"{ username = \"Ops\", ssh_public_keys = [<<EOK\n" + block + "EOK\n] }",
			[]string{`Got "Ops".`},
		},
		"with a null username": {
			`{ username = null, ssh_public_keys = [file("id_ed25519")] }`,
			[]string{"Must set a configuration value for the ssh_access.username attribute"},
		},
		"written with a null username": {
			"{ username = null, ssh_public_keys = [<<EOK\n" + block + "EOK\n] }",
			[]string{"Must set a configuration value for the ssh_access.username attribute"},
		},
		"write-only": {
			"{ username = \"ops\" }]\nssh_public_keys_wo = { ops = [" + good + ", file(\"id_ed25519\")] }\ndepends_on = [",
			[]string{"Key 2 in the `ssh_public_keys_wo` of user \"ops\" looks like a private key"},
		},
		"written as write-only": {
			"{ username = \"ops\" }]\nssh_public_keys_wo = { ops = [<<EOK\n" + block + "EOK\n] }\ndepends_on = [",
			[]string{"Key 1 in the `ssh_public_keys_wo` of user \"ops\" looks like a private key"},
		},
		"too many": {
			`{ username = "ops", ssh_public_keys = [for i in range(33) : var.key] }`,
			[]string{"ssh_access.ssh_public_keys list must contain at least 1 elements and at most 32 elements"},
		},
	} {
		for kind, head := range resources {
			t.Run(kind+" "+name, func(t *testing.T) {
				t.Parallel()
				c := newCLIRun(t)
				c.addEnv("TF_VAR_key", block)
				writeFile(t, filepath.Join(c.dir, "id_ed25519"), block)
				c.write(formatHCL("variable \"key\" {\n  type      = string\n  sensitive = true\n}\n" + head + "ssh_access = [" + tc.users + "]\n}\n"))
				out := c.combined("DEBUG", "plan")
				asJSON, _ := c.run("plan", "-json")
				if strings.Contains(out, body) || strings.Contains(asJSON, body) {
					t.Error("the output has the private key")
				}
				mustSay(t, name, strings.ReplaceAll(out, body, "<KEY>"), tc.wants...)
			})
		}
	}
}
