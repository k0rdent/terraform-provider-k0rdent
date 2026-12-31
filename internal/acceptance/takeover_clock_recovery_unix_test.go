//go:build unix

package acceptance

import (
	"encoding/base64"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccTakeoverClock_ReimportAfterRefusedDeposedDelete(t *testing.T) {
	fakeOnly(t, "it checks recovery of a stopped replacement against the fake")
	t.Parallel()
	const id = "acc-takeover-clock-reimport"
	tc := orderedRowKinds(id)[0]
	r := stopOrderedReplacement(t, tc, id)
	// The helper already fixed the dependent's provisioner. Clear its taint
	// so the plan after reimport tests recovery of the network alone.
	r.c.must("untaint", "terraform_data.dep")
	address := tc.resource + ".test"
	setTakeoverClockMark(t, r.c, address, false, "20250101T000000.000000000-current")
	setTakeoverClockMark(t, r.c, address, true, "20250102T000000.000000000-fast-runner")
	out := r.refuses("apply", "-auto-approve", serialRows)
	if rows := r.c.rowsAt(address); len(rows) != 2 {
		t.Fatalf("the refused apply left %d rows, want two", len(rows))
	}
	mustSay(t, "the refused apply", out, "deposed object", "removes both copies",
		"terraform state pull > takeover.tfstate", "terraform import '<address>' '<import-id>'", "terraform plan")
	if strings.Contains(flatText(out), "The other address took it over later") {
		t.Fatalf("the error assumes the deposed copy has another address:\n%s", out)
	}
	t.Logf("refused apply exited 1, kept both rows and sent no DELETE:\n%s", out)
	reimportClockRow(t, r, address)
	r.destroys("plain")
	r.requireDeletes(1)
}

func reimportClockRow(t *testing.T, r *orderedRows, address string) {
	t.Helper()
	c := r.c
	writeFile(t, filepath.Join(c.dir, "takeover.tfstate"), c.must("state", "pull"))
	before := len(r.recorder.snapshot())
	c.must("state", "rm", address)
	if rows := c.rowsAt(address); len(rows) != 0 {
		t.Fatalf("state rm left %d rows, want zero", len(rows))
	}
	c.must("import", address, r.id)
	r.requireBoundUID(address, r.uid)
	if rows := c.rowsAt(address); len(rows) != 1 {
		t.Fatalf("import left %d rows, want one", len(rows))
	}
	c.must("plan", "-detailed-exitcode", serialRows)
	c.must("apply", "-auto-approve", serialRows)
	for _, request := range r.recorder.snapshot()[before:] {
		if request.path == r.api && request.method != http.MethodGet {
			t.Errorf("recovery sent %s %s", request.method, request.path)
		}
	}
}

func setTakeoverClockMark(t *testing.T, c *cliRun, address string, deposed bool, mark string) {
	t.Helper()
	state, raw, private := readTakeoverRow(t, c, address, deposed)
	private["taken_over"] = mustJSON(t, mark)
	before := base64.StdEncoding.EncodeToString(raw)
	after := base64.StdEncoding.EncodeToString(mustJSON(t, private))
	if strings.Count(state, before) != 1 {
		t.Fatalf("the private data of %s does not identify exactly one row", address)
	}
	writeFile(t, filepath.Join(c.dir, "clock.tfstate"), strings.Replace(state, before, after, 1))
	c.must("state", "push", "-force", "clock.tfstate")
}
