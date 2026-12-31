//go:build unix

package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
)

const (
	carriesAnotherToken = "The cluster carries a create token this state didn't write"
	letGoOfTheCluster   = "take its block or its `for_each` key out of the configuration and run `terraform state rm '<address>'`"
	sharedClusterToken  = "This plan can delete a cluster shared by two states"
	sharedClusterLoss   = "If another Terraform or OpenTofu state manages this cluster with the same `create_token`, applying this plan deletes the cluster for both states."
)

// warnsOfAnotherToken runs the plan and reports whether it warns about a
// different token. Planning must send the cluster nothing.
func warnsOfAnotherToken(t *testing.T, c *cliRun, name string, args ...string) bool {
	t.Helper()
	writes := clusterWrites(t, clusterAPIPath(name), 0)
	out, code := c.runCode(append([]string{"plan"}, args...)...)
	writes("the plan")
	if code != 0 {
		t.Fatalf("plan %v exited %d:\n%s", args, code, out)
	}
	flat := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", "")), " ")
	warned := strings.Contains(flat, carriesAnotherToken)
	if warned != strings.Contains(flat, letGoOfTheCluster) {
		t.Fatalf("the plan has the warning or its way out, not both:\n%s", out)
	}
	if warned && strings.Contains(out, sharedClusterToken) {
		t.Errorf("the plan warns twice about deleting the cluster:\n%s", out)
	}
	return warned
}

func withoutTheCluster(name string) string {
	block, _, _ := strings.Cut(retagged(earlierToken).config(name), `resource "`+clusterType+`"`)
	return block
}

// underAnotherID is the configuration that replaces the cluster by a new one.
func underAnotherID(token, name, settings string) string {
	config := strings.Replace(retagged(token).config(name), `"`+name+`"`, `"`+name+`-new"`, 1)
	return formatted(strings.Replace(config, "  cluster_type", "  allow_replace = true\n"+settings+"  cluster_type", 1))
}

func TestAccCreateToken_TokenlessClusterDeletionPlansAreQuiet(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it counts cluster writes")
	const name = "tokenless-deletion-plans"
	c := newCLIRun(t)
	c.destroyOnCleanup()
	c.write(retagged("").config(name))
	c.must("apply", "-auto-approve")
	checkClusterDeletionPlans(t, c, name, retagged("").config(name), underAnotherID("", name, ""), false)
}

func TestAccCreateToken_TokenlessClusterDeletionPlansAfterInterruptedCreate(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it controls how a cluster create stops")
	for _, how := range []struct {
		name, display, state, settings string
		killed                         bool
	}{
		{"timeout", neverSettles, "creating", keepCreate + "  timeouts { create = \"1s\" }\n", false},
		{"failure", createFails, "failed", keepCreate, false},
		{"killed", createsSlowly, "active", "", true},
		{"killed-adopt-only", createsSlowly, "active", "  adopt_only = true\n", true},
	} {
		t.Run(how.name, func(t *testing.T) {
			t.Parallel()
			name := "tokenless-create-" + how.name
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			config := importedFailed(name, how.display, how.settings)
			if how.killed {
				c.write(importedFailed(name, how.display, ""))
				killAfterAcceptedCreate(t, c, name, os.Kill)
				requireNoManagedState(t, c)
				path := clusterAPIPath(name)
				awaitFakeState(t, path, "active")
				uid := fakeUID(t, path)
				config = importedFailed(name, how.display, how.settings+"  "+adoptLine(uid)+"\n")
				c.write(config)
				c.must("apply", "-auto-approve")
				if got := c.holds(clusterAddr, path); got != uid {
					t.Fatalf("the recovery recorded %s, want the original UID %s", got, uid)
				}
			} else {
				c.write(config)
				c.must("apply", "-auto-approve")
			}
			assertCreateOutcome(t, c, name, how.state, false)
			checkClusterDeletionPlans(t, c, name, config, underAnotherID("", name, ""), false)
			out := c.must("destroy", "-auto-approve")
			if strings.Contains(out, sharedClusterToken) || strings.Contains(out, carriesAnotherToken) {
				t.Errorf("the tokenless destroy warns about sharing:\n%s", out)
			}
			awaitFakeGone(t, clusterAPIPath(name))
		})
	}
}

