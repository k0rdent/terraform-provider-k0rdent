package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const deletesNext = "may be in use, and the next apply deletes it"

// doubted is a cluster with a doubtful create, beside one that no step touches.
type doubted struct {
	*builtCluster
	otherUID string
}

func (d *doubted) other() string { return clusterAPIPath(d.id + "-other") }

// config writes the doubtful cluster under this name, and the other one.
func (d *doubted) config(name, extras string) {
	d.t.Helper()
	d.write(d.configText(name, extras))
}

func (d *doubted) configText(name, extras string) string {
	other := strings.ReplaceAll(createOutcomeConfig(d.id+"-other", "", ""), `"k0rdent_kubernetes_cluster" "test"`, `"k0rdent_kubernetes_cluster" "other"`)
	return createOutcomeConfig(name, "", extras) + other[strings.Index(other, `resource "k0rdent_kubernetes_cluster"`):]
}

func newDoubted(t *testing.T, id, kind, extras string) *doubted {
	t.Helper()
	d := &doubted{builtCluster: newBuiltCluster(t, id)}
	t.Cleanup(func() {
		cancelAndRemoveFromFake(t, id+"-other")
		cancelAndRemoveFromFake(t, id+"-new")
	})
	tc := doubtfulCreates[kind]
	tc.begin(d.builtCluster)
	d.config(id, extras)
	if out, code := d.runCode("apply", "-auto-approve"); code != 1 {
		t.Fatalf("the create exited %d, want 1:\n%s", code, out)
	}
	d.uid, d.otherUID = fakeUID(t, d.path), fakeUID(t, d.other())
	tc.settle(d.builtCluster)
	return d
}

func (d *doubted) kept(out string) {
	d.t.Helper()
	d.requireNoDelete(out)
	if got := fakeUID(d.t, d.other()); got != d.otherUID {
		d.t.Fatalf("the other cluster is %q, want %q:\n%s", got, d.otherUID, out)
	}
}

func (d *doubted) refused(says string, args ...string) string {
	d.t.Helper()
	out, code := d.runCode(args...)
	d.kept(out)
	if code != 1 {
		d.t.Fatalf("%v exited %d, want 1:\n%s", args, code, out)
	}
	mustSay(d.t, strings.Join(args, " "), out, says)
	return out
}

func (d *doubted) requireGone(path string) {
	d.t.Helper()
	if status, body, err := callFake(http.MethodGet, path); err != nil || status != http.StatusNotFound {
		d.t.Fatalf("%s reads %d, want 404 (%v):\n%s", path, status, err, body)
	}
}

// workers are the ways to apply that change the order of the requests.
var workers = map[string][]string{"": {"apply", "-auto-approve"}, ", one worker": {"apply", "-auto-approve", "-parallelism=1"}}

// A new `id` doesn't delete a doubtful cluster in the same apply. Without
// `create_before_destroy` nothing is created either, and the way to keep the
// cluster works as written.
func TestAccCluster_ANewNameKeepsADoubtfulCluster(t *testing.T) {
	t.Parallel()
	for name, tc := range doubtfulCreates {
		for worker, apply := range workers {
			t.Run(name+worker, func(t *testing.T) {
				t.Parallel()
				d := newDoubted(t, fmt.Sprintf("acc-dn-%s-%d", tc.id, len(apply)), name, "")
				d.config(d.id+"-new", "")
				out := d.refused(keepsDoubtful, apply...)
				mustSay(t, "the refusal", out, "set `id` back to \""+d.id+"\" first")
				d.requireGone(clusterAPIPath(d.id + "-new"))
				if len(apply) == 2 {
					d.config(d.id, keepFailed)
					d.must("untaint", clusterAddr)
					d.kept(d.must(apply...))
					d.must("plan", "-detailed-exitcode")
				}
				mustSay(t, "the destroy", d.must("destroy", "-auto-approve"), "2 destroyed")
			})
		}
	}
}

