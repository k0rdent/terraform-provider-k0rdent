package acceptance

import (
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
)

const uncheckedReplacement = "can be deleted before its replacement is checked"

// advisedLifecycle finds the line that the warning tells the user to add to the
// `lifecycle` block.
var advisedLifecycle = regexp.MustCompile("set `([^`]+)` in the `lifecycle` block")

type uncheckedCase struct {
	kind, path string
	// first makes the object. open replaces it by one that needs a value the
	// plan doesn't know, or a security group that the same apply creates.
	first, open string
	// says is the line of the warning about that value, and source the address
	// it comes from. Without says the plan has no warning: every rename of a
	// stack creates what its new objects need.
	says, source string
	// known has the bad value written out, and good works.
	known, good string
	// fails is the collection whose creates all fail.
	fails string
}

func uncheckedCases(t *testing.T) map[string]uncheckedCase {
	t.Helper()
	scope := "/v1/regions/" + accRegion + "/projects/" + accProject
	pools := "/v1/regions/" + accRegion + "/networking/address-pools/"
	from := func(value string) string {
		return fmt.Sprintf("resource \"terraform_data\" \"from\" {\n  input = %q\n}\n", value)
	}
	const output, input = "terraform_data.from.output", "terraform_data.from"
	cluster := func(id, lines string) string { return inLast(clusterConfig(id, 1), "  allow_replace = true\n"+lines) }
	groups := func(value string) string { return "  security_groups = [" + value + "]\n" }
	group := fmt.Sprintf("resource %q \"made\" {\n  id = \"acc-unk-made\"\n}\n", securityGroupType)
	typePath := "/v1/regions/" + accRegion + "/compute/cluster-types/"
	retyped := func(id, ref string) string {
		return regexp.MustCompile(`cluster_type( *)= .*`).ReplaceAllString(cluster(id, ""), "cluster_type = "+ref)
	}
	subnet := func(pool string) string {
		return inLast(regexp.MustCompile(`address_pool( *)= .*`).ReplaceAllString(subnetConfig("acc-unk-subnet-net", "acc-unk-subnet"), "address_pool = "+pool),
			"  allow_replace = true\n")
	}
	named := func(id string) string {
		return strings.Replace(inLast(evpnConfig("acc-unk-net", "acceptance"), "  allow_replace = true\n"), `"acc-unk-net"`, id, 1)
	}
	store := func(id, shareType, consumers string) string {
		return strings.Replace(inLast(fileStoreConfig(id, "acceptance", 100, consumers), "  allow_replace = true\n"), `"general"`, shareType, 1)
	}
	nodes := func(id, ref string) string {
		return regexp.MustCompile(`cluster_type( *)= .*`).ReplaceAllString(inLast(instanceGroupConfig(id, 1), "  allow_replace = true\n"), "cluster_type = "+ref)
	}
	return map[string]uncheckedCase{
		"security group": {
			kind: "cluster", path: clusterAPIPath("acc-unk-sg"), first: cluster("acc-unk-sg", ""),
			open:   from("acc-unk-missing") + cluster("acc-unk-sg-2", groups(output)),
			says:   "- `security_groups` isn't known until apply.",
			source: input,
			known:  cluster("acc-unk-sg-2", groups(`"acc-unk-missing"`)), good: cluster("acc-unk-sg-2", ""),
		},
		"cluster type": {
			kind: "cluster", path: clusterAPIPath("acc-unk-ct"), first: cluster("acc-unk-ct", ""),
			open:   from(typePath+"acc-unk-missing") + retyped("acc-unk-ct-2", output),
			says:   "- `cluster_type` isn't known until apply.",
			source: input,
			known:  retyped("acc-unk-ct-2", `"`+typePath+`acc-unk-missing"`), good: cluster("acc-unk-ct-2", ""),
		},
		"address pool": {
			kind: "subnet", path: scope + "/networking/networks/acc-unk-subnet-net/subnets/acc-unk-subnet",
			first:  subnet(`"` + pools + accAddressPool + `"`),
			open:   from(pools+"acc-unk-missing") + strings.Replace(subnet(output), `"acc-unk-subnet"`, `"acc-unk-subnet-2"`, 1),
			says:   "- `address_pool` isn't known until apply.",
			source: input,
			known:  subnet(`"` + pools + `acc-unk-missing"`),
			good:   strings.Replace(subnet(`"`+pools+accAddressPool+`"`), `"acc-unk-subnet"`, `"acc-unk-subnet-2"`, 1),
		},
		"id": {
			kind: "network", path: scope + "/networking/networks/acc-unk-net", first: named(`"acc-unk-net"`),
			open:   from("acc-unk-net-taken") + named(output),
			says:   "- `id` isn't known until apply.",
			source: input,
			known:  named(`"acc-unk-net-taken"`), good: named(`"acc-unk-net-2"`),
		},
		"group made in the same apply": {
			kind: "cluster", path: clusterAPIPath("acc-unk-same"), first: cluster("acc-unk-same", ""),
			open:   group + cluster("acc-unk-same-2", groups(securityGroupType+".made.id")),
			source: securityGroupType + ".made",
			fails:  "/security-groups",
			good:   cluster("acc-unk-same-2", ""),
		},
		"share type": {
			kind: "file store", path: scope + "/storage/file-stores/acc-unk-fs", first: store("acc-unk-fs", `"general"`, oneConsumer),
			open:   from("acc-unk-missing") + store("acc-unk-fs-2", output, oneConsumer),
			says:   "- `share_type` isn't known until apply.",
			source: input,
			known:  store("acc-unk-fs-2", `"acc-unk-missing"`, oneConsumer), good: store("acc-unk-fs-2", `"general"`, oneConsumer),
		},
		"consumer made in the same apply": {
			kind: "file store", path: scope + "/storage/file-stores/acc-unk-fsg", first: store("acc-unk-fsg", `"general"`, oneConsumer),
			open: strings.Replace(instanceGroupConfig("acc-unk-fs-made", 1), `"test"`, `"made"`, 1) +
				store("acc-unk-fsg-2", `"general"`, "{\n    ("+instanceGroupType+".made.id) = { type = \"instanceGroup\", network = { type = \"infiniband\" }, mount_path = \"/mnt/datasets\" }\n  }"),
			source: instanceGroupType + ".made",
			fails:  "/instance-groups",
			good:   store("acc-unk-fsg-2", `"general"`, oneConsumer),
		},
		"instance group type": {
			kind: "instance group", path: scope + "/compute/instance-groups/acc-unk-ig", first: nodes("acc-unk-ig", `"`+clusterTypeRef+`"`),
			open:   from(typePath+"acc-unk-missing") + nodes("acc-unk-ig-2", output),
			says:   "- `cluster_type` isn't known until apply.",
			source: input,
			known:  nodes("acc-unk-ig-2", `"`+typePath+`acc-unk-missing"`), good: nodes("acc-unk-ig-2", `"`+clusterTypeRef+`"`),
		},
	}
}