func TestAccCreateToken_SharingWithOlderClusterState(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it edits cluster state")
	for _, version := range []string{"v010", "earlier-apply", "earlier-configured-token"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			name := "cluster-state-" + version
			token := ""
			if version == "earlier-configured-token" {
				token = earlierToken
			}
			c := newCLIRun(t)
			c.destroyOnCleanup()
			config := retagged(token).config(name)
			c.write(config)
			c.must("apply", "-auto-approve")
			if version == "v010" {
				firstReleaseToken(t, clusterAPIPath(name))
				firstReleaseAttributes(t, c, clusterAddr)
			} else {
				private := c.privateState(clusterAddr)
				var record map[string]json.RawMessage
				if err := json.Unmarshal(private["cluster_create"], &record); err != nil {
					t.Fatal(err)
				}
				delete(record, "tokenless")
				private["cluster_create"] = mustJSON(t, record)
				editStateInstance(t, c, clusterAddr, func(instance map[string]json.RawMessage) {
					instance["private"] = mustJSON(t, []byte(mustJSON(t, private)))
				})
			}
			checkClusterDeletionPlans(t, c, name, config, underAnotherID(token, name, ""), true)
		})
	}
}

func checkClusterDeletionPlans(t *testing.T, c *cliRun, name, config, replacement string, warn bool) {
	t.Helper()
	defer c.write(config)
	if !warn {
		var record struct{ Tokenless bool }
		if err := json.Unmarshal(c.privateState(clusterAddr)["cluster_create"], &record); err != nil || !record.Tokenless {
			t.Fatalf("the cluster create record should identify the tokenless create: %v", err)
		}
	}
	writes := clusterWrites(t, clusterAPIPath(name))
	for _, refresh := range []string{"-refresh=true", "-refresh=false"} {
		for _, plan := range []struct {
			config, action string
			args           []string
		}{
			{config, "will be destroyed", []string{"plan", "-destroy", refresh}},
			{replacement, "must be replaced", []string{"plan", refresh}},
		} {
			c.write(plan.config)
			out := c.must(plan.args...)
			mustSay(t, "the "+refresh+" plan", out, "# "+clusterAddr+" "+plan.action)
			if warn {
				mustSay(t, "the "+refresh+" plan", out, sharedClusterLoss)
			}
			if strings.Contains(out, sharedClusterToken) != warn || strings.Contains(out, carriesAnotherToken) {
				t.Errorf("the %v warning should be present: %t\n%s", plan.args, warn, out)
			}
		}
	}
	writes("the cluster deletion plans")
}

func TestAccCreateToken_UIDTakeoverWarnsAboutSharedCluster(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it counts cluster writes")
	for _, mode := range []struct{ name, settings string }{
		{"plain", ""},
		{"adopt-only", "  adopt_only = true\n"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			name := "shared-uid-" + mode.name
			path := clusterAPIPath(name)
			a, b := newCLIRun(t), newCLIRun(t)
			a.destroyOnCleanup()
			b.destroyOnCleanup()
			const display = "shared by UID"
			configA := importedFailed(name, display, tokenLine(earlierToken))
			a.write(configA)
			a.must("apply", "-auto-approve")
			uid := a.holds(clusterAddr, path)
			configB := importedFailed(name, display, "  "+adoptLine(uid)+"\n"+mode.settings)
			b.write(configB)
			b.must("apply", "-auto-approve")
			if got := b.holds(clusterAddr, path); got != uid {
				t.Fatalf("state B holds UID %s, want state A's UID %s", got, uid)
			}

			writes := clusterWrites(t, path)
			for _, holder := range []struct {
				state               *cliRun
				name, config, token string
			}{
				{a, "state A", configA, earlierToken},
				{b, "state B", configB, ""},
			} {
				for _, refresh := range []string{"-refresh=true", "-refresh=false"} {
					checkSharedClusterPlan(t, holder.state, holder.name+" destroy "+refresh,
						"# "+clusterAddr+" will be destroyed", true, "-destroy", refresh)
				}
				// A replacement requires opting out of adopt_only and dropping the old UID.
				holder.state.write(importedFailed(name+"-new", display, tokenLine(holder.token)+"  allow_replace = true\n"))
				for _, refresh := range []string{"-refresh=true", "-refresh=false"} {
					checkSharedClusterPlan(t, holder.state, holder.name+" replacement "+refresh,
						"# "+clusterAddr+" must be replaced", true, refresh)
				}
				holder.state.write(holder.config)
			}
			writes("the shared cluster plans")
		})
	}
}

