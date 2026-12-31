//go:build unix

package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

const (
	tookTheObject   = "Took the object under this ID for the one in state"
	couldNotRecover = "Could not recover a row from v0.1.0"
	withoutRefresh  = "-refresh=false"
)

// firstReleaseRow simulates a row saved when a signal interrupts a v0.1.0
// change. It removes attributes added since v0.1.0, private data, and identity.
func firstReleaseRow(t *testing.T, c *cliRun, address string) {
	t.Helper()
	firstReleaseAttributes(t, c, address)
	editStateInstance(t, c, address, func(instance map[string]json.RawMessage) {
		delete(instance, "private")
		delete(instance, "identity")
	})
}

// firstReleaseAttributes leaves only the UID in a row's private data, as in any
// state that v0.1.0 saved in a run that finished.
func firstReleaseAttributes(t *testing.T, c *cliRun, address string) {
	t.Helper()
	uid := c.privateState(address)["uid"]
	editStateInstance(t, c, address, func(instance map[string]json.RawMessage) {
		instance["private"] = mustJSON(t, []byte(mustJSON(t, map[string][]byte{"uid": uid})))
	})
	editStateRow(t, c, address, func(row map[string]json.RawMessage) {
		for _, name := range []string{"uid", "create_token", "create_receipt_digest", "create_token_digest", "owned_create_token_digest", "on_create_timeout",
			"adopt_only", "api_endpoint", "cluster_ca_certificate", "release_instances"} {
			delete(row, name)
		}
		var pools map[string]map[string]json.RawMessage
		if err := json.Unmarshal(row["node_pool"], &pools); row["node_pool"] == nil || err != nil {
			return
		}
		for _, pool := range pools {
			for _, name := range []string{"labels", "taints", "effective_taints"} {
				delete(pool, name)
			}
		}
		row["node_pool"] = mustJSON(t, pools)
	})
}

// firstReleaseToken rewrites an existing create token in the v0.1.0 format.
func firstReleaseToken(t *testing.T, path string) {
	t.Helper()
	const tag = "terraform-provider-k0rdent/create-token"
	_, body, err := readFake(path)
	var object struct {
		Tags map[string]any `json:"tags"`
	}
	if err != nil || json.Unmarshal(body, &object) != nil {
		t.Fatalf("reading %s: %s %v", path, body, err)
	}
	if object.Tags[tag] == nil {
		return
	}
	object.Tags[tag] = strings.Repeat("0a", 16)
	if err := patchFake(path, string(mustJSON(t, map[string]any{"tags": object.Tags}))); err != nil {
		t.Fatal(err)
	}
}

type rowKind struct {
	name, typeName string
	config         func(name, label string) string
	path           func(name string) string
}

func scopedAPIPath(collection string) func(string) string {
	return func(name string) string {
		return "/v1/regions/" + accRegion + "/projects/" + accProject + collection + "/" + name
	}
}

func rowKinds() []rowKind {
	return []rowKind{
		{"cluster", clusterType, func(name, label string) string {
			s := retagged("")
			s.display = label
			return s.config(name)
		}, clusterAPIPath},
		{"network", networkType, func(name, label string) string {
			return formatted("resource \"" + networkType + "\" \"test\" {\n  id = \"" + name + "\"\n  tags = { label = \"" + label + "\" }\n  evpn = { service_type = \"l3vpn\", vlan_id = \"auto\" }\n}\n")
		}, scopedAPIPath("/networking/networks")},
		{"security group", securityGroupType, func(name, label string) string {
			return formatted("resource \"" + securityGroupType + "\" \"test\" {\n  id = \"" + name + "\"\n  description = \"" + label + "\"\n}\n")
		}, scopedAPIPath("/networking/security-groups")},
		{"instance group", instanceGroupType, func(name, label string) string {
			return strings.Replace(instanceGroupConfig(name, 1), `"acceptance"`, `"`+label+`"`, 1)
		}, scopedAPIPath("/compute/instance-groups")},
		{"file store", fileStoreType, func(name, label string) string {
			return fileStoreConfig(name, label, 512, "{}")
		}, scopedAPIPath("/storage/file-stores")},
	}
}

func (k rowKind) address() string { return k.typeName + ".test" }

// leftByFirstRelease applies a resource of the given kind and simulates UID
// loss during an interrupted v0.1.0 change.
func (k rowKind) leftByFirstRelease(t *testing.T, name string) (c *cliRun, uid string) {
	t.Helper()
	c = newCLIRun(t)
	c.write(k.config(name, "before"))
	c.must("apply", "-auto-approve")
	uid = fakeUID(t, k.path(name))
	firstReleaseToken(t, k.path(name))
	firstReleaseRow(t, c, k.address())
	c.write(k.config(name, "after"))
	return c, uid
}

