//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// A create_before_destroy replacement stopped after its create, by a failing
// dependent or one SIGINT, leaves the deposed copy for the next apply to
// destroy. That apply runs in a new provider process.
//
// Without create_token, the create fails with "already exists", so nothing is
// deposed and the object stays. With a fixed create_token, the create adopts
// the object, and the next apply's deposed delete removes it. That is a known
// gap: closing it needs a receipt on the object, which this provider doesn't
// write. The fixed-token cases assert today's behaviour so a fix shows up here.
func TestAccCreateBeforeDestroy_StoppedReplacement(t *testing.T) {
	fakeOnly(t, "it reads the fake object past the provider after the replacement")
	t.Parallel()
	for _, tc := range cbdReplacementCases()[:2] {
		for _, token := range []bool{false, true} {
			for _, stop := range []string{"dependent-fails", "sigint"} {
				name := fmt.Sprintf("%s/%s/%s", tc.name, map[bool]string{false: "no-token", true: "fixed-token"}[token], stop)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					checkStoppedCBDReplacement(t, tc, token, stop)
				})
			}
		}
	}
}

func checkStoppedCBDReplacement(t *testing.T, tc cbdReplacementCase, token bool, stop string) {
	t.Helper()
	c := newCLIRun(t)
	id := "acc-cbds-" + tc.name[:3] + "-" + map[bool]string{false: "n", true: "t"}[token] + stop[:3]
	recorder := newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	marker := filepath.Join(c.dir, "fail-now")
	extra := "  lifecycle {\n    create_before_destroy = true\n  }\n"
	variable := ""
	if token {
		variable = cbdTokenVariable
		extra = "  create_token = var.create_token\n" + extra
		c.addEnv("TF_VAR_create_token", id+"-token")
	}
	base := tc.config(id)
	end := strings.LastIndex(base, "}")
	command := fmt.Sprintf("if [ -f %q ]; then exit 1; fi", marker)
	if stop == "sigint" {
		command = fmt.Sprintf("if [ -f %q ]; then kill -INT $PPID; sleep 5; fi", marker)
	}
	api := tc.api(id)
	t.Cleanup(func() { tc.cleanup(t, id) })
	c.write(variable + base[:end] + extra + base[end:] + cbdDependent(tc.resource, command))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	uid := liveFakeUID(t, api)
	address := tc.resource + ".test"

	writeFile(t, marker, "x")
	out, code := c.runCode("apply", "-auto-approve", "-no-color", "-replace="+address)
	deposed := strings.Contains(c.must("state", "pull"), `"deposed":`)
	t.Logf("CBD181 stopped %s token=%v %s: first apply exit=%d deposed=%v outcome=%q", tc.name, token, stop, code, deposed, cbdOutcome(out))
	if code == 0 {
		t.Fatalf("the stopped replacement exited 0:\n%s", out)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	mark := recorder.mark()
	out, code = c.runCode("apply", "-auto-approve", "-no-color")
	var deletes []int
	for _, row := range recorder.snapshot()[mark:] {
		if row.method == http.MethodDelete && row.path == api {
			deletes = append(deletes, row.status)
		}
	}
	status, body, err := readFakeStore(api)
	kept := err == nil && status == http.StatusOK && strings.Contains(string(body), uid) && !strings.Contains(string(body), `"deleting"`)
	t.Logf("CBD181 stopped %s token=%v %s: next apply exit=%d deletes=%v kept=%v outcome=%q", tc.name, token, stop, code, deletes, kept, cbdOutcome(out))
	if !token {
		if !kept || len(deletes) > 0 {
			t.Fatalf("the next apply removed the object (DELETEs %v, kept %v):\n%s", deletes, kept, out)
		}
		mustSay(t, "state after the next apply", c.must("state", "show", "-no-color", address), id)
		return
	}
	if !deposed || kept || len(deletes) == 0 {
		t.Fatalf("the known fixed-token gap changed: deposed=%v DELETEs %v kept %v. Update this test and the docs:\n%s",
			deposed, deletes, kept, out)
	}
}