// With `create_before_destroy`, apply creates the new cluster and keeps the
// old one because its failed create may have left it in use. The test follows
// the diagnostic's steps to keep or delete the old cluster on a later apply.
func TestAccCluster_ANewNameSetsADoubtfulClusterAside(t *testing.T) {
	t.Parallel()
	ways := map[string]func(d *doubted, apply []string){
		"let go": func(d *doubted, apply []string) {
			mustSay(d.t, "the next apply", d.must(apply...), "0 added, 0 changed, 1 destroyed")
			d.requireGone(d.path)
			d.must("plan", "-detailed-exitcode")
		},
		"keep": func(d *doubted, apply []string) {
			d.must("state", "rm", clusterAddr)
			d.must("import", clusterAddr, accRegion+"/"+accProject+"/"+d.id+"-new")
			d.kept(d.must(apply...))
			d.must("plan", "-detailed-exitcode")
			d.must("destroy", "-auto-approve")
			d.requireNoDeleteOfFirst()
		},
		"destroy": func(d *doubted, apply []string) {
			d.must("destroy", "-auto-approve", "-refresh=false", apply[len(apply)-1])
			d.requireGone(d.path)
		},
	}
	for name, tc := range doubtfulCreates {
		for way, follow := range ways {
			for worker, apply := range map[string][]string{"": {"apply", "-auto-approve", "-parallelism=10"}, ", one worker": {"apply", "-auto-approve", "-parallelism=1"}} {
				t.Run(name+", "+way+worker, func(t *testing.T) {
					t.Parallel()
					d := newDoubted(t, fmt.Sprintf("acc-da-%s-%s%d", tc.id, way[:2], len(worker)), name, replacesLast)
					d.config(d.id+"-new", replacesLast)
					out := d.refused(deletesNext, apply...)
					mustSay(t, "the refusal", out, "To delete cluster \""+d.id+"\", apply again", "terraform state rm '<address>'", "terraform import '<address>' "+accRegion+"/"+accProject+"/<id>")
					if got := fakeUID(t, clusterAPIPath(d.id+"-new")); got == "" || got == d.uid {
						t.Fatalf("the new cluster has the UID %q", got)
					}
					follow(d, apply)
				})
			}
		}
	}
}

// Moving the resource to another provider alias in the same change doesn't get
// around the refusal, because Terraform sends the delete to the new alias too.
func TestAccCluster_ANewNameUnderAnotherAlias(t *testing.T) {
	t.Parallel()
	aliases := "provider \"k0rdent\" {\n  alias = \"a\"\n}\nprovider \"k0rdent\" {\n  alias = \"b\"\n}\n"
	config := func(d *doubted, name, alias string) {
		d.write(aliases + d.configText(name, replacesLast+"  provider = k0rdent."+alias+"\n"))
	}
	for i, args := range [][]string{{}, {"-refresh=false"}, {"-parallelism=1"}, {"-parallelism=1", "-refresh=false"}} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			t.Parallel()
			d := newDoubted(t, fmt.Sprintf("acc-dp-%d", i), "it fails after it was active", replacesLast)
			config(d, d.id, "a")
			d.must("apply", "-refresh-only", "-auto-approve")
			config(d, d.id+"-new", "b")
			d.refused(deletesNext, append([]string{"apply", "-auto-approve"}, args...)...)
			d.must("destroy", "-auto-approve")
		})
	}
}

// requireNoDeleteOfFirst checks the doubtful cluster alone.
func (d *doubted) requireNoDeleteOfFirst() {
	d.t.Helper()
	if got := fakeUID(d.t, d.path); got != d.uid {
		d.t.Fatalf("the doubtful cluster is %q, want %q", got, d.uid)
	}
}