// seedNetwork makes a network that no configuration here has, and waits for it.
func seedNetwork(t *testing.T, id, body string) {
	t.Helper()
	networks := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/networks"
	if err := postFake(networks, body); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if status, answer, err := callFake(http.MethodDelete, networks+"/"+id); err != nil || status >= 300 {
			t.Errorf("deleting the seeded network answers %d %v: %s", status, err, answer)
		}
		for range 20 { // The fake finishes a delete by being read.
			if status, _, err := readFake(networks + "/" + id); err != nil || status == http.StatusNotFound {
				return
			}
		}
		t.Errorf("the seeded network %q is still there", id)
	})
	for range 20 { // The fake settles a network by being read.
		_, answer, err := readFake(networks + "/" + id)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(answer), `"state":"active"`) {
			return
		}
	}
	t.Fatalf("the seeded network %q never became active", id)
}

// A replacement can depend on something that nobody can check before Terraform
// deletes the old object. The plan says so, and both ways out keep the object.
func TestAccReplacement_WarnsAboutWhatItCannotCheck(t *testing.T) {
	fakeOnly(t, "it needs a taken name and a failing create")
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set, so there is no fake to run against")
	}
	t.Parallel()
	seedNetwork(t, "acc-unk-net-taken", `{"id":"acc-unk-net-taken","type":"evpn","evpn":{"type":"l3vpn"},"vlan":{"id":"auto"}}`)
	for name, tc := range uncheckedCases(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			keptName := "acc-unk-kept-" + strings.ReplaceAll(name, " ", "-")
			kept := fmt.Sprintf("resource %q \"kept\" {\n  id = %q\n}\n", securityGroupType, keptName)
			keptPath := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/security-groups/" + keptName
			c := newCLIRun(t)
			var failing atomic.Bool
			proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, r *http.Request) bool {
				if !failing.Load() || r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, tc.fails) {
					return false
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				if _, err := w.Write([]byte(`{"error":{"code":422,"reason":"INVALID_ARGUMENT","message":"refused","requestId":"r"}}`)); err != nil {
					t.Error(err)
				}
				return true
			})
			quiet := func(when string, want int, args ...string) {
				t.Helper()
				out, code := c.runCode(append([]string{"plan", "-detailed-exitcode"}, args...)...)
				if code != want || strings.Contains(strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " "), uncheckedReplacement) {
					t.Fatalf("%s: plan exited %d, want %d without the warning:\n%s", when, code, want, out)
				}
			}
			c.write(kept + tc.first)
			c.destroyOnCleanup()
			quiet("a create", 2)
			c.must("apply", "-auto-approve")
			quiet("no change", 0)
			uid, keptUID := fakeUID(t, tc.path), fakeUID(t, keptPath)
			failing.Store(tc.fails != "")

			c.write(kept + tc.open)
			quiet("a destroy", 2, "-destroy")
			plan, code := c.runCode("plan", "-detailed-exitcode")
			if code != 2 {
				t.Fatalf("plan exited %d, want 2:\n%s", code, plan)
			}
			lifecycle := "create_before_destroy = true"
			if tc.says == "" {
				quiet("a replacement that needs an object of the same apply", 2)
			} else {
				mustSay(t, "the plan", plan, "Warning: The "+tc.kind+" "+uncheckedReplacement, tc.says, "Unless `create_before_destroy` is set, apply deletes")
				_, warning, _ := strings.Cut(strings.Join(strings.Fields(strings.ReplaceAll(plan, "│", " ")), " "), uncheckedReplacement)
				advised := advisedLifecycle.FindStringSubmatch(warning)
				if advised == nil {
					t.Fatalf("the warning gives no line for the lifecycle block:\n%s", plan)
				}
				lifecycle = advised[1]
			}

			refusedButKept := func(way string, args ...string) {
				t.Helper()
				if out, code := c.runCode(args...); code != 1 {
					t.Fatalf("%s: exited %d, want 1:\n%s", way, code, out)
				}
				if now := fakeUID(t, tc.path); now != uid {
					t.Fatalf("%s: the old object is %q, want %s", way, now, uid)
				}
			}
			c.write(kept + inLast(tc.open, "  lifecycle {\n    "+lifecycle+"\n  }\n"))
			refusedButKept("create_before_destroy", "apply", "-auto-approve")

			c.write(kept + tc.open)
			first := []string{"apply", "-auto-approve", "-target=" + tc.source}
			if tc.fails != "" {
				refusedButKept("the source alone", first...)
			} else {
				c.must(first...)
				quiet("the value is known", 2)
				refusedButKept("the known value", "apply", "-auto-approve")
				c.write(kept + tc.known)
				quiet("the value is written out", 2)
				c.write(kept + tc.open)
			}

			failing.Store(false)
			c.write(kept + tc.good)
			quiet("a replacement that can be checked", 2)
			c.must("apply", "-auto-approve")
			quiet("after the replacement", 0)
			if status, _, err := readFake(tc.path); err != nil || status != http.StatusNotFound {
				t.Errorf("the old object answers %d %v, want 404", status, err)
			}
			if now := fakeUID(t, keptPath); now != keptUID {
				t.Errorf("the other object is %s, want %s", now, keptUID)
			}
			c.must("destroy", "-auto-approve")
		})
	}
}