func TestAccCreateToken_UIDTakeoverTokenlessMark(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it edits tags and counts cluster writes")
	hexToken := strings.Repeat("0123456789abcdef", 2)
	for _, scenario := range []struct {
		name, token string
		removeTag   bool
		retag       bool
	}{
		{name: "hex-token", token: hexToken},
		{name: "empty-tag", removeTag: true},
		{name: "tag-changes", retag: true},
	} {
		for _, mode := range []struct{ name, settings string }{
			{"plain", ""},
			{"adopt-only", "  adopt_only = true\n"},
		} {
			t.Run(scenario.name+"/"+mode.name, func(t *testing.T) {
				t.Parallel()
				name := "uid-tag-" + scenario.name + "-" + mode.name
				path := clusterAPIPath(name)
				a, b := newCLIRun(t), newCLIRun(t)
				a.destroyOnCleanup()
				const display = "shared by UID"
				a.write(importedFailed(name, display, tokenLine(scenario.token)))
				a.must("apply", "-auto-approve")
				uid := a.holds(clusterAddr, path)
				if scenario.removeTag {
					tags := fakeTags(t, path)
					delete(tags, createTokenKey)
					if err := patchFake(path, string(mustJSON(t, map[string]any{"tags": tags}))); err != nil {
						t.Fatal(err)
					}
				}
				tag := fakeTags(t, path)[createTokenKey]
				if scenario.retag && !strings.HasPrefix(tag, "v2-") {
					t.Fatalf("the token tag at takeover should be generated, got %q", tag)
				}
				if !scenario.retag && tag != scenario.token {
					t.Fatalf("the token tag at takeover is %q, want %q", tag, scenario.token)
				}
				writes := clusterWrites(t, path)
				b.write(importedFailed(name, display, "  "+adoptLine(uid)+"\n"+mode.settings))
				b.must("apply", "-auto-approve")
				if got := b.holds(clusterAddr, path); got != uid {
					t.Fatalf("state B holds UID %s, want state A's UID %s", got, uid)
				}

				destroy := "# " + clusterAddr + " will be destroyed"
				for _, refresh := range []string{"-refresh=true", "-refresh=false"} {
					checkSharedClusterPlan(t, b, "state B at takeover "+refresh, destroy, scenario.token != "", "-destroy", refresh)
				}
				if scenario.retag {
					checkSharedClusterPlan(t, a, "state A before writing a token", destroy, false, "-destroy")
				}
				writes("the UID takeover and initial plans")
				if !scenario.retag {
					return
				}

				retag := clusterWrites(t, path, 1)
				a.write(importedFailed(name, display, tokenLine("X")))
				a.must("apply", "-auto-approve")
				if tag := fakeTags(t, path)[createTokenKey]; tag != "X" {
					t.Fatalf("state A wrote token %q, want X", tag)
				}
				checkSharedClusterPlan(t, a, "state A after writing a token", destroy, true, "-destroy", "-refresh=false")
				checkSharedClusterPlan(t, b, "state B still has the old digest", destroy, false, "-destroy", "-refresh=false")
				checkSharedClusterPlan(t, b, "state B refreshes the digest", destroy, true, "-destroy")
				b.must("apply", "-refresh-only", "-auto-approve")
				checkSharedClusterPlan(t, b, "state B saved the changed digest", destroy, true, "-destroy", "-refresh=false")
				retag("state A's token write and the subsequent plans")
			})
		}
	}
}