// `allow_replace` lets the cluster go in one apply, also beside another new
// cluster that doesn't have it.
func TestAccCluster_AllowReplaceUnderANewName(t *testing.T) {
	t.Parallel()
	for order, lifecycle := range map[string]string{"cbd": replacesLast, "dbc": ""} {
		for worker, apply := range workers {
			t.Run(order+worker, func(t *testing.T) {
				t.Parallel()
				d := newDoubted(t, fmt.Sprintf("acc-dl-%s-%d", order, len(apply)), "it fails after it was active", lifecycle)
				d.config(d.id+"-new", lifecycle+"  allow_replace = true\n")
				mustSay(t, "the replacement", d.must(apply...), "1 added, 0 changed, 1 destroyed")
				d.requireGone(d.path)
				d.config(d.id+"-new", lifecycle)
				d.must(apply...)
				d.must("plan", "-detailed-exitcode")
				d.must("destroy", "-auto-approve")
			})
			t.Run(order+" beside a new cluster"+worker, func(t *testing.T) {
				t.Parallel()
				d := newDoubted(t, fmt.Sprintf("acc-db-%s-%d", order, len(apply)), "it fails after it was active", lifecycle)
				t.Cleanup(func() { cancelAndRemoveFromFake(t, d.id+"-third") })
				config := d.configText(d.id+"-new", lifecycle+"  allow_replace = true\n")
				third := strings.ReplaceAll(createOutcomeConfig(d.id+"-third", "", ""), `"k0rdent_kubernetes_cluster" "test"`, `"k0rdent_kubernetes_cluster" "third"`)
				d.write(config + third[strings.Index(third, `resource "k0rdent_kubernetes_cluster"`):])
				if order == "cbd" { // The third create can come before the delete.
					if out, code := d.runCode(apply...); code != 0 {
						mustSay(t, "the first apply", out, deletesNext)
						d.must(apply...)
					}
				} else {
					mustSay(t, "the replacement", d.must(apply...), "2 added, 0 changed, 1 destroyed")
				}
				d.requireGone(d.path)
				if got := fakeUID(t, d.other()); got != d.otherUID {
					t.Fatalf("the other cluster is %q, want %q", got, d.otherUID)
				}
				d.must("destroy", "-auto-approve")
			})
		}
	}
}

// One more apply with `create_before_destroy` leaves two rows of the cluster.
// The mark of either keeps it once that setting is gone. With one worker
// Terraform can come to the replacement before the marked row, so these tests of
// two rows don't use one. TheSecondRowSaysHowToKeepTheCluster does.
func TestAccCluster_TheDoubtOutlivesCreateBeforeDestroy(t *testing.T) {
	t.Parallel()
	const kind = "it fails after it was active"
	for i, args := range [][]string{{}, {"-refresh=false"}} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			t.Parallel()
			d := newDoubted(t, fmt.Sprintf("acc-dc-%d", i), kind, replacesLast)
			mustNotSay(t, "the plan of the same name", d.refused("", "apply", "-auto-approve"), deletesNext)
			d.config(d.id, "")
			for range 3 {
				d.refused(keepsDoubtful, append([]string{"apply", "-auto-approve"}, args...)...)
			}
			if i == 1 {
				mustSay(t, "the destroy", d.must("destroy", "-auto-approve"), "destroyed")
				return
			}
			d.config(d.id, "  allow_replace = true\n")
			d.must("apply", "-auto-approve")
			if fakeUID(t, d.path) == d.uid {
				t.Fatal("`allow_replace` didn't replace the cluster")
			}
			d.config(d.id, "")
			d.must("apply", "-auto-approve")
			d.must("plan", "-detailed-exitcode")
			d.must("destroy", "-auto-approve")
		})
	}
}

// A create that never read `active` is replaced under a new name and after
// `create_before_destroy` as before.
func TestAccCluster_AFailedCreateIsReplacedInEitherOrder(t *testing.T) {
	t.Parallel()
	begin := func(t *testing.T, id string) *doubted {
		d := &doubted{builtCluster: newBuiltCluster(t, id)}
		t.Cleanup(func() {
			cancelAndRemoveFromFake(t, id+"-other")
			cancelAndRemoveFromFake(t, id+"-new")
		})
		d.failAfter(0)
		d.editFirst(func(_, _ map[string]any) {})
		d.config(id, replacesLast)
		if out, code := d.runCode("apply", "-auto-approve"); code != 1 {
			t.Fatalf("the create exited %d, want 1:\n%s", code, out)
		}
		d.uid, d.otherUID = fakeUID(t, d.path), fakeUID(t, d.other())
		return d
	}
	for i, args := range [][]string{{"apply", "-auto-approve"}, {"apply", "-auto-approve", "-refresh=false"}} {
		t.Run(fmt.Sprintf("new name %d", i), func(t *testing.T) {
			t.Parallel()
			d := begin(t, fmt.Sprintf("acc-df-name-%d", i))
			d.config(d.id+"-new", replacesLast)
			mustSay(t, "the replacement", d.must(args...), "1 added, 0 changed, 1 destroyed")
			d.must("destroy", "-auto-approve")
		})
		t.Run(fmt.Sprintf("setting removed %d", i), func(t *testing.T) {
			t.Parallel()
			d := begin(t, fmt.Sprintf("acc-df-order-%d", i))
			d.refused("", "apply", "-auto-approve")
			d.config(d.id, "")
			if i == 1 { // Terraform may need a refresh to replace a cluster that has two rows.
				out, _ := d.runCode(args...)
				t.Logf("without a refresh:\n%s", out)
			}
			// If Terraform replaces the cluster before it comes to the row that was set
			// aside, that row's delete finds the new cluster and sends nothing.
			if out, code := d.runCode("apply", "-auto-approve"); code != 0 {
				mustSay(t, "the apply", out, "the cluster changed since the plan. Plan again before deleting it")
				replaced := fakeUID(t, d.path)
				d.must("apply", "-auto-approve")
				if got := fakeUID(t, d.path); got != replaced {
					t.Fatalf("the new cluster is %q, want %q", got, replaced)
				}
			}
			if fakeUID(t, d.path) == d.uid {
				t.Fatal("the failed cluster wasn't replaced")
			}
			d.must("plan", "-detailed-exitcode")
			d.must("destroy", "-auto-approve")
		})
	}
}