// The delete half can still check what the plan did know.
func TestAccReplacement_UnknownIDStillChecksItsKnownReferences(t *testing.T) {
	t.Parallel()
	const old, other, group = "acc-unk-ref", "acc-unk-ref-other", "acc-unk-ref-group"
	var refusals atomic.Int64
	source := fmt.Sprintf("resource \"terraform_data\" \"from\" {\n  input = %q\n}\n", old+"-2")
	kept := strings.Replace(clusterConfig(other, 1), `"test"`, `"kept"`, 1)
	config := func(id, lines string) string {
		return kept + strings.Replace(inLast(clusterConfig(old, 1), "  allow_replace = true\n"+lines), `"`+old+`"`, id, 1)
	}
	c := newCLIRun(t)
	var hidden atomic.Bool
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if !hidden.Load() || r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/security-groups/"+group) {
			return false
		}
		refusals.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		if _, err := w.Write([]byte(`{"error":{"code":403,"reason":"PERMISSION_DENIED","message":"no","requestId":"r"}}`)); err != nil {
			t.Error(err)
		}
		return true
	})
	c.write(config(`"`+old+`"`, ""))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	uid, otherUID := fakeUID(t, clusterAPIPath(old)), fakeUID(t, clusterAPIPath(other))

	c.write(source + config("terraform_data.from.output", "  security_groups = [\"acc-unk-ref-missing\"]\n"))
	plan := c.must("plan")
	mustSay(t, "the plan", plan, "Destination security group not found", "Apply refuses that, sends nothing and keeps the row.")
	if strings.Contains(strings.Join(strings.Fields(plan), " "), uncheckedReplacement) {
		t.Errorf("the plan says that the apply deletes the cluster, but the apply refuses to:\n%s", plan)
	}
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "the apply", out, "Error: Destination security group not found", "nothing was sent")
	if now := fakeUID(t, clusterAPIPath(old)); now != uid {
		t.Fatalf("the old cluster is %q, want %s", now, uid)
	}

	// The refused replacement leaves nothing behind that stops a destroy.
	for _, args := range [][]string{{"-refresh=false"}, nil} {
		c.must(append([]string{"destroy", "-auto-approve", "-target=" + clusterType + ".test"}, args...)...)
		if status, _, err := readFake(clusterAPIPath(old)); err != nil || status != http.StatusNotFound {
			t.Fatalf("destroy %v: the old cluster answers %d %v, want 404", args, status, err)
		}
		c.write(config(`"`+old+`"`, ""))
		c.must("apply", "-auto-approve")
		c.write(source + config("terraform_data.from.output", "  security_groups = [\"acc-unk-ref-missing\"]\n"))
		if out, code := c.runCode("apply", "-auto-approve"); code != 1 || !strings.Contains(out, "Destination security group not found") {
			t.Fatalf("apply exited %d, want 1 and a refusal:\n%s", code, out)
		}
	}

	// A login that can't read the group could always make this replacement.
	made := fmt.Sprintf("resource %q \"made\" {\n  id = %q\n}\n", securityGroupType, group)
	c.write(made + source + config(`"`+old+`"`, ""))
	c.must("apply", "-auto-approve", "-target="+securityGroupType+".made")
	c.write(made + source + config("terraform_data.from.output", "  security_groups = ["+securityGroupType+".made.id]\n"))
	hidden.Store(true)
	c.must("apply", "-auto-approve", "-refresh=false")
	hidden.Store(false)
	if refusals.Load() == 0 {
		t.Error("nothing read the security group, so this doesn't test the refused read")
	}
	c.must("plan", "-detailed-exitcode")
	if status, _, err := readFake(clusterAPIPath(old)); err != nil || status != http.StatusNotFound {
		t.Errorf("the old cluster answers %d %v, want 404", status, err)
	}
	if now := fakeUID(t, clusterAPIPath(other)); now != otherUID {
		t.Errorf("the other cluster is %s, want %s", now, otherUID)
	}
	c.must("destroy", "-auto-approve")
}

