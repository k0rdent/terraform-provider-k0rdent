package acceptance

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

// init resolves even development overrides. Serve the walkthrough binary
// from a mirror during init and keep the override for validate.
func prepareTofuNodes(t *testing.T, w *walkthroughDir, work string) {
	t.Helper()
	lock, err := os.ReadFile("testdata/nodes.tofu.lock.hcl")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(w.dir, ".terraform.lock.hcl"), string(lock))

	address := providerAddress(t)
	bin := filepath.Join(work, "bin")
	mirror := filepath.Join(work, "mirror")
	dir := filepath.Join(mirror, address, pipelineProviderVersion, runtime.GOOS+"_"+runtime.GOARCH)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	name := "terraform-provider-" + provider.ProviderTypeName
	if err := os.Link(filepath.Join(bin, name), filepath.Join(dir, name+"_v"+pipelineProviderVersion)); err != nil {
		t.Fatal(err)
	}
	rc := filepath.Join(work, "nodes.tfrc")
	w.env = append(slices.Clone(w.env), "TF_CLI_CONFIG_FILE="+rc)
	writeFile(t, rc, fmt.Sprintf(`provider_installation {
  dev_overrides {
    %q = %q
  }
  filesystem_mirror {
    path = %q
    include = [%q]
  }
  direct {
    include = [%q]
  }
}
`, address, bin, mirror, address, openTofuRegistry+"/hashicorp/kubernetes"))
	// OpenTofu requires a lock entry even for a local development build.
	// Add only that build to the temporary copy of the signed provider lock.
	w.run("providers", "lock", "-fs-mirror="+mirror, address)
}

// TestAccWalkthrough_ApplyAndDestroy follows docs/guides/walkthrough-hardware.md against the fake,
// as make walkthrough-test does: source setup.sh, apply look/, then copy each
// directory, fill in its terraform.tfvars, apply, plan again and destroy.
// network/ runs again through walkthrough.sh, and full/ runs twice, as
// shipped and with every switch on. It stops at the first step that fails.
func TestAccWalkthrough_ApplyAndDestroy(t *testing.T) { //nolint:paralleltest // look/ lists everything the shared fake holds
	if !againstFake(t) {
		return
	}
	root, err := filepath.Abs("../../examples/walkthrough")
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	env, answers := walkthroughShell(t, root, work)
	look := copyWalkthrough(t, root, "look", work, env)
	pick := pickLook(look)
	step(t, "look", func(t *testing.T) {
		look.t = t
		var o lookOutputs
		look.output(&o)
		check(t, "look lists the roles", len(o.InOrganization.Roles) > 0)
		// Listing roles needs iam-viewer, so read_roles = false has to skip the read itself, not only hide it.
		look.appliesUnchanged("-var", "read_roles=false")
		look.output(&o)
		check(t, "with read_roles=false, in_organization has an id and no roles", o.InOrganization.ID != "" && o.InOrganization.Roles == nil)
		check(t, "with read_roles=false, look reads no roles", !regexp.MustCompile(`(?m)^data\.`+provider.ResourceName("roles")).MatchString(look.run("state", "list")))
	})
	sshKey, secret := walkthroughSecrets(t)
	env = append(env, secret)
	for _, name := range []string{"cluster", "cluster-own-project"} {
		step(t, name, func(t *testing.T) {
			w := copyWalkthrough(t, root, name, work, env)
			refusesUntilFilled(w)
			w.fill(readerTfvars(name, "ci", sshKey, pick))
			w.run("plan", "-input=false")
			w.run("apply", "-auto-approve", "-input=false")
			// Only cluster/ takes an SSH key.
			if name == "cluster" && !regexp.MustCompile(`username *= "ops"`).MatchString(w.run("show")) {
				t.Fatal("the cluster has no ssh_access in state")
			}
			w.plansEmpty("after the apply")
			w.edit("main.tf", func(s string) (string, error) {
				if !clusterName.MatchString(s) {
					return "", errors.New("no cluster display_name to change")
				}
				return clusterName.ReplaceAllLiteralString(s, `  display_name = "${var.prefix} walkthrough, changed"`), nil
			})
			w.plansOneUpdate("-input=false")
			w.run("apply", "-auto-approve", "-input=false")
			w.plansEmpty("after the change")
			w.run("destroy", "-auto-approve", "-input=false")
		})
	}
	// nodes/ needs a real cluster's API server, which the fake doesn't run, so
	// init and validate catch a change to the kubernetes provider, or to the
	// kubeconfig's attributes, that breaks it.
	step(t, "nodes", func(t *testing.T) {
		w := copyWalkthrough(t, root, "nodes", work, env)
		if underOpenTofu(t) {
			prepareTofuNodes(t, &w, work)
		}
		w.run("init", "-input=false", "-backend=false", "-lockfile=readonly")
		w.run("validate")
	})
	step(t, "network", func(t *testing.T) {
		w := copyWalkthrough(t, root, "network", work, env)
		refusesUntilFilled(w)
		w.fill(readerTfvars("network", "ci", sshKey, pick))
		if out := w.run("plan", "-input=false"); !strings.Contains(out, "3 to add, 0 to change, 0 to destroy") {
			t.Fatalf("the plan is not one network, one subnet and one group:\n%s", out)
		}
		w.run("apply", "-auto-approve", "-input=false")
		var o struct {
			Subnet        struct{ CIDR string }
			SecurityGroup struct{ Rules []string } `json:"security_group"`
		}
		w.output(&o)
		r := o.SecurityGroup.Rules
		check(t, "the subnet has a CIDR", strings.Contains(o.Subnet.CIDR, "/"))
		check(t, "the group has 15 rules", len(r) == 15)
		check(t, "a rule lets 22 in from 203.0.113.0/24", matching(r, strings.Contains, " 22 from 203.0.113.0/24") > 0)
		check(t, "a rule denies 22 from 0.0.0.0/0", matching(r, strings.HasPrefix, "in:  deny tcp 22 from 0.0.0.0/0") > 0)
		check(t, "no rule lets everything out", matching(r, strings.HasPrefix, "out: permit any") == 0)
		w.plansEmpty("after the apply")
		w.run("destroy", "-auto-approve", "-input=false")
	})
	step(t, "walkthrough.sh", func(t *testing.T) { quickPath(t, root, work, env, answers, sshKey, pick) })
	for _, name := range []string{"full", "full-everything"} {
		step(t, name, func(t *testing.T) {
			look.t = t
			runFull(t, root, work, env, look, name, sshKey, pick)
		})
	}
}

