package acceptance

import (
	"fmt"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestAccCompute_ReplacementWithLatePoolCount(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	for _, kind := range []struct{ resource, short, count string }{
		{clusterType, "cluster", "node_count"},
		{instanceGroupType, "group", "size"},
	} {
		for _, tc := range []struct {
			name     string
			taint    bool
			first    bool
			changeID bool
			count    int
		}{
			{name: "tainted", taint: true, count: 20},
			{name: "tainted-new-id", taint: true, changeID: true, count: 20},
			{name: "forced", count: 20},
			{name: "create-first", first: true, changeID: true, count: 20},
			{name: "valid", count: 3},
		} {
			t.Run(kind.short+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				id := "acc-late-" + kind.short + "-" + tc.name
				newID := id
				if tc.changeID {
					newID += "-new"
				}
				checkReplacementWithLatePoolCount(t, kind.resource, kind.count, id, newID, tc.taint, tc.first, tc.count)
			})
		}
	}
}

func checkReplacementWithLatePoolCount(t *testing.T, kind, countAttr, name, newID string, taint, first bool, count int) {
	t.Helper()
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	address := kind + ".test"
	config := func(id, count string) string {
		return editedObject(kind, id, boundsVersion("gpu-poolgrow", "eeeeeeee", 1),
			fmt.Sprintf("workers = { %s = %s }", countAttr, count),
			fmt.Sprintf("allow_replace = true\n  lifecycle { create_before_destroy = %t }", first))
	}
	initial := config(name, "2")
	c.write(initial)
	c.must("apply", "-auto-approve")
	t.Cleanup(func() {
		c.write(initial)
		c.must("destroy", "-auto-approve")
	})
	before := c.rowsAt(address)
	args := []string{"plan", "-detailed-exitcode", "-out=edit.tfplan"}
	if taint {
		c.must("taint", address)
	} else {
		args = append(args, "-replace="+address)
	}
	c.write(config(newID, "tonumber(terraform_data.count.output)") + fmt.Sprintf("\nresource \"terraform_data\" \"count\" { input = %d }\n", count))
	out, code := c.runCode(args...)
	if code != 2 {
		t.Fatalf("the replacement plan exited %d, want 2:\n%s", code, out)
	}
	mustSay(t, "replacement plan", out, "Warning: A pool count is known only at apply",
		"can't check the count before deleting", "`create_before_destroy`", "a count the plan can see")
	if count == 3 {
		c.must("apply", "edit.tfplan")
		if rows := c.rowsAt(address); len(rows) != 1 || rows[0].uid == before[0].uid {
			t.Fatalf("valid replacement left %v, want a new row after %v", rows, before)
		}
		return
	}
	out, code = c.runCode("apply", "edit.tfplan")
	if code != 1 {
		t.Errorf("the replacement apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "replacement apply", out, "Error: "+poolBoundsSummary)
	rows := c.rowsAt(address)
	if first && (len(rows) != 1 || rows[0].uid != before[0].uid) || !first && len(rows) != 0 {
		t.Errorf("create before destroy = %t left %v after %v", first, rows, before)
	}
}