// The plan takes over an object that carries its token. An ephemeral token can
// be another one at apply, after the old object is deleted.
func TestAccReplacement_TakeoverNeedsTheSameTokenAtApply(t *testing.T) {
	fakeOnly(t, "it seeds a network with a create token")
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set, so there is no fake to run against")
	}
	t.Parallel()
	networks := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/networks"
	const old, taken, other = "acc-unk-tok", "acc-unk-tok-taken", "acc-unk-tok-other"
	seed := fmt.Sprintf(`{"id":%q,"type":"evpn","displayName":"acceptance","mtu":9000,"evpn":{"type":"l3vpn"},"vlan":{"id":"auto"},"tags":{"team":"ml",%q:"tok-two"}}`,
		taken, "terraform-provider-k0rdent/create-token")
	seedNetwork(t, taken, seed)
	config := func(id, lines string) string {
		return "variable \"token\" {\n  type      = string\n  ephemeral = true\n}\n" +
			strings.Replace(evpnConfig(other, "acceptance"), `"test"`, `"kept"`, 1) +
			inLast(evpnConfig(id, "acceptance"), "  allow_replace = true\n  create_token = var.token\n"+lines)
	}
	c := newCLIRun(t)
	c.addEnv("TF_VAR_token", "tok-one")
	c.write(config(old, ""))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	uid, otherUID := fakeUID(t, networks+"/"+old), fakeUID(t, networks+"/"+other)

	swapped := func(lines string) {
		t.Helper()
		c.write(config(taken, lines))
		c.addEnv("TF_VAR_token", "tok-two")
		out := c.must("plan", "-out=saved")
		mustSay(t, "the plan", out, "Use the same `create_token` for the plan and the apply",
			fmt.Sprintf("the create is refused after %q is deleted", old))
		c.addEnv("TF_VAR_token", "tok-three")
		if out, code := c.runCode("apply", "saved"); code != 1 || !strings.Contains(out, "already exists") {
			t.Fatalf("apply exited %d, want 1 and a refusal:\n%s", code, out)
		}
	}
	swapped("  lifecycle {\n    create_before_destroy = true\n  }\n")
	if now := fakeUID(t, networks+"/"+old); now != uid {
		t.Fatalf("with create_before_destroy the old network is %q, want %s", now, uid)
	}
	swapped("")
	if status, _, err := readFake(networks + "/" + old); err != nil || status != http.StatusNotFound {
		t.Errorf("the old network answers %d %v, want 404 as the plan said", status, err)
	}
	if now := fakeUID(t, networks+"/"+other); now != otherUID {
		t.Errorf("the other network is %s, want %s", now, otherUID)
	}
	c.must("destroy", "-auto-approve")
}