// TestAccCreateToken_DestroyWarnsOfAnothersCluster imports A's cluster into
// another deployment, which sets its own token. The plan that deletes it from
// A's state warns, and the printed steps keep the cluster. A's own destroy
// still deletes it. A second cluster of A's kind stays untouched.
func TestAccCreateToken_DestroyWarnsOfAnothersCluster(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it counts requests")
	for _, how := range []string{"destroy", "block removed", "replaced", "replaced, new one first", "let go"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			name := dashed("claimed", how)
			path := clusterAPIPath(name)
			a, second := newCLIRun(t), newCLIRun(t)
			second.write(retagged("a-second-token").config(name + "-2"))
			second.must("apply", "-auto-approve")
			secondUID := fakeUID(t, clusterAPIPath(name+"-2"))
			a.write(retagged(earlierToken).config(name))
			a.must("apply", "-auto-approve")
			if warnsOfAnotherToken(t, a, name, "-destroy") {
				t.Fatal("the plan warns about the state's own token")
			}
			b := importedElsewhere(t, name, laterToken)
			uid := fakeUID(t, path)

			args := []string{"-destroy"}
			switch how {
			case "block removed":
				a.write(withoutTheCluster(name))
				args = nil
			case "replaced":
				a.write(underAnotherID(earlierToken, name, ""))
				args = nil
			case "replaced, new one first":
				a.write(underAnotherID("a-third-token", name, "  lifecycle {\n    create_before_destroy = true\n  }\n"))
				args = nil
			}
			if !warnsOfAnotherToken(t, a, name, args...) {
				t.Error("the plan deletes another deployment's cluster without a warning")
			}
			if how == "let go" {
				a.write(withoutTheCluster(name))
				a.must("state", "rm", clusterType+".test")
				a.leaves(path, 0, "", "apply", "-auto-approve")
				a.leaves(path, 0, "", "destroy", "-auto-approve")
				requireNoManagedState(t, a)
				if got := fakeUID(t, path); got != uid {
					t.Errorf("the other deployment's cluster went from uid %s to %s", uid, got)
				}
				b.step("the other deployment's plan", 0, "No changes", "plan", "-detailed-exitcode")
			} else {
				a.write(retagged(earlierToken).config(name))
				a.deletesOnce(path)
			}
			b.must("destroy", "-auto-approve")

			if got := fakeUID(t, clusterAPIPath(name+"-2")); got != secondUID {
				t.Errorf("the second cluster went from uid %s to %s", secondUID, got)
			}
			second.step("the second cluster's plan", 0, "No changes", "plan", "-detailed-exitcode")
			second.must("destroy", "-auto-approve")
		})
	}
}

// TestAccCreateToken_DestroyIsQuietAboutItsOwn plans the destroy of clusters
// that no other deployment took, including one whose token write lost its
// answer, and of rows that never wrote a token.
func TestAccCreateToken_DestroyIsQuietAboutItsOwn(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it changes tags and loses an answer")
	made := func(t *testing.T, name, token string) *cliRun {
		c := newCLIRun(t)
		c.write(retagged(token).config(name))
		c.must("apply", "-auto-approve")
		return c
	}
	for how, prepare := range map[string]func(t *testing.T, name string) *cliRun{
		"token changed": func(t *testing.T, name string) *cliRun {
			c := made(t, name, earlierToken)
			c.write(retagged(laterToken).config(name))
			c.must("apply", "-auto-approve")
			return c
		},
		"answer lost": func(t *testing.T, name string) *cliRun {
			return losesTokenWrite(t, name, lostWrite{status: http.StatusBadGateway, landed: true})
		},
		"answer and read lost": func(t *testing.T, name string) *cliRun {
			return losesTokenWrite(t, name, lostWrite{status: http.StatusBadGateway, landed: true, blind: true})
		},
		"tag removed": func(t *testing.T, name string) *cliRun {
			c := made(t, name, earlierToken)
			mustSend(t, http.MethodPatch, clusterAPIPath(name), `{"tags":{}}`)
			return c
		},
		"no token": func(t *testing.T, name string) *cliRun {
			c := made(t, name, "")
			setToken(t, clusterAPIPath(name), laterToken)
			return c
		},
		"imported": func(t *testing.T, name string) *cliRun {
			made(t, name, earlierToken).destroyOnCleanup()
			c := newCLIRun(t)
			c.write(strings.Replace(retagged("").config(name), name+"-sg", name+"-other-sg", 1))
			c.must("import", clusterType+".test", name)
			return c
		},
		"killed, then applied": func(t *testing.T, name string) *cliRun {
			c := killedAtToken(t, name, retagged(laterToken))
			renamed := retagged(laterToken)
			renamed.display = "renamed"
			c.write(renamed.config(name))
			c.must("apply", "-auto-approve")
			return c
		},
		"row from the first release": func(t *testing.T, name string) *cliRun {
			c := made(t, name, "")
			firstReleaseToken(t, clusterAPIPath(name))
			firstReleaseAttributes(t, c, clusterAddr)
			c.write(retagged(laterToken).config(name))
			c.must("apply", "-auto-approve")
			return c
		},
		"taken over by uid": func(t *testing.T, name string) *cliRun {
			c := made(t, name, "")
			mustSend(t, http.MethodPatch, clusterAPIPath(name), `{"tags":{}}`)
			c.must("state", "rm", clusterAddr)
			line := "  " + adoptLine(fakeUID(t, clusterAPIPath(name))) + "\n  cluster_type"
			c.write(formatted(strings.Replace(retagged(laterToken).config(name), "  cluster_type", line, 1)))
			c.must("apply", "-auto-approve")
			requireToken(t, name, laterToken)
			return c
		},
		"token taken back": func(t *testing.T, name string) *cliRun {
			c := made(t, name, earlierToken)
			setToken(t, clusterAPIPath(name), laterToken)
			c.step("write it back", 0, tokenRewritten, "apply", "-auto-approve")
			return c
		},
	} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			name := dashed("quiet", how)
			c := prepare(t, name)
			for _, refresh := range []string{"-refresh=true", "-refresh=false"} {
				if warnsOfAnotherToken(t, c, name, "-destroy", refresh) {
					t.Errorf("the destroy plan with %s warns", refresh)
				}
			}
			c.deletesOnce(clusterAPIPath(name))
		})
	}
}