func TestAccRowWithoutUID_PlainRunsRecoverIt(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it edits state")
	for _, k := range rowKinds() {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			t.Run("apply", func(t *testing.T) {
				t.Parallel()
				name := dashed("uid-apply", k.name)
				c, uid := k.leftByFirstRelease(t, name)
				c.step("plan", 2, tookTheObject, "plan", "-detailed-exitcode")
				c.step("apply", 0, tookTheObject, "apply", "-auto-approve")
				if got := c.heldUID(k.address()); got != uid {
					t.Errorf("state holds UID %q, want %q", got, uid)
				}
				c.step("the next plan", 0, "No changes", "plan", "-detailed-exitcode")
				if out := c.must("destroy", "-auto-approve"); strings.Contains(out, "Took the object") {
					t.Errorf("a recorded UID still warns:\n%s", out)
				}
			})
			t.Run("saved plan", func(t *testing.T) {
				t.Parallel()
				c, _ := k.leftByFirstRelease(t, dashed("uid-saved", k.name))
				c.must("plan", "-out=saved.tfplan")
				c.must("apply", "saved.tfplan")
				c.step("the next plan", 0, "No changes", "plan", "-detailed-exitcode")
				c.must("destroy", "-auto-approve")
			})
			t.Run("destroy", func(t *testing.T) {
				t.Parallel()
				name := dashed("uid-destroy", k.name)
				c, _ := k.leftByFirstRelease(t, name)
				c.step("destroy", 0, tookTheObject, "destroy", "-auto-approve")
				requireNoManagedState(t, c)
				awaitFakeGone(t, k.path(name))
			})
		})
	}
}

func TestAccRowWithoutUID_RunsWithoutARefreshRecoverIt(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it edits state")
	for _, k := range rowKinds() {
		for _, tc := range []struct {
			name  string
			steps [][]string
		}{
			{"apply", [][]string{{"apply", "-auto-approve", withoutRefresh}}},
			{"saved plan", [][]string{{"plan", "-out=saved.tfplan", withoutRefresh}, {"apply", "saved.tfplan"}}},
			{"destroy", [][]string{{"destroy", "-auto-approve", withoutRefresh}}},
			{"saved destroy", [][]string{{"plan", "-destroy", "-out=saved.tfplan", withoutRefresh}, {"apply", "saved.tfplan"}}},
		} {
			t.Run(k.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				name := dashed("uid-norefresh", k.name, tc.name)
				c, _ := k.leftByFirstRelease(t, name)
				for i, step := range tc.steps {
					says := "The apply has to find out whether the object is this one"
					if i == len(tc.steps)-1 {
						says = tookTheObject
					}
					c.step(tc.name, 0, says, step...)
				}
				if strings.Contains(tc.name, "destroy") {
					requireNoManagedState(t, c)
					awaitFakeGone(t, k.path(name))
					return
				}
				c.step("the next plan", 0, "No changes", "plan", "-detailed-exitcode")
				c.must("destroy", "-auto-approve")
			})
		}
	}
}

// TestAccRowWithoutUID_RefusedRowRecoversLater checks that a row saved in the
// current format after failed recovery can still be recovered when the live
// object matches.
func TestAccRowWithoutUID_RefusedRowRecoversLater(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it edits state and tags")
	k := rowKinds()[1]
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"apply", []string{"apply", "-auto-approve"}},
		{"apply without a refresh", []string{"apply", "-auto-approve", withoutRefresh}},
		{"destroy", []string{"destroy", "-auto-approve"}},
		{"destroy without a refresh", []string{"destroy", "-auto-approve", withoutRefresh}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := dashed("uid-later", tc.name)
			c, uid := k.leftByFirstRelease(t, name)
			token := func(value string) {
				t.Helper()
				if err := patchFake(k.path(name), string(mustJSON(t, map[string]any{"tags": map[string]string{"terraform-provider-k0rdent/create-token": value}}))); err != nil {
					t.Fatal(err)
				}
			}
			token("theirs")
			c.step("apply without a refresh", 1, couldNotRecover, "apply", "-auto-approve", withoutRefresh)
			c.write(k.config(name, "after") + formatted("resource \""+securityGroupType+"\" \"other\" {\n  id = \""+name+"-sg\"\n}\n"))
			c.step("apply with another resource", 1, couldNotRecover, "apply", "-auto-approve")
			if out := c.must("state", "list"); !strings.Contains(out, securityGroupType+".other") {
				t.Fatalf("the other resource wasn't saved:\n%s", out)
			}
			if got := fakeUID(t, k.path(name)); got != uid {
				t.Fatalf("the object has UID %q, want %q", got, uid)
			}
			token(strings.Repeat("0a", 16))
			c.step(tc.name, 0, tookTheObject, tc.args...)
			if tc.args[0] == "apply" {
				if got := c.heldUID(k.address()); got != uid {
					t.Errorf("state holds UID %q, want %q", got, uid)
				}
				c.step("the next plan", 0, "No changes", "plan", "-detailed-exitcode")
				c.must("destroy", "-auto-approve")
			}
		})
	}
}