var clusterName = regexp.MustCompile(`(?m)^  display_name = "\$\{var\.prefix\} walkthrough"$`)

type lookOutputs struct {
	InOrganization struct {
		ID    string
		Roles []any
	} `json:"in_organization"`
	InProject struct {
		ID       string
		Networks []string
		VPCs     []any
		Subnets  map[string]any
	} `json:"in_project"`
	Webhooks map[string]string
}

// check fails t, without stopping it, unless ok.
func check(t *testing.T, what string, ok bool) {
	t.Helper()
	if !ok {
		t.Errorf("not so: %s", what)
	}
}

// matching counts the rules that match s, by strings.Contains or strings.HasPrefix.
func matching(rules []string, match func(string, string) bool, s string) int {
	n := 0
	for _, r := range rules {
		if match(r, s) {
			n++
		}
	}
	return n
}

// walkthroughShell builds this tree where docs/guides/build-from-source.md puts the
// build and sources setup.sh as a reader does, in a shell that has another
// landscape's settings, answering with the fake's endpoint and credential.
// It returns the environment setup.sh leaves, and the answers.
func walkthroughShell(t *testing.T, root, work string) (env []string, answers string) {
	t.Helper()
	cache := filepath.Join(work, "cache")
	clean := []string{"TF_CLI_CONFIG_FILE", "XDG_CACHE_HOME", "TF_IN_AUTOMATION", "TF_BIN", provider.EnvVar("ENDPOINT"),
		provider.EnvVar("CLIENT_ID"), provider.EnvVar("CLIENT_SECRET"), provider.EnvVar("REGION"), provider.EnvVar("PROJECT"), provider.EnvVar("API_KEY")}
	env = append(environWithout(clean...), "XDG_CACHE_HOME="+cache, "TF_IN_AUTOMATION=1", "TF_BIN="+os.Getenv("TF_ACC_TERRAFORM_PATH"),
		provider.EnvVar("REGION")+"=left-over", provider.EnvVar("API_KEY")+"=left-over")
	setup := filepath.Join(root, "setup.sh")
	if _, err := sourceSetup(env, setup, "", clean); err == nil {
		t.Fatal("setup.sh succeeded with no provider build")
	}
	bin := filepath.Join(work, "bin")
	buildProvider(t, "0.0.0-walkthrough", filepath.Join(bin, "terraform-provider-"+provider.ProviderTypeName))
	rc := filepath.Join(cache, provider.ProviderTypeName+"-dev", "terraform.rc")
	if err := os.MkdirAll(filepath.Dir(rc), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, rc, devRC(bin))
	answers = endpoint + "\n" + os.Getenv(provider.EnvVar("CLIENT_ID")) + "\n" + os.Getenv(provider.EnvVar("CLIENT_SECRET")) + "\n"
	env, err := sourceSetup(env, setup, answers, clean)
	switch {
	case err != nil:
		t.Fatal(err)
	case getenv(env, "TF_CLI_CONFIG_FILE") != rc:
		t.Fatal("setup.sh did not point Terraform at the build")
	case getenv(env, provider.EnvVar("ENDPOINT")) != endpoint:
		t.Fatal("setup.sh did not set the endpoint")
	case getenv(env, provider.EnvVar("REGION"))+getenv(env, provider.EnvVar("API_KEY")) != "":
		t.Fatal("setup.sh left another landscape's settings")
	}
	return env, answers
}

