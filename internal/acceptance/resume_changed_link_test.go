package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccFileStore_ResumeChangedLink(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	if realAPI {
		t.Fatal("local fake required")
	}

	const name = "acc-resume-changed-link"
	const consumer = "terraform_data.consumer"
	store := fileStoreType + ".test"
	path := "/v1/regions/" + accRegion + "/projects/" + accProject + "/storage/file-stores/" + name
	changed := "https://api.example.invalid" + path
	tr := newLifecycleTrace(t, name)
	c := tr.c
	config := func(budget, input string) {
		hcl := addLifecycleTimeout(fileStoreConfig(name, createsSlowly, 1024, "{}"), budget)
		c.write(hcl + fmt.Sprintf("\nresource \"terraform_data\" \"consumer\" { input = %s }\n", input))
	}

	// Seed an existing consumer. Its update must be blocked even though
	// the saved plan has a concrete value for the referenced link.
	config(`"1s"`, `"original"`)
	c.must("apply", "-auto-approve", "-target="+consumer)
	c.destroyOnCleanup()
	tr.expect(1, "apply", "-auto-approve")
	c.must("untaint", store)
	config(`"2m"`, fmt.Sprintf(`"next:${%s.self_link}"`, store))

	savePlan := func(file, link, storeAction string) {
		t.Helper()
		c.must("plan", "-out="+file)
		raw, err := c.command("show", "-json", file).Output()
		if err != nil {
			t.Fatal(err)
		}
		var plan struct {
			Changes []struct {
				Address string
				Change  struct {
					Actions       []string
					Before, After map[string]any
				}
			} `json:"resource_changes"`
		}
		if err := json.Unmarshal(raw, &plan); err != nil {
			t.Fatal(err)
		}
		var sawStore, sawConsumer bool
		for _, resource := range plan.Changes {
			change := resource.Change
			action := strings.Join(change.Actions, ",")
			switch resource.Address {
			case store:
				sawStore = true
				if action != storeAction || change.Before["self_link"] != link || change.After["self_link"] != link {
					t.Fatalf("%s: unexpected store %s, link %v -> %v", file, action, change.Before["self_link"], change.After["self_link"])
				}
			case consumer:
				sawConsumer = true
				if action != "update" || change.Before["input"] != "original" || change.After["input"] != "next:"+link {
					t.Fatalf("%s: unexpected consumer %s, input %v -> %v", file, action, change.Before["input"], change.After["input"])
				}
			}
		}
		if !sawStore || !sawConsumer {
			t.Fatalf("%s: missing store or consumer", file)
		}
	}
	savePlan("resume.tfplan", path, "update")

	// Leave the first active poll alone and change the confirmation.
	var active atomic.Int32
	tr.setEdit(func(resp *http.Response) error {
		return editClusterRead(resp, path, func(row map[string]any) int {
			if row["state"] == "active" && active.Add(1) >= 2 {
				row["selfLink"] = changed
			}
			return http.StatusOK
		})
	})
	cmd := c.command("apply", "-no-color", "resume.tfplan")
	out, applyErr := cmd.CombinedOutput()
	if applyErr == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 || active.Load() < 2 {
		t.Fatalf("expected failed resume after confirmation, got %v and %d active reads:\n%s", applyErr, active.Load(), out)
	}
	mustSay(t, "resume", string(out), "self_link", "Plan again")

	// Inspect persisted state before any refresh can repair a stale error result.
	checkState := func(input string) {
		t.Helper()
		reads := active.Load()
		var state struct {
			Values struct {
				Root struct {
					Resources []struct {
						Address string
						Values  map[string]any
					}
				} `json:"root_module"`
			}
		}
		raw, err := c.command("show", "-json").Output()
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &state); err != nil {
			t.Fatal(err)
		}
		if active.Load() != reads {
			t.Fatal("state inspection refreshed the file store")
		}
		want := map[string]map[string]string{
			store:    {"id": name, "state": "active", "self_link": changed, "etag": "rev-2"},
			consumer: {"input": input, "output": input},
		}
		for _, resource := range state.Values.Root.Resources {
			addr := resource.Address
			attrs, ok := want[addr]
			if !ok {
				continue
			}
			for key, value := range attrs {
				if got := resource.Values[key]; got != value {
					t.Fatalf("%s.%s = %v, want %q", addr, key, got, value)
				}
			}
			delete(want, addr)
		}
		if len(want) != 0 {
			t.Fatalf("missing state for %v", want)
		}
	}
	checkState("original")

	// Persist the changed link in the fake before retrying. The retry and its
	// refresh-only check should see the same link through ordinary reads.
	harnessPath := "/_harness/regions/" + accRegion + "/projects/" + accProject + "/file-stores/" + name + "/absolute-self-link"
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint+harnessPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+fakeOwnerToken)
	res, err := harnessHTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("persist revised file store link: %s", res.Status)
	}
	tr.setEdit(nil)

	savePlan("retry.tfplan", changed, "no-op")
	tr.expect(0, "apply", "retry.tfplan")
	checkState("next:" + changed)
	c.must("plan", "-detailed-exitcode")
}
