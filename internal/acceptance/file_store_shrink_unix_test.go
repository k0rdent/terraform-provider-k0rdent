//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

func TestAccFileStoreResize_RefusesUnplannedShrink(t *testing.T) {
	t.Parallel()
	r := newResizeRun(t, "rs-late-size")
	r.config("plain", 2048, oneConsumer)
	r.must("apply", "-auto-approve")
	plan := r.planUnknownStoreSize(fileStoreConfig(r.name, "plain", 512, oneConsumer))
	out := r.refusesUnplannedShrink()
	mustSay(t, "the refused apply", out, "Error: Provider produced inconsistent final plan", ".planned_capacity_decrease", "This is a bug in the provider")
	if t.Failed() {
		return
	}
	r.must("plan", "-destroy")
	r.replanShrink()
	mustSay(t, "the plan", plan, "The file store size is unknown", "Provider produced inconsistent final plan",
		"Plan again when the new size is known")
}

func TestAccFileStoreResize_ResumeRefusesUnplannedShrink(t *testing.T) {
	t.Parallel()
	r := newResizeRun(t, "rs-resume-late-size")
	r.write(addLifecycleTimeout(fileStoreConfig(r.name, createsSlowly, 2048, oneConsumer), `"1s"`))
	r.apply("the interrupted create", 1, "The file store is still being created")
	r.must("untaint", fileStoreAddr)
	r.planUnknownStoreSize(addLifecycleTimeout(fileStoreConfig(r.name, createsSlowly, 512, oneConsumer), `"2m"`))
	r.refusesUnplannedShrink()
	if !t.Failed() {
		r.replanShrink()
	}
}

func (r *resizeRun) planUnknownStoreSize(config string) string {
	r.t.Helper()
	config = strings.Replace(config,
		"capacity_gib = 512", "capacity_gib = terraform_data.size.output", 1)
	r.write(config + "resource \"terraform_data\" \"size\" { input = 512 }\n")
	out := r.must("plan", "-no-color", "-out=shrink.tfplan")
	mustSay(r.t, "the plan", out, "capacity_gib = 2048 -> (known after apply)")
	if strings.Contains(out, "The file store's size goes down") {
		r.t.Errorf("the plan warns about a decrease it cannot show:\n%s", out)
	}
	return out
}

func TestAccFileStoreResize_TakeoverRefusesUnplannedShrink(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		size        int
		afterReplan bool
	}{
		{name: "grew", size: 512},
		{name: "grew after a warning", size: 1024},
		{name: "appeared"},
		{name: "late id", size: 2048},
		{name: "grew after the final plan read", size: 512, afterReplan: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			token := "rs-claim-" + strings.ReplaceAll(tc.name, " ", "-")
			id := recovery.DeriveCreateID(accProject, accRegion, recovery.KindFileStore, token)
			r := newResizeRun(t, id)
			if tc.size != 0 {
				r.seedStore(tc.size)
			}
			want := strings.Replace(fileStoreConfig(id, "plain", 512, oneConsumer),
				fmt.Sprintf("id           = %q", id), fmt.Sprintf("create_token = %q", token), 1)
			if tc.name == "late id" {
				want = strings.Replace(fileStoreConfig(id, "plain", 512, oneConsumer),
					fmt.Sprintf("id           = %q", id), fmt.Sprintf("id = terraform_data.name.output\n  adopt_uid = %q", fakeUID(t, r.path)), 1)
				want += fmt.Sprintf("resource \"terraform_data\" \"name\" { input = %q }\n", id)
			}
			r.write(want)
			out := r.must("plan", "-no-color", "-out=shrink.tfplan")
			if tc.size == 1024 {
				mustSay(t, "the plan", out, "`capacity_gib` goes from 1024 to 512")
			} else if strings.Contains(out, "The file store's size goes down") {
				t.Errorf("the plan warns about a decrease it cannot show:\n%s", out)
			}
			if tc.size == 0 {
				r.seedStore(2048)
			} else if tc.size != 2048 {
				mustSend(t, http.MethodPatch, r.path, `{"capacityGiB":2048}`)
				r.untilOperation("succeeded")
			}
			if tc.afterReplan {
				// The final plan sees the old size. The claim must check its own read.
				var first sync.Once
				r.set(func() {
					r.edit = func(row map[string]any) {
						first.Do(func() { row["capacityGiB"] = float64(tc.size) })
					}
				})
			}
			out = r.refusesUnplannedShrink()
			if tc.afterReplan {
				mustSay(t, "the claim", out, "The plan didn't show this file store decrease")
			}
			if t.Failed() {
				return
			}
			r.replanShrink()
		})
	}
}

func (r *resizeRun) seedStore(size int) {
	r.t.Helper()
	if err := postFake(projectAPIPath("/storage/file-stores"),
		fmt.Sprintf(`{"id":%q,"displayName":"plain","shareType":"general","capacityGiB":%d}`, r.name, size)); err != nil {
		r.t.Fatal(err)
	}
	r.untilOperation("succeeded")
}

func TestAccFileStoreResize_ReplacementWithLessCapacity(t *testing.T) {
	t.Parallel()
	const token = "rs-replace-smaller"
	id := recovery.DeriveCreateID(accProject, accRegion, recovery.KindFileStore, token)
	r := newResizeRun(t, id)
	config := func(size int) string {
		return strings.Replace(fileStoreConfig(id, "plain", size, oneConsumer),
			fmt.Sprintf("id           = %q", id), fmt.Sprintf("create_token = %q\n  allow_replace = true", token), 1)
	}
	r.write(config(2048))
	r.must("apply", "-auto-approve")
	uid := fakeUID(t, r.path)
	r.write(config(512))
	r.must("plan", "-replace="+fileStoreAddr, "-out=replace.tfplan")
	r.must("apply", "replace.tfplan")
	if fakeUID(t, r.path) == uid || r.sent(512) != 0 {
		t.Error("the replacement resized the old store")
	}
	r.settledAt(512)
}

func (r *resizeRun) refusesUnplannedShrink() string {
	r.t.Helper()
	before := r.sent(512)
	out, code := r.runCode("apply", "-no-color", "shrink.tfplan")
	if code != 1 {
		r.t.Errorf("the saved plan exited %d, want 1:\n%s", code, out)
	}
	mustSay(r.t, "the refused apply", out, "2048 GiB", "512 GiB", "Plan again")
	if r.sent(512) != before {
		r.t.Error("a PATCH with 512 GiB reached the fake")
	}
	return out
}

func (r *resizeRun) replanShrink() {
	r.t.Helper()
	r.step("plan the decrease", 0, "`capacity_gib` goes from 2048 to 512", "plan", "-out=reviewed.tfplan")
	r.must("apply", "reviewed.tfplan")
	r.settledAt(512)
}