// TestAccCreateToken_ReplacementKnowsTheConfiguredToken kills a run after its
// token write. The live token is then the configured one, so a plan that
// replaces the cluster doesn't blame another deployment. A destroy plan has no
// configuration to compare with and warns.
func TestAccCreateToken_ReplacementKnowsTheConfiguredToken(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it kills a run")
	const name = "killed-then-replaced"
	c := killedAtToken(t, name, retagged(laterToken))
	c.write(underAnotherID(laterToken, name, ""))
	if warnsOfAnotherToken(t, c, name) {
		t.Error("the replacement warns about the configured token")
	}
	mustSay(t, "the replacement with the configured token", c.must("plan"), sharedClusterToken, sharedClusterLoss)
	c.write(underAnotherID("a-third-token", name, ""))
	if !warnsOfAnotherToken(t, c, name) {
		t.Error("the replacement is quiet about a token that isn't configured")
	}
	c.write(retagged(laterToken).config(name))
	if !warnsOfAnotherToken(t, c, name, "-destroy") {
		t.Error("the destroy plan is quiet about a token that state has no record of")
	}
	c.deletesOnce(clusterAPIPath(name))
}

// TestAccCreateToken_SharedTokenIsOneDeployment gives two states one token. The
// second takes the object over, as a run after a lost state does. The cluster
// plans warn about deletion, and a destroy in either state deletes it for both.
func TestAccCreateToken_SharedTokenIsOneDeployment(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it counts requests")
	const cluster, killed, group = "shared-token", "shared-token-killed", "shared-token-group"
	stopped := retagged(earlierToken)
	stopped.display = createsSlowly
	for name, tc := range map[string]struct{ config, other, address, path, cluster string }{
		"cluster": {
			config: retagged(earlierToken).config(cluster), address: clusterAddr, path: clusterAPIPath(cluster), cluster: cluster,
			other: strings.Replace(retagged(earlierToken).config(cluster), cluster+"-sg", cluster+"-other-sg", 1),
		},
		"cluster after runner loss": {
			config: stopped.config(killed), address: clusterAddr, path: clusterAPIPath(killed), cluster: killed,
			other: strings.Replace(stopped.config(killed), killed+"-sg", killed+"-other-sg", 1),
		},
		"security group": {
			config: sharedGroup(group), other: sharedGroup(group), address: securityGroupType + ".test",
			path: projectAPIPath("/networking/security-groups/" + group),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			first, second := newCLIRun(t), newCLIRun(t)
			first.write(tc.config)
			if tc.cluster == killed {
				t.Cleanup(func() { cancelAndRemoveFromFake(t, killed) })
				first.must("apply", "-auto-approve", "-target="+securityGroupType+".a")
				killAfterAcceptedCreate(t, first, killed, os.Kill)
				if len(first.rowsAt(clusterAddr)) != 0 {
					t.Fatal("the killed run recorded the cluster")
				}
			}
			first.must("apply", "-auto-approve")
			uid := first.holds(tc.address, tc.path)
			second.write(tc.other)
			second.must("apply", "-auto-approve")
			if got := second.heldUID(tc.address); got != uid {
				t.Fatalf("the second state holds uid %s, want %s", got, uid)
			}
			first.step("the first state's plan", 0, "No changes", "plan", "-detailed-exitcode")
			if tc.cluster != "" {
				for _, holder := range []struct {
					state         *cliRun
					config, group string
				}{{first, tc.config, tc.cluster + "-sg"}, {second, tc.other, tc.cluster + "-other-sg"}} {
					checkSharedClusterReplacement(t, holder.state, tc.cluster, holder.group)
					holder.state.write(holder.config)
					for _, refresh := range []string{"-refresh=true", "-refresh=false"} {
						mustSay(t, "the destroy plan", holder.state.must("plan", "-destroy", refresh), sharedClusterLoss)
					}
				}
				refused := strings.Replace(tc.config, `"`+tc.cluster+`"`, `"`+tc.cluster+`-new"`, 1)
				first.write(refused)
				out, code := first.runCode("plan")
				if code != 1 || strings.Contains(out, sharedClusterToken) || strings.Contains(out, carriesAnotherToken) {
					t.Errorf("the refused plan exited %d or warned about sharing:\n%s", code, out)
				}
				mustSay(t, "the refused plan", out, "The plan is refused", "terraform destroy -refresh=false")
				first.write(tc.config)
			}
			// Also destroy from the first holder, which recovered after runner loss.
			if tc.cluster == killed {
				first, second = second, first
			}
			beside := projectAPIPath("/networking/security-groups/" + tc.cluster + "-sg")
			if tc.cluster == killed {
				beside = projectAPIPath("/networking/security-groups/" + tc.cluster + "-other-sg")
			}
			var besideUID string
			if tc.cluster != "" {
				besideUID = first.holds(securityGroupType+".a", beside)
			}
			second.deletesOnce(tc.path)
			if tc.cluster != "" && fakeUID(t, beside) != besideUID {
				t.Error("destroying the shared cluster changed the other state's security group")
			}
			first.step("the first state's destroy", 0, "", "destroy", "-auto-approve")
			requireNoManagedState(t, first)
		})
	}
}

