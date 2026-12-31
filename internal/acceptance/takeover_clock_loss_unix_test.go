//go:build unix

package acceptance

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccAddressLoss_OrderedTakeover(t *testing.T) {
	fakeOnly(t, "it checks deletes at the fake")
	t.Parallel()
	const id = "acc-address-loss-ordered-clock"
	tc := orderedRowKinds(id)[0]
	a := tc.resource + ".a"
	r := newOrderedRows(t, tc)
	block := strings.TrimSuffix(orderedRowBlock(tc, "a", id), "}\n") + "  lifecycle { create_before_destroy = true }\n}\n"
	base := tc.parent + orderedRowGate(id) + block
	r.c.write(base)
	r.c.must("apply", "-auto-approve", serialRows)
	r.recordObject(tc.collection, a)
	r.c.must("apply", "-auto-approve", serialRows, "-replace="+a)
	base += orderedRowProofData(r, id)
	r.c.write(base + orderedRowBlock(tc, "b", id))
	r.c.must("apply", "-auto-approve", serialRows)
	checkMarkOrder(t, r.c.privateState(a), r.c.privateState(tc.resource+".b"))
	r.c.write(base)
	out := r.refuses("plan", serialRows)
	mustSay(t, "the refusal", out, "terraform destroy -refresh=false")
	r.requireBoundUID(a, r.uid)
}

func TestAccAddressLoss_SkewedTakeover(t *testing.T) {
	fakeOnly(t, "it checks deletes at the fake")
	t.Parallel()
	tc := orderedRowKinds("acc-address-loss-clock")[0]
	r := removeLaterRow(t, tc, "acc-address-loss-clock")
	a := tc.resource + ".a"
	gate := securityGroupType + ".gate"
	gateUID := r.c.heldUID(gate)
	markFromFastClock(t, r.c, a, false)
	deletes := countRequests(t, http.MethodDelete, r.api)
	plan, code := r.c.runCode("plan", serialRows, "-out=skew.tfplan")
	if code == 1 {
		mustSay(t, "the refusal", plan, r.uid, "terraform destroy -refresh=false")
		deletes(0)
		return
	}
	if code != 0 {
		t.Fatalf("plan exited %d:\n%s", code, plan)
	}
	if strings.Contains(plan, "This plan can delete an object with two takeover marks") {
		mustSay(t, "the plan warning", flatText(plan), r.uid, "applying it will delete the object for both addresses")
		r.c.must("state", "rm", tc.resource+".b")
		r.c.must("apply", "-auto-approve", serialRows)
	} else {
		r.c.must("apply", serialRows, "skew.tfplan")
	}
	if status, _, err := readFake(r.api); status != http.StatusOK || err != nil {
		t.Fatalf("removing the later address deleted %s while %s still held it (%d, %v):\n%s", r.uid, a, status, err, plan)
	}
	deletes(0)
	r.requireBoundUID(a, r.uid)
	r.c.requireRow(gate, gateUID, "after the apply")
	if got := fakeUID(t, r.api); got != r.uid {
		t.Fatalf("the kept address has UID %q, want %q", got, r.uid)
	}
}

func TestAccAddressLoss_SkewedDeposedCopy(t *testing.T) {
	fakeOnly(t, "it resumes a stopped replacement against the fake")
	t.Parallel()
	for _, tc := range []struct {
		name, check string
		flags       []string
	}{
		{name: "serial", flags: []string{serialRows}, check: "serial-no-refresh"},
		{name: "parallel", check: "serial-no-refresh"},
		{name: "clean-plan", flags: []string{serialRows}},
		{name: "plain-destroy", flags: []string{serialRows}, check: "plain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "acc-address-loss-deposed-clock-" + tc.name
			kind := orderedRowKinds(id)[0]
			r := stopOrderedReplacement(t, kind, id)
			t.Cleanup(func() {
				if t.Failed() {
					r.c.must("destroy", "-auto-approve", serialRows)
				}
			})
			address := kind.resource + ".test"
			markFromFastClock(t, r.c, address, true)
			r.c.must(append([]string{"apply", "-auto-approve"}, tc.flags...)...)
			r.requireKept()
			r.requireBoundUID(address, r.uid)
			if tc.check == "" {
				r.c.must("plan", "-detailed-exitcode")
			} else {
				r.destroys(tc.check)
				r.requireDeletes(1)
			}
		})
	}
}