// Without an `id`, a token that differs in each run names another object at
// apply than in the plan, and that shows only after the delete.
func TestAccReplacement_WarnsAboutAChangedTokenForItsID(t *testing.T) {
	t.Parallel()
	networks := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/networks/"
	const warned = "is deleted before its new `create_token` can be checked"
	for name, tc := range map[string]struct {
		lines string // The edit that the plan is for, besides the replacement.
		// applied is the token of the apply. The plan's token is "two".
		applied string
		quiet   bool // The plan has no warning.
		fails   bool // The apply stops with an inconsistent plan.
		deleted bool // The old object is gone after the first apply.
	}{
		"another token":         {applied: "three", fails: true, deleted: true},
		"the same token":        {applied: "two", deleted: true},
		"an id":                 {lines: "  id = \"acc-unk-der-named\"\n", applied: "three", quiet: true, deleted: true},
		"create before destroy": {lines: "  lifecycle {\n    create_before_destroy = true\n  }\n", applied: "three", fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			slug := "acc-unk-der-" + strings.ReplaceAll(name, " ", "-")
			token := func(n string) string { return slug + "-" + n }
			config := func(vlan, lines string) string {
				own := inLast(evpnConfig("acc-unk-der", "acceptance"), "  allow_replace = true\n  create_token = var.token\n"+lines)
				own = regexp.MustCompile(`(?m)^ *id *= "acc-unk-der"\n`).ReplaceAllString(own, "")
				return "variable \"token\" {\n  type      = string\n  ephemeral = true\n}\n" +
					strings.Replace(evpnConfig(slug+"-other", "acceptance"), `"test"`, `"kept"`, 1) + strings.Replace(own, `"auto"`, vlan, 1)
			}
			says := func(out string) bool {
				return strings.Contains(strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " "), warned)
			}
			c := newCLIRun(t)
			c.addEnv("TF_VAR_token", token("one"))
			c.write(config(`"auto"`, ""))
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			named := regexp.MustCompile(`(?m)^ *id *= "(tf-[^"]+)"`).FindStringSubmatch(c.must("state", "show", "-no-color", networkType+".test"))
			if named == nil {
				t.Fatal("the network has no ID made from its token")
			}
			old := networks + named[1]
			uid, otherUID := fakeUID(t, old), fakeUID(t, networks+slug+"-other")

			c.write(config(`"301"`, ""))
			if out := c.must("plan"); says(out) || !strings.Contains(out, "must be replaced") {
				t.Errorf("want a replacement without the warning while the token stays:\n%s", out)
			}
			c.addEnv("TF_VAR_token", token("two"))
			c.write(config(`"auto"`, ""))
			if out, code := c.runCode("plan", "-detailed-exitcode"); code != 0 || says(out) {
				t.Errorf("nothing is replaced, but the plan exited %d:\n%s", code, out)
			}

			c.write(config(`"301"`, tc.lines))
			if out := c.must("plan", "-out=saved"); says(out) == tc.quiet {
				t.Fatalf("the plan warns: %t, want %t:\n%s", says(out), !tc.quiet, out)
			}
			c.addEnv("TF_VAR_token", token(tc.applied))
			out, code := c.runCode("apply", "saved")
			if want := map[bool]int{true: 1}[tc.fails]; code != want || strings.Contains(out, "inconsistent final plan") != tc.fails {
				t.Fatalf("apply exited %d, want %d:\n%s", code, want, out)
			}
			gone := func() bool {
				status, _, err := readFake(old)
				if err != nil {
					t.Fatal(err)
				}
				return status == http.StatusNotFound
			}
			if gone() != tc.deleted || !tc.deleted && fakeUID(t, old) != uid {
				t.Errorf("the old network is gone: %t, want %t", gone(), tc.deleted)
			}
			c.must("apply", "-auto-approve")
			if !gone() {
				t.Error("the old network is still there after the next apply")
			}
			if now := fakeUID(t, networks+slug+"-other"); now != otherUID {
				t.Errorf("the other network is %s, want %s", now, otherUID)
			}
			c.must("destroy", "-auto-approve")
		})
	}
}