func checkSharedClusterReplacement(t *testing.T, c *cliRun, name, group string) {
	t.Helper()
	resize, edit := retagged(earlierToken), retagged(earlierToken)
	resize.workers++
	edit.display = "renamed"
	writes := clusterWrites(t, clusterAPIPath(name))
	for _, plan := range []struct {
		name, config, action string
		args                 []string
		warn                 bool
	}{
		{name: "replace", config: underAnotherID(earlierToken, name, ""), action: "# " + clusterAddr + " must be replaced", warn: true},
		{name: "replace, new one first", config: underAnotherID(earlierToken, name, "  lifecycle {\n    create_before_destroy = true\n  }\n"), action: "# " + clusterAddr + " must be replaced", warn: true},
		{name: "resize", config: resize.config(name), action: "# " + clusterAddr + " will be updated in-place"},
		{name: "edit", config: edit.config(name), action: "# " + clusterAddr + " will be updated in-place"},
		{name: "refresh", config: underAnotherID(earlierToken, name, ""), action: "No changes", args: []string{"-refresh-only"}},
	} {
		c.write(strings.Replace(plan.config, name+"-sg", group, 1))
		checkSharedClusterPlan(t, c, plan.name, plan.action, plan.warn, plan.args...)
		if plan.warn {
			checkSharedClusterPlan(t, c, plan.name+" without refresh", plan.action, true, "-refresh=false")
		}
	}
	writes("the shared cluster plans")
}

func checkSharedClusterPlan(t *testing.T, c *cliRun, name, action string, warn bool, args ...string) {
	t.Helper()
	out := c.must(append([]string{"plan"}, args...)...)
	mustSay(t, name, out, action)
	if warn {
		mustSay(t, name, out, sharedClusterLoss)
	}
	if strings.Contains(out, sharedClusterToken) != warn || strings.Count(out, sharedClusterToken) > 1 || strings.Contains(out, carriesAnotherToken) {
		t.Errorf("%s warning should be present once: %t\n%s", name, warn, out)
	}
}

func sharedGroup(id string) string {
	return formatted(fmt.Sprintf("resource %q \"test\" {\n  id = %q\n  create_token = %q\n}\n", securityGroupType, id, earlierToken))
}