// sourceSetup sources setup.sh in bash with answers on stdin, and returns env
// with each of keys as setup.sh left it.
func sourceSetup(env []string, setup, answers string, keys []string) ([]string, error) {
	script := `. "$1" || exit 1; shift; for k; do [ -n "${!k+set}" ] && printf '%s=%s\0' "$k" "${!k}"; done; true`
	out, _, err := execIn(env, "", answers, "bash", append([]string{"-c", script, "bash", setup}, keys...)...)
	if err != nil {
		return nil, err
	}
	var left []string
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); !slices.Contains(keys, k) {
			left = append(left, kv)
		}
	}
	return append(left, strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")...), nil
}

// refusesUntilFilled: a terraform.tfvars as shipped stops the plan, naming
// the value to set.
func refusesUntilFilled(w walkthroughDir) {
	w.t.Helper()
	if out, err := w.try("plan", "-input=false"); err == nil || !strings.Contains(string(out), "Set prefix in terraform.tfvars") {
		w.t.Fatalf("an empty terraform.tfvars did not stop the plan by name:\n%s", out)
	}
}

func (w walkthroughDir) plansEmpty(when string) {
	w.t.Helper()
	if _, err := w.try("plan", "-detailed-exitcode", "-input=false"); err != nil {
		w.t.Fatalf("%s: the plan %s isn't empty: %v", w.name, when, err)
	}
}

func (w walkthroughDir) plansOneUpdate(args ...string) {
	w.t.Helper()
	if out := w.run(append([]string{"plan"}, args...)...); !strings.Contains(out, "Plan: 0 to add, 1 to change, 0 to destroy.") {
		w.t.Fatalf("%s: the change is not one update in place:\n%s", w.name, out)
	}
}

