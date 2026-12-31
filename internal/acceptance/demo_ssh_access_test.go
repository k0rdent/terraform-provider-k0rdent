package acceptance

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
)

func TestAccDemo_NICoInstanceGroup(t *testing.T) {
	t.Parallel()
	c, api, _, _ := newOwnFakeRun(t, func(o *fakeserver.Options) { o.VPCWaitTestTypes = true })
	files, err := filepath.Glob("../../examples/demo/*.tf")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		config, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(c.dir, filepath.Base(file)), string(config))
	}
	c.addEnv("TF_VAR_endpoint", api.endpoint)
	c.addEnv("TF_VAR_cluster_type_id", "bare-metal-nico")
	c.addEnv("TF_VAR_host_ssh_public_key", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBmp6b9eead9KG+K/3fmxntRsFaanrf2V9865hkrILhL demo-test")

	const target = "-target=k0rdent_instance_group.demo"
	t.Cleanup(func() { c.must("destroy", "-auto-approve", target) })
	c.must("apply", "-auto-approve", target)
	mustSay(t, "instance group", c.must("state", "show", "k0rdent_instance_group.demo"), "tf-demo-hosts", "ssh_access", `username = "demo"`)
}
