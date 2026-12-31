//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const (
	carriesAnotherToken = "The cluster carries a create token this state didn't write"
	letGoOfTheCluster   = "take its block or its `for_each` key out of the configuration and run `terraform state rm '<address>'`"
)

// warnsOfAnotherToken plans the destroy, reports whether the plan warns, and
// requires that planning sent the cluster nothing.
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
// second takes the object over, as a run after a lost state does, so a
// destroy in either deletes it for both.
func TestAccCreateToken_SharedTokenIsOneDeployment(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it counts requests")
	const cluster, group = "shared-token", "shared-token-group"
	for name, tc := range map[string]struct{ config, other, address, path string }{
		"cluster": {
			config: retagged(earlierToken).config(cluster), address: clusterAddr, path: clusterAPIPath(cluster),
			other: strings.Replace(retagged(earlierToken).config(cluster), cluster+"-sg", cluster+"-other-sg", 1),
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
			first.must("apply", "-auto-approve")
			uid := fakeUID(t, tc.path)
			second.write(tc.other)
			second.must("apply", "-auto-approve")
			if got := second.heldUID(tc.address); got != uid {
				t.Fatalf("the second state holds uid %s, want %s", got, uid)
			}
			first.step("the first state's plan", 0, "No changes", "plan", "-detailed-exitcode")
			second.deletesOnce(tc.path)
			first.step("the first state's destroy", 0, "", "destroy", "-auto-approve")
			requireNoManagedState(t, first)
		})
	}
}

func sharedGroup(id string) string {
	return formatted(fmt.Sprintf("resource %q \"test\" {\n  id = %q\n  create_token = %q\n}\n", securityGroupType, id, earlierToken))
}
