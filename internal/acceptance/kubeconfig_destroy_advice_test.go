package acceptance

import "testing"

func TestAccKubeconfig_RefusedOpenDuringDestroy(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it reads a missing cluster")
	for _, block := range []string{"ephemeral", "data"} {
		t.Run(block, func(t *testing.T) {
			t.Parallel()
			checkKubeconfigDestroyAdvice(t, block)
		})
	}
}

func checkKubeconfigDestroyAdvice(t *testing.T, block string) {
	t.Helper()
	c := newCLIRun(t)
	const managed = `resource "terraform_data" "keep" { input = "keep" }`
	c.write(managed)
	c.must("apply", "-auto-approve")
	c.write(managed + "\n\n" + block + ` "k0rdent_cluster_kubeconfig" "missing" {
  cluster_id = "missing-for-destroy"
}
`)
	out, code := c.runCode("destroy", "-auto-approve")
	if code != 1 {
		t.Fatalf("plain destroy exited %d, want refusal:\n%s", code, out)
	}
	mustSay(t, "plain destroy", out, "missing-for-destroy", "404 Not Found")
	mustSay(t, "row after refused destroy", c.must("state", "list"), "terraform_data.keep")

	c.must("destroy", "-refresh=false", "-auto-approve")
	requireNoManagedState(t, c)
	mustSay(t, "refusal advice", out, "terraform destroy -refresh=false")
}