// Every way to destroy a doubtful cluster takes one command, with one row or
// two, and with a new `id` in the configuration.
func TestAccCluster_EveryDestroyOfADoubtfulCluster(t *testing.T) {
	t.Parallel()
	forms := map[string][]string{
		"plain":              {"destroy", "-auto-approve"},
		"without a refresh":  {"destroy", "-auto-approve", "-refresh=false"},
		"apply -destroy":     {"apply", "-destroy", "-auto-approve"},
		"one worker":         {"destroy", "-auto-approve", "-parallelism=1"},
		"saved plan":         {"apply", "saved"},
		"target":             {"destroy", "-auto-approve", "-target=" + clusterAddr},
		"block removed":      {"apply", "-auto-approve"},
		"removed, no reread": {"apply", "-auto-approve", "-refresh=false"},
	}
	for form, args := range forms {
		for rows, extras := range map[string]string{"one row": "", "two rows": replacesLast} {
			for _, name := range []string{"", "-new"} {
				removed := strings.Contains(form, "removed")
				if removed && name != "" {
					continue
				}
				t.Run(form+", "+rows+name, func(t *testing.T) {
					t.Parallel()
					d := newDoubted(t, fmt.Sprintf("acc-dx-%s-%d-%d", strings.NewReplacer(" ", "", ",", "", "-", "").Replace(form), len(extras), len(name)), "it fails after it was active", extras)
					if extras != "" {
						d.refused("", "apply", "-auto-approve")
					}
					d.config(d.id+name, extras)
					if removed {
						other := d.configText(d.id, "")
						const block = `resource "k0rdent_kubernetes_cluster" "`
						d.write(other[:strings.Index(other, block)] + other[strings.Index(other, block+"other"):])
					}
					if form == "saved plan" {
						d.must("plan", "-destroy", "-out=saved")
					}
					d.must(args...)
					d.requireGone(d.path)
					if removed || form == "target" {
						if got := fakeUID(t, d.other()); got != d.otherUID {
							t.Fatalf("the other cluster is %q, want %q", got, d.otherUID)
						}
						d.must("destroy", "-auto-approve")
					}
					if left := strings.TrimSpace(d.must("state", "list")); left != "" {
						t.Fatalf("left in state: %s", left)
					}
				})
			}
		}
	}
}

// withNew adds a cluster that has nothing to do with the doubtful one. The
// first block is that one's, unless a step gives another.
func (d *doubted) withNew(first string) {
	d.t.Helper()
	const block = `resource "k0rdent_kubernetes_cluster" "`
	named := func(id, name string) string {
		c := createOutcomeConfig(id, "", "")
		return strings.Replace(c[strings.Index(c, block):], block+"test", block+name, 1) + "\n"
	}
	head := createOutcomeConfig(d.id, "", "")
	if first == "" {
		first = named(d.id, "test")
	}
	d.write(head[:strings.Index(head, block)] + first + named(d.id+"-other", "other") + named(d.id+"-new", "new"))
}