func TestAccAddressLoss_SavedReplacementRecovery(t *testing.T) {
	fakeOnly(t, "it resumes a stopped replacement against the fake")
	t.Parallel()
	for _, mode := range []string{"clean-plan", "plain-destroy", "no-refresh-destroy"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			id := "acc-address-loss-saved-" + mode
			tc := orderedRowKinds(id)[0]
			r := newOrderedRows(t, tc)
			address := tc.resource + ".test"
			r.c.addEnv("TF_VAR_create_token", id)
			base := orderedReplacementConfig(tc, id, "")
			r.c.write(base)
			r.c.must("apply", "-auto-approve", serialRows)
			r.recordObject(tc.collection, address)
			r.c.must("apply", "-auto-approve", serialRows, "-replace="+address)
			leaveSplitDeposed(t, r.c, base, address, "apply", serialRows)
			checkMarkOrder(t, takeoverRowPrivate(t, r.c, address, true), takeoverRowPrivate(t, r.c, address, false))
			plan := r.c.must("plan", serialRows, "-out=saved.tfplan")
			mustSay(t, "the recovery plan", plan, address+" will be updated in-place", "deposed object")
			r.c.must("apply", serialRows, "saved.tfplan")
			r.requireKept()
			r.requireBoundUID(address, r.uid)
			if rows := r.c.rowsAt(address); len(rows) != 1 {
				t.Fatalf("the recovered address holds %+v, want one row", rows)
			}
			switch mode {
			case "clean-plan":
				r.c.must("plan", "-detailed-exitcode")
			case "plain-destroy":
				r.destroys("plain")
				r.requireDeletes(1)
			case "no-refresh-destroy":
				r.destroys("no-refresh")
			}
		})
	}
}

func checkMarkOrder(t *testing.T, older, newer map[string][]byte) {
	t.Helper()
	first, second := string(older["taken_over"]), string(newer["taken_over"])
	if first == "" || first >= second {
		t.Fatalf("expected distinct takeover marks in creation order, got %q then %q", first, second)
	}
}

// markFromFastClock alters only ownership ordering, leaving the object's UID
// and the row's configuration untouched.
func markFromFastClock(t *testing.T, c *cliRun, address string, deposed bool) {
	t.Helper()
	state, raw, private := readTakeoverRow(t, c, address, deposed)
	private["taken_over"] = mustJSON(t, "20990101T000000.000000000-fast-runner")
	before := base64.StdEncoding.EncodeToString(raw)
	after := base64.StdEncoding.EncodeToString(mustJSON(t, private))
	if strings.Count(state, before) != 1 {
		t.Fatalf("the original private data of %s does not identify exactly one row", address)
	}
	writeFile(t, filepath.Join(c.dir, "skewed.tfstate"), strings.Replace(state, before, after, 1))
	c.must("state", "push", "-force", "skewed.tfstate")
}

func takeoverRowPrivate(t *testing.T, c *cliRun, address string, deposed bool) map[string][]byte {
	t.Helper()
	_, _, private := readTakeoverRow(t, c, address, deposed)
	return private
}

func readTakeoverRow(t *testing.T, c *cliRun, address string, deposed bool) (string, []byte, map[string][]byte) {
	t.Helper()
	state := c.must("state", "pull")
	var snapshot struct {
		Resources []struct {
			Type, Name string
			Instances  []struct {
				Private []byte
				Deposed string
			}
		}
	}
	if err := json.Unmarshal([]byte(state), &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, resource := range snapshot.Resources {
		if resource.Type+"."+resource.Name != address {
			continue
		}
		for _, row := range resource.Instances {
			if (row.Deposed != "") != deposed {
				continue
			}
			var private map[string][]byte
			if err := json.Unmarshal(row.Private, &private); err != nil {
				t.Fatal(err)
			}
			return state, row.Private, private
		}
	}
	t.Fatalf("no matching row for %s (deposed=%t)", address, deposed)
	return "", nil, nil
}
