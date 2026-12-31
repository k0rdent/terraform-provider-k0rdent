package realapi

import (
	"os"
	"strings"
	"testing"
)

func TestWorkloadKubeconfigRefusesExternalCredentials(t *testing.T) {
	n := walkthroughNodes{dir: t.TempDir()}
	for _, fields := range []string{
		"exec: {command: inert-test-value}",
		"Exec: {command: inert-test-value}",
		"auth-provider: {name: inert-test-value}",
		"tokenFile: inert-test-value",
		"client-key: inert-test-value",
		"client-certificate: inert-test-value",
	} {
		t.Run(fields, func(t *testing.T) {
			raw := "users:\n- name: workload\n  user:\n    " + fields + "\n"
			file, err := n.saveKubeconfig([]byte(raw))
			if err == nil || file != "" || strings.Contains(err.Error(), "inert-test-value") {
				t.Fatalf("expected a refusal before writing a credential file, got path %q and error %v", file, err)
			}
		})
	}
	files, err := os.ReadDir(n.dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("expected no credential files, got %d and %v", len(files), err)
	}
}