// TestAccRowWithoutUID_EditedRowIsRefused checks that removing a current row's
// UID by hand doesn't qualify it for v0.1.0 recovery.
// A cluster's row has a digest of its token, and the tokens that this version
// writes on a network or security group aren't ones that v0.1.0 writes.
func TestAccRowWithoutUID_EditedRowIsRefused(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it edits state")
	for _, k := range rowKinds()[:3] {
		for _, how := range []string{"deleted", "null", "blank"} {
			t.Run(k.name+"/"+how, func(t *testing.T) {
				t.Parallel()
				name := dashed("uid-edited", k.name, how)
				c := newCLIRun(t)
				c.write(k.config(name, "before"))
				c.must("apply", "-auto-approve")
				whole := c.must("state", "pull")
				editStateRow(t, c, k.address(), func(row map[string]json.RawMessage) {
					switch how {
					case "deleted":
						delete(row, "uid")
					case "null":
						row["uid"] = json.RawMessage("null")
					default:
						row["uid"] = json.RawMessage(`""`)
					}
				})
				editStateInstance(t, c, k.address(), func(instance map[string]json.RawMessage) { delete(instance, "private") })
				c.write(k.config(name, "after"))
				says := "terraform import '<address>' "
				if how != "blank" && k.address() != clusterAddr {
					says = "its create token isn't one that v0.1.0 writes"
				}
				c.leaves(k.path(name), 1, says, "apply", "-auto-approve")
				c.leaves(k.path(name), 1, says, "destroy", "-auto-approve")
				writeFile(t, c.dir+"/whole.tfstate", whole)
				c.must("state", "push", "-force", "whole.tfstate")
				c.must("destroy", "-auto-approve")
			})
		}
	}
}

// Something else deletes the object and makes another under its ID.
func TestAccRowWithoutUID_AnotherObjectIsLeftAlone(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it replaces the object outside Terraform")
	kinds := rowKinds()
	kind := func(name string) rowKind {
		return kinds[slices.IndexFunc(kinds, func(k rowKind) bool { return k.name == name })]
	}
	clusterBody := func(tags string) string {
		return `{"id": %q, "clusterType": "` + clusterTypeRef + `", "tags": ` + tags + `, "nodePools": [{"id": "` + accWorkerPool + `", "nodeCount": 2}]}`
	}
	for _, tc := range []struct{ name, kind, body, why string }{
		{"receipt", "cluster", clusterBody(`{"terraform-provider-k0rdent/create-receipt": "theirs"}`), "its `cluster_type_resolved` differs"},
		{"token", "cluster", clusterBody(`{"terraform-provider-k0rdent/create-token": "theirs"}`), "its create token isn't one that v0.1.0 writes"},
		{"share type", "file store", `{"id": %q, "shareType": "high-speed", "capacityGiB": 512}`, "its `share_type` differs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			k, name := kind(tc.kind), dashed("uid-another", tc.name)
			c, uid := k.leftByFirstRelease(t, name)
			path := k.path(name)
			if status, body, err := callFake(http.MethodDelete, path); err != nil || status >= 300 {
				t.Fatalf("deleting it outside Terraform: %d %s %v", status, body, err)
			}
			awaitFakeGone(t, path)
			if err := postFake(strings.TrimSuffix(path, "/"+name), fmt.Sprintf(tc.body, name)); err != nil {
				t.Fatal(err)
			}
			awaitFakeState(t, path, "active")
			theirs := fakeUID(t, path)
			if theirs == uid {
				t.Fatal("the fake reused the UID")
			}
			t.Cleanup(func() {
				if status, body, err := callFake(http.MethodDelete, path); err != nil || status >= 300 {
					t.Errorf("cleanup: %d %s %v", status, body, err)
					return
				}
				awaitFakeGone(t, path)
				c.must("state", "rm", k.address())
				c.must("destroy", "-auto-approve")
			})
			if out, ok := c.run("apply", "-auto-approve"); ok || !strings.Contains(strings.Join(strings.Fields(strings.ReplaceAll(out, "│", "")), " "), tc.why) {
				t.Errorf("the apply ended %v, want a refusal with %q:\n%s", ok, tc.why, out)
			}
			if out, ok := c.run("destroy", "-auto-approve"); ok {
				t.Errorf("the destroy passed:\n%s", out)
			}
			if got := fakeUID(t, path); got != theirs {
				t.Errorf("the other object has UID %q now, want %q", got, theirs)
			}
		})
	}
}

// TestAccRowWithoutUID_ReceiptIsNoEvidence checks that a receipt tag on the
// cluster doesn't prevent recovery of a v0.1.0 row with matching settings.
func TestAccRowWithoutUID_ReceiptIsNoEvidence(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it edits state and tags")
	k, name := rowKinds()[0], "uid-receipt-only"
	c, uid := k.leftByFirstRelease(t, name)
	tags := fakeTags(t, k.path(name))
	tags[receiptTag] = "theirs"
	if err := patchFake(k.path(name), string(mustJSON(t, map[string]any{"tags": tags}))); err != nil {
		t.Fatal(err)
	}
	c.step("apply", 0, tookTheObject, "apply", "-auto-approve")
	if got := c.heldUID(k.address()); got != uid {
		t.Errorf("state holds UID %q, want %q", got, uid)
	}
	c.step("the next plan", 0, "No changes", "plan", "-detailed-exitcode")
	c.deletesOnce(k.path(name))
}