// quickPath runs `walkthrough.sh setup` on this tree, then up and down on
// network/ in the run folder it made, as a reader in a hurry would. The tree
// may have changes not committed yet, so setup gets a commit of it from git
// stash create, which changes nothing in the tree or the stash.
func quickPath(t *testing.T, root, work string, env []string, answers, sshKey string, pick lookPicks) {
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = testutil.GitEnv("GIT_AUTHOR_NAME=ci", "GIT_AUTHOR_EMAIL=ci@localhost", "GIT_COMMITTER_NAME=ci", "GIT_COMMITTER_EMAIL=ci@localhost")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %s: %v", strings.Join(args, " "), err)
		}
		return strings.TrimSpace(string(out))
	}
	runs := filepath.Join(work, "runs")
	t.Cleanup(func() {
		// setup made a worktree of this clone under runs. Only that one goes.
		resolved, linkErr := filepath.EvalSymlinks(work)
		if linkErr != nil {
			t.Error(linkErr)
		}
		for _, line := range strings.Split(git("worktree", "list", "--porcelain"), "\n") {
			if wt, ok := strings.CutPrefix(line, "worktree "); ok && (strings.HasPrefix(wt, runs+"/") || strings.HasPrefix(wt, resolved+"/")) {
				git("worktree", "remove", "--force", wt)
			}
		}
	})
	ref := cmp.Or(git("stash", "create"), "HEAD")
	config := filepath.Join(work, "config", provider.ProviderTypeName+"-walkthrough")
	if err := os.MkdirAll(config, 0o700); err != nil {
		t.Fatal(err)
	}
	network, err := os.ReadFile(filepath.Join(root, "network", "terraform.tfvars"))
	if err != nil {
		t.Fatal(err)
	}
	filled, err := readerTfvars("network", "quick", sshKey, pick).Into("network", string(network))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(config, "network.tfvars"), filled)
	quick := func(dir, stdin, script string, args ...string) (string, error) {
		_, all, runErr := execIn(append(slices.Clip(env), "XDG_CONFIG_HOME="+filepath.Dir(config), "WALKTHROUGH_RUNS="+runs),
			dir, stdin, "bash", append([]string{"-c", script, "bash"}, args...)...)
		return string(all), runErr
	}
	out, err := quick("", "", `"$1" setup "$2"`, filepath.Join(root, "walkthrough.sh"), ref)
	if err != nil {
		t.Fatal(err)
	}
	made, err := filepath.Glob(filepath.Join(runs, "*"))
	if err != nil || len(made) != 1 {
		t.Fatalf("setup made %d run folders, not one:\n%s", len(made), out)
	}
	run, wt := made[0], filepath.Join(made[0], "walkthrough")
	if info, statErr := os.Stat(filepath.Join(run, "bin", "terraform-provider-"+provider.ProviderTypeName)); statErr != nil || info.Mode()&0o100 == 0 {
		t.Errorf("setup left no build in %s", run)
	}
	if _, statErr := os.Stat(filepath.Join(run, "terraform.rc")); statErr != nil {
		t.Errorf("setup left no terraform.rc in %s", run)
	}
	check(t, "setup printed its commands", regexp.MustCompile(`(?m)^\$ go build -o `).MatchString(out))
	tfvars := func(dir string) string {
		body, readErr := os.ReadFile(filepath.Join(wt, dir, "terraform.tfvars"))
		if readErr != nil {
			t.Error(readErr)
		}
		return string(body)
	}
	check(t, "setup copied network.tfvars from the config directory", strings.Contains(tfvars("network"), `"quick"`))
	check(t, "setup left alone a terraform.tfvars it had no file for", regexp.MustCompile(`(?m)^prefix *= *""`).MatchString(tfvars("cluster")))
	if t.Failed() {
		t.FailNow()
	}
	sourced := func(args ...string) (string, error) {
		return quick(wt, answers, `. ./setup.sh && ./walkthrough.sh "$@"`, args...)
	}
	expect := func(what string, ok bool, out string, err error, saying ...string) {
		if (err == nil) != ok || slices.ContainsFunc(saying, func(s string) bool { return !strings.Contains(out, s) }) {
			t.Fatalf("walkthrough.sh: not so: %s: %v\n%s", what, err, out)
		}
	}
	out, err = quick(wt, "", "./walkthrough.sh up network")
	expect("up refuses until setup.sh points the shell at this run's build", false, out, err, "setup.sh in ")
	out, err = sourced("up", "cluster")
	expect("setup.sh names the run's build, and up refuses an empty terraform.tfvars", false, out, err,
		"Provider build: "+filepath.Join(run, "bin"), "Fill in cluster/terraform.tfvars")
	out, err = sourced("up", "network", "-auto-approve", "-input=false")
	expect("up plans, applies, then plans no changes", true, out, err, "No changes after the apply")
	if _, statErr := os.Stat(filepath.Join(wt, "network", "terraform.tfstate")); statErr != nil {
		t.Fatal("the state is not in the run folder")
	}
	out, err = sourced("down", "network", "-auto-approve", "-input=false")
	expect("down destroys it", true, out, err, "Destroy complete")
}

// fullOutputs is what full/'s outputs say ran.
type fullOutputs struct {
	Scorecard map[string]string
	Cluster   struct {
		State    string
		SSHUsers []string `json:"ssh_users"`
	}
	Network   struct{ Subnets map[string]string }
	Filtering struct {
		Group       string
		Rules       []string
		VPCBindings map[string][]string `json:"vpc_bindings"`
	}
}

