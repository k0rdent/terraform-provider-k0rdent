package acceptance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccSSHAccess_TraceOmitsKeys(t *testing.T) {
	fakeOnly(t, "it supplies a private key and traces requests to the fake API")
	t.Parallel()
	for _, resource := range []struct {
		name   string
		config func(string, string) string
	}{
		{"cluster", clusterSSHConfig},
		{"group", sshAccessConfig},
	} {
		t.Run(resource.name, func(t *testing.T) {
			c := newCLIRun(t)
			logPath := filepath.Join(c.dir, "terraform.trace")
			c.addEnv("TF_LOG", "TRACE")
			c.addEnv("TF_LOG_PATH", logPath)
			name := "acc-ssh-trace-" + resource.name

			block, privateMarker := generatedPrivateKey(t)
			c.addEnv("TF_VAR_key", block)
			c.write("variable \"key\" {\n  type = string\n  sensitive = true\n}\n" +
				resource.config(name, "{ username = \"ops\", ssh_public_keys = [var.key] }"))
			out, ok := c.run("plan")
			if ok || strings.Contains(out, privateMarker) {
				t.Error("plan must refuse the private key without printing it")
			}
			mustSay(t, "private key plan", strings.ReplaceAll(out, privateMarker, "<KEY>"), "looks like a private key")

			c.write(resource.config(name, sshZoe))
			c.destroyOnCleanup()
			for _, args := range [][]string{{"plan"}, {"apply", "-auto-approve"}, {"destroy", "-auto-approve"}} {
				if _, ok := c.run(args...); !ok {
					t.Fatalf("%s failed with a public key", args[0])
				}
			}
			requireNoManagedState(t, c)

			trace, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(trace), "Calling provider defined validator.List") {
				t.Fatal("validation trace is missing")
			}
			for _, key := range []struct{ kind, marker string }{
				{"private", privateMarker},
				{"first public", "ILtyRynZeYirXq5ccQxlj1Yu9ZEKlIxD2TfRiRXiGlgB"},
				{"second public", "IBmp6b9eead9KG+K/3fmxntRsFaanrf2V9865hkrILhL"},
			} {
				if strings.Contains(string(trace), key.marker) {
					t.Errorf("the CLI trace contains the %s SSH key", key.kind)
				}
			}
		})
	}
}