// A doubtful cluster that leaves the configuration beside an unrelated new one
// is deleted as usual.
func TestAccCluster_ANewClusterBesideADoubtfulOne(t *testing.T) {
	t.Parallel()
	for worker, apply := range workers {
		for _, way := range []string{"out of the configuration", "destroy"} {
			t.Run(way+worker, func(t *testing.T) {
				t.Parallel()
				d := newDoubted(t, fmt.Sprintf("acc-dw-%s-%d", way[:3], len(apply)), "it fails after it was active", "")
				if way == "destroy" {
					d.withNew("")
					mustSay(t, way, d.must(append([]string{"destroy"}, apply[1:]...)...), "2 destroyed")
					return
				}
				d.withNew("\n")
				mustSay(t, way, d.must(apply...), "1 added, 0 changed, 1 destroyed")
				d.requireGone(d.path)
				d.must("plan", "-detailed-exitcode")
				d.must("destroy", "-auto-approve")
			})
		}
	}
}

// The apply that leaves a second row of the cluster can't mark it, and a later
// apply can delete the cluster. Its error says so, and what it says to type
// keeps the cluster, whichever row Terraform takes first.
func TestAccCluster_TheSecondRowSaysHowToKeepTheCluster(t *testing.T) {
	t.Parallel()
	for i, args := range [][]string{{}, {"-refresh=false"}, {"-parallelism=1"}, {"-parallelism=1", "-refresh=false"}} {
		for order, lifecycle := range map[string]string{"cbd": replacesLast, "dbc": ""} {
			t.Run(fmt.Sprint(order, args), func(t *testing.T) {
				t.Parallel()
				d := newDoubted(t, fmt.Sprintf("acc-dk-%s-%d", order, i), "it fails after it was active", replacesLast)
				out := d.refused("may be in use, and the next apply can delete it", append([]string{"apply", "-auto-approve"}, args...)...)
				mustSay(t, "the error", out, "set `on_failed = \"keep\"` on this resource, run `terraform untaint '<address>'`", "and apply again")
				if state := d.must("state", "pull"); !strings.Contains(state, `"deposed"`) {
					t.Fatalf("no row was set aside:\n%s", state)
				}

				d.config(d.id, lifecycle+keepFailed)
				d.must("untaint", clusterAddr)
				for range 2 {
					d.kept(d.must(append([]string{"apply", "-auto-approve"}, args...)...))
				}
				d.kept(d.must("plan", "-detailed-exitcode"))
				if state := d.must("state", "pull"); strings.Contains(state, `"deposed"`) {
					t.Fatalf("the row that was set aside is still there:\n%s", state)
				}
				mustSay(t, "the destroy", d.must("destroy", "-auto-approve"), "2 destroyed")
			})
		}
	}
}

// writeWith puts lines into the resource block of the doubtful cluster, and
// blocks after the configuration.
func (d *doubted) writeWith(lines, blocks string) {
	d.t.Helper()
	config := d.configText(d.id, "")
	const head = "_kubernetes_cluster\" \"test\" {\n"
	if !strings.Contains(config, head) {
		d.t.Fatalf("no cluster block in:\n%s", config)
	}
	d.write(strings.Replace(config, head, head+lines, 1) + "\n" + blocks)
}