// runFull runs name, full/ or full-everything, and look/ again once it's built.
func runFull(t *testing.T, root, work string, env []string, look walkthroughDir, name, sshKey string, pick lookPicks) {
	everything := name == "full-everything"
	w := copyWalkthrough(t, root, name, work, env)
	refusesUntilFilled(w)
	w.fill(readerTfvars(name, "ci", sshKey, pick))
	// A first plan that warns teaches people to skim past warnings. The provider build's own warning is the only one allowed.
	for _, line := range regexp.MustCompile(`(?m)^Warning: .*`).FindAllString(w.run("plan", "-input=false"), -1) {
		if !strings.Contains(line, "Provider development overrides are in effect") {
			t.Fatalf("the first plan warns: %s", line)
		}
	}
	w.run("apply", "-auto-approve", "-input=false")
	t.Log(w.run("output"))
	var o fullOutputs
	w.output(&o)
	sc, r, values := o.Scorecard, o.Filtering.Rules, func(m map[string]string) []string { return slices.Collect(maps.Values(m)) }
	if everything {
		check(t, "every switch is on", matching(values(sc), strings.HasPrefix, "off.") == 0)
		check(t, "2 of 2 hosts are ready", strings.HasSuffix(sc["instance group"], "2 of 2 hosts ready"))
		check(t, "the file store settled", strings.HasSuffix(sc["file store"], ", settled"))
		check(t, "the cluster's side of the peering is active", strings.HasSuffix(sc["vpc peering"], "the cluster's side active"))
	} else {
		check(t, "the webhook is made", strings.HasPrefix(sc["webhook"], "made "))
		check(t, "the instance group is off", strings.HasPrefix(sc["instance group"], "off."))
	}
	check(t, "within every quota limit", sc["quota"] == "within every limit")
	check(t, "the tags landed", sc["tags landed"] == "network yes, security group yes")
	check(t, "19 rules sent and on the platform", strings.HasSuffix(sc["security group on the cluster"], "rules: 19 sent, 19 on the platform"))
	check(t, "one active webhook to the URL", strings.HasSuffix(sc["webhook"], ", active, subscriptions to this URL: 1"))
	check(t, "the cluster is active with ops on it", o.Cluster.State == "active" && slices.Equal(o.Cluster.SSHUsers, []string{"ops"}))
	check(t, "a /28 subnet each for nodes and storage", slices.Equal(slices.Sorted(maps.Keys(o.Network.Subnets)), []string{"nodes", "storage"}) &&
		matching(values(o.Network.Subnets), strings.Contains, "/28") == len(o.Network.Subnets))
	check(t, "19 rules", len(r) == 19)
	check(t, "3 rules from 198.51.100.0/25", matching(r, strings.Contains, " from 198.51.100.0/25") == 3)
	check(t, "2 denies from 0.0.0.0/0", matching(r, func(r, _ string) bool {
		return strings.HasPrefix(r, "in:  deny ") && strings.Contains(r, " from 0.0.0.0/0 ")
	}, "") == 2)
	check(t, "no deny on 6443", matching(r, strings.HasPrefix, "in:  deny tcp 6443") == 0)
	check(t, "no rule lets everything out", matching(r, strings.HasPrefix, "out: permit any") == 0)
	check(t, "ssh answers out from port 22", matching(r, strings.HasPrefix, "out: permit tcp from port 22 ") > 0)
	// Each VPC keeps its own default group, after ours. A list without it would replace the default's rules for traffic between the VPC's subnets.
	check(t, "each VPC has its default group after ours", strings.HasSuffix(sc["security group on the VPCs"], ", each with its default group after it"))
	others := map[string]bool{}
	for _, b := range o.Filtering.VPCBindings {
		check(t, "a VPC binds our group, then a default of its own", len(b) == 2 && b[0] == o.Filtering.Group && b[1] != o.Filtering.Group && !others[b[1]])
		if len(b) == 2 {
			others[b[1]] = true
		}
	}
	check(t, "a VPC is bound", len(o.Filtering.VPCBindings) >= 1)
	if t.Failed() {
		t.FailNow()
	}
	look.appliesUnchanged()
	var l lookOutputs
	look.output(&l)
	check(t, "look sees one active webhook", len(l.Webhooks) == 1 && matching(values(l.Webhooks), strings.HasPrefix, "active") == 1)
	if !everything {
		check(t, "look reads what full built in its project", l.InProject.ID == pick.Project+" in "+pick.Region &&
			matching(l.InProject.Networks, strings.HasPrefix, "ci-walkthrough ") > 0 && len(l.InProject.VPCs) > 0 && len(l.InProject.Subnets) > 0)
	}
	if t.Failed() {
		t.FailNow()
	}
	w.plansEmpty("after the apply")
	w.run("destroy", "-auto-approve", "-input=false")
}
