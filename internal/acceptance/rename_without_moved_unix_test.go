//go:build unix

package acceptance

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// unmovedRename renames a resource without a `moved` block. The old address's
// delete waits for the replacement of terraform_data.gate, whose destroy reads
// from a pipe that the test opens.
type unmovedRename struct {
	*cliRun
	recorder   *pipelineRecorder
	path, addr string
	config     func(label, display string) string
}

const oldAddressLabel, newAddressLabel = "old", "new"

func newUnmovedRename(t *testing.T, resourceType, name, path string, config func(label, display string) string) unmovedRename {
	t.Helper()
	r := unmovedRename{cliRun: newCLIRun(t), recorder: newPipelineRecorder(t, endpoint), path: path, addr: resourceType + ".", config: config}
	r.addEnv(provider.EnvVar("ENDPOINT"), r.recorder.endpoint)
	r.addEnv("TF_VAR_create_token", name)
	if err := syscall.Mkfifo(filepath.Join(r.dir, "gate"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.write(r.with(oldAddressLabel, "before", "  depends_on       = ["+r.addr+oldAddressLabel+"]\n"))
	r.must("apply", "-auto-approve")
	return r
}

func (r unmovedRename) with(label, display, gateDepends string) string {
	return claimTokenVariable + r.config(label, display) + string(hclwrite.Format(fmt.Appendf(nil, `
resource "terraform_data" "gate" {
  triggers_replace = %q
%s  provisioner "local-exec" {
    when    = destroy
    command = "read -r _ < gate"
  }
}
`, label, gateDepends)))
}

// applyWithTheDeleteDuringTheTakeover starts the delete at the old address
// while the takeover update is pending. It delays the update response until
// Terraform reports the outcome of the delete.
func (r unmovedRename) applyWithTheDeleteDuringTheTakeover() (ended string, out string, failed bool) {
	r.t.Helper()
	held := r.recorder.holdAcceptedWrite(r.t, http.MethodPatch, r.path)
	go func() {
		<-held.accepted
		gate, err := os.OpenFile(filepath.Join(r.dir, "gate"), os.O_WRONLY, 0)
		if err != nil {
			r.t.Error(err)
			return
		}
		_, _ = fmt.Fprintln(gate, "go")
		_ = gate.Close()
	}()
	cmd := r.command("apply", "-auto-approve", "-json")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		r.t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	var all strings.Builder
	lines := bufio.NewScanner(stdout)
	lines.Buffer(nil, 1<<22)
	for lines.Scan() {
		all.WriteString(lines.Text() + "\n")
		var m struct {
			Type string `json:"type"`
			Hook struct {
				Resource struct {
					Addr string `json:"addr"`
				} `json:"resource"`
			} `json:"hook"`
		}
		if json.Unmarshal(lines.Bytes(), &m) != nil || m.Hook.Resource.Addr != r.addr+oldAddressLabel || ended != "" {
			continue
		}
		if m.Type == "apply_errored" || m.Type == "apply_complete" {
			ended = m.Type
			close(held.release)
		}
	}
	err = cmd.Wait()
	if ended == "" {
		r.t.Fatalf("the old address's delete never ended:\n%s", all.String())
	}
	return ended, all.String(), err != nil
}

// TestAccRenameWithoutMoved_ADeleteDuringTheTakeoverKeepsTheObject checks that
// a delete during takeover fails and leaves the old row in state. Once takeover
// finishes, the next apply removes that row. Neither apply deletes the object.
func TestAccRenameWithoutMoved_ADeleteDuringTheTakeoverKeepsTheObject(t *testing.T) {
	fakeOnly(t, "it holds an answer of the fake back")
	t.Parallel()
	for _, tc := range []struct {
		name, resourceType, collection string
		config                         func(name, label, display string) string
	}{
		{"cluster", clusterType, "/compute/clusters", func(name, label, display string) string {
			return claimClusterConfig(label, name, display, 1, claimTokenInput)
		}},
		{"network", networkType, "/networking/networks", func(name, label, display string) string {
			config := strings.Replace(evpnConfig(name, display), `"test"`, fmt.Sprintf("%q", label), 1)
			return string(hclwrite.Format([]byte(strings.Replace(config, "  display_name", claimTokenInput+"  display_name", 1))))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "acc-unmoved-" + tc.name
			r := newUnmovedRename(t, tc.resourceType, name, projectAPIPath(tc.collection+"/"+name), func(label, display string) string {
				return tc.config(name, label, display)
			})
			uid := fakeUID(t, r.path)
			r.write(r.with(newAddressLabel, "after", ""))
			ended, out, failed := r.applyWithTheDeleteDuringTheTakeover()
			if ended != "apply_errored" || !failed {
				t.Fatalf("the old address's delete ended with %s:\n%s", ended, out)
			}
			mustSay(t, "the apply", out, "is moving to another address", "Nothing was deleted", "`moved`")
			for _, label := range []string{oldAddressLabel, newAddressLabel} {
				if got := r.heldUID(r.addr + label); got != uid {
					t.Errorf("the row of %s holds %q, want %s", label, got, uid)
				}
			}
			r.must("apply", "-auto-approve")
			if got := fakeUID(t, r.path); got != uid {
				t.Errorf("the object went from UID %s to %s", uid, got)
			}
			if rows := r.must("state", "list"); strings.Contains(rows, r.addr+oldAddressLabel) || !strings.Contains(rows, r.addr+newAddressLabel) {
				t.Errorf("the next apply left these rows:\n%s", rows)
			}
			r.step("one more plan", 0, "No changes", "plan", "-detailed-exitcode")
			for _, sent := range r.recorder.snapshot() {
				if sent.method == http.MethodDelete {
					t.Errorf("sent %s %s", sent.method, sent.path)
				}
			}
			// Without the gate's block, its destroy waits for nothing.
			r.write(claimTokenVariable + tc.config(name, newAddressLabel, "after"))
			r.must("destroy", "-auto-approve")
		})
	}
}