// The doubt holds at an instance address, and when another object asks for the
// replacement.
func TestAccCluster_ADoubtfulClusterUnderAnInstanceAddress(t *testing.T) {
	t.Parallel()
	const kind = "it fails after it was active"
	refusedBoth := func(d *doubted) {
		d.t.Helper()
		d.refused(keepsDoubtful, "apply", "-auto-approve", "-refresh=false")
		d.refused(keepsDoubtful, "apply", "-auto-approve")
	}
	keeps := func(d *doubted, address, lines, blocks string) {
		d.t.Helper()
		d.writeWith(lines+keepFailed, blocks)
		d.must("untaint", address)
		d.kept(d.must("apply", "-auto-approve"))
		d.must("destroy", "-auto-approve")
	}
	t.Run("count", func(t *testing.T) {
		t.Parallel()
		d := newDoubted(t, "acc-di-count", kind, "")
		d.writeWith("  count = 1\n", "")
		refusedBoth(d)
		keeps(d, clusterAddr+"[0]", "  count = 1\n", "")
	})
	t.Run("replace_triggered_by", func(t *testing.T) {
		t.Parallel()
		d := newDoubted(t, "acc-di-trigger", kind, "")
		const trigger = "  lifecycle { replace_triggered_by = [terraform_data.trigger] }\n"
		blocks := func(input string) string {
			return fmt.Sprintf("resource \"terraform_data\" \"trigger\" {\n  input = %q\n}\n", input)
		}
		d.writeWith(trigger, blocks("one"))
		refusedBoth(d)
		d.writeWith(trigger, blocks("two"))
		refusedBoth(d)
		keeps(d, clusterAddr, "", blocks("two"))
	})
	t.Run("for_each", func(t *testing.T) {
		t.Parallel()
		d := newDoubted(t, "acc-di-key", kind, "")
		moved := func(from, to string) string {
			return fmt.Sprintf("moved {\n  from = %s\n  to   = %s\n}\n", from, to)
		}
		a, b := clusterAddr+`["a"]`, clusterAddr+`["b"]`
		first := moved(clusterAddr, a)
		d.writeWith("  for_each = toset([\"a\"])\n", first)
		refusedBoth(d)

		// Without a `moved` block the old key is a delete. The plan says so.
		d.writeWith("  for_each = toset([\"b\"])\n", first)
		mustSay(t, "the plan of another key", d.must("plan"), "such as an old `for_each` key, the apply does delete it", "A `moved` block to this address keeps it")

		both := first + moved(a, b)
		d.writeWith("  for_each = toset([\"b\"])\n", both)
		refusedBoth(d)
		keeps(d, b, "  for_each = toset([\"b\"])\n", both)
	})
}

// The changed texts name the cluster and what to type.
func TestAccCluster_TheTextsOfADoubtfulCreate(t *testing.T) {
	t.Parallel()
	d := newDoubted(t, "acc-dt-texts", "it fails after it was active", "")
	keep := []string{"To keep the cluster, set `on_failed = \"keep\"`", "terraform untaint '<address>'", "`on_failed = \"keep\"` in the configuration for as long as the cluster is `failed`"}
	mustSay(t, "the plan", d.must("plan"), append(keep, `Cluster "`+d.id+`" may be in use`, "ends in an error and deletes nothing")...)
	mustSay(t, "the apply", d.refused(keepsDoubtful, "apply", "-auto-approve"), append(keep,
		"Nothing was sent, and the row stays in state", "or it failed before this provider saw it finish", "`terraform destroy` deletes it either way")...)
	d.must("destroy", "-auto-approve", "-refresh=false")
}

// A replacement that takes the doubtful cluster over and then stops leaves a
// marked row that was set aside, and a healthy one. The next apply drops the
// marked row alone, also beside a new cluster.
func TestAccCluster_AStoppedTakeoverKeepsTheDoubtfulCluster(t *testing.T) {
	t.Parallel()
	dep := func(command string) string {
		return "\nresource \"terraform_data\" \"dep\" {\n  input = " + clusterAddr + ".id\n" +
			"  provisioner \"local-exec\" {\n    command = \"" + command + "\"\n  }\n}\n"
	}
	for worker, apply := range workers {
		for _, way := range []string{"alone", "new cluster", "destroy"} {
			t.Run(way+worker, func(t *testing.T) {
				t.Parallel()
				d := newDoubted(t, fmt.Sprintf("acc-ds-%s-%d", way[:3], len(apply)), "it finishes after it failed", replacesLast)
				base := d.configText(d.id, replacesLast)
				d.write(base + dep("exit 1"))
				d.refused("local-exec provisioner error", apply...)
				if state := d.must("state", "pull"); !strings.Contains(state, `"deposed"`) {
					t.Fatalf("no row was set aside:\n%s", state)
				}
				d.write(base + dep("true"))
				if way == "destroy" {
					d.must(append([]string{"destroy"}, apply[1:]...)...)
					d.requireGone(d.path)
					return
				}
				if way == "new cluster" {
					const block = `resource "k0rdent_kubernetes_cluster" "`
					another := createOutcomeConfig(d.id+"-new", "", "")
					d.write(base + dep("true") + strings.Replace(another[strings.Index(another, block):], block+"test", block+"new", 1))
				}
				d.kept(d.must(apply...))
				if state := d.must("state", "pull"); strings.Contains(state, `"deposed"`) {
					t.Fatalf("the row that was set aside is still there:\n%s", state)
				}
				d.must("plan", "-detailed-exitcode")
				d.must("destroy", "-auto-approve")
			})
		}
	}
}
