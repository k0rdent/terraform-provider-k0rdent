package realapi

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

// The fake's own seeded landscape.
const (
	fakeRegion      = "us-texas-1"
	fakeProject     = "demo"
	fakeClusterType = "gpu-training"
)

// server is a process this run started that serves on loopback: the fake, or
// fakedrift's recorder in front of an API.
type server struct {
	cmd *exec.Cmd
	url string
}

// start runs bin with args, and waits for it to print its URL on the first
// line of its stdout. The rest is drained, or it blocks on a full pipe.
func start(bin, log string, args ...string) (*server, error) {
	cmd := exec.Command(bin, args...) //nolint:gosec // a tool this run built
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	f, err := os.Create(log) //nolint:gosec // under the run's own directory
	if err != nil {
		return nil, err
	}
	cmd.Stderr = f
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	go drain(stdout)
	if err != nil {
		stopProcess(cmd)
		return nil, fail("%s did not start: %s", filepath.Base(bin), readText(log))
	}
	return &server{cmd: cmd, url: strings.TrimSpace(line)}, nil
}

func (s *server) stop() {
	if s != nil {
		stopProcess(s.cmd)
	}
}

// stopProcess kills a process this run started and reaps it. A kill is how
// it ends, so the status it ends with says nothing.
func stopProcess(cmd *exec.Cmd) {
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		fmt.Fprintln(os.Stderr, "could not stop", filepath.Base(cmd.Path)+":", err)
	}
	if err := cmd.Wait(); err == nil {
		return
	}
}

// drain reads a server's output after its first line until it closes, or it
// blocks on a full pipe and stops serving.
func drain(r io.Reader) {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return
	}
}

// fakeSecrets reads the credentials the fake wrote for this run.
func fakeSecrets(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // the fake wrote it, under the run's own directory
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, l := range strings.Split(string(raw), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok && !strings.HasPrefix(k, "#") {
			out[k] = strings.Trim(v, "'")
		}
	}
	return out, nil
}

// tools is what a run builds: the provider, the fake and fakedrift.
type tools struct{ rc, fake, drift string }

func buildTools(ctx context.Context, o *output, repo, work string) (tools, error) {
	var t tools
	var err error
	if t.rc, err = buildProvider(ctx, o, repo, work, "0.0.0-real-api"); err != nil {
		return t, err
	}
	if t.fake, err = goBuild(ctx, repo, work, "internal/tools/fakeapi"); err != nil {
		return t, err
	}
	t.drift, err = goBuild(ctx, repo, work, "internal/tools/fakedrift")
	return t, err
}

// sshKey makes a key pair under dir, as a reader makes theirs, and returns
// the public key's path.
func sshKey(dir, comment string) (string, error) {
	key := filepath.Join(dir, "id_ed25519")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", comment, "-f", key).CombinedOutput(); err != nil { //nolint:gosec // a path under the run's own directory
		return "", fail("could not make an SSH key: %v: %s", err, out)
	}
	return key + ".pub", nil
}

// lifecycle applies ci/real-api/lifecycle in dir, plans again, imports both
// resources by their ids, plans, and destroys. Each step's exit status goes
// to dir/steps.
func lifecycle(ctx context.Context, r *tfRun, repo, region, project string) error {
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return err
	}
	if err := os.CopyFS(r.dir, os.DirFS(filepath.Join(repo, "ci", "real-api", "lifecycle"))); err != nil {
		return err
	}
	cluster, group := resourceName("kubernetes_cluster")+".c", resourceName("instance_group")+".g"
	for _, s := range []struct {
		name string
		args []string
	}{
		{"apply", []string{"apply", flagAutoApprove, flagNoInput}},
		{"replan", []string{"plan", flagDetailedExitcode, flagNoInput}},
		{"", []string{"state", "rm", cluster, group}},
		{"import-cluster", []string{"import", flagNoInput, cluster, region + "/" + project + "/real-api-check-c"}},
		{"import-group", []string{"import", flagNoInput, group, region + "/" + project + "/real-api-check-g"}},
		{"plan-after-import", []string{"plan", flagDetailedExitcode, flagNoInput}},
	} {
		if s.name == "" {
			// state rm reads no API, so it mints nothing, needs no pause, and
			// isn't a step of its own.
			if _, err := r.output(r.dir, s.args...); err != nil {
				r.o.warn("%s: %v", strings.Join(s.args, " "), err)
			}
		} else if r.step(ctx, s.name, r.dir, s.args...) == errStopped {
			return errStopped
		}
	}
	return r.destroyAndCheck(ctx, "destroy", r.dir, region, project, "")
}

// side is which walkthrough a run applies: kind's fake or real side, or
// hardware mode's.
type side string

const (
	kindFake side = "fake"
	kindReal side = "real"
	hwFake   side = "hw-fake"
	hwReal   side = "hw-real"
)

// fullEverything is the walkthrough directory hardware mode runs.
const fullEverything = "full-everything"

// walkthroughs applies look/, then every directory of examples/walkthrough the
// fake can apply, as a reader runs them: terraform.tfvars filled in from what
// look/ printed, apply, plan again, destroy. On kind the landscape gaps apply.
// Hardware mode runs only full-everything, with its build switches, and
// hw-real builds where the runner said, not where look/ pointed. Each step's
// exit status goes to r.dir/steps.
func walkthroughs(ctx context.Context, r *tfRun, repo string, sd side, hw *hwRun) error {
	examples := filepath.Join(repo, "examples", "walkthrough")
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return err
	}
	bad := func(step string, err error) {
		appendLine(filepath.Join(r.dir, "steps"), step+" 1")
		appendLine(filepath.Join(r.dir, step+".log"), err.Error())
		r.result("FAIL", filepath.Base(r.dir)+"/"+step, err.Error())
	}
	look := filepath.Join(r.dir, "look")
	if err := os.CopyFS(look, os.DirFS(filepath.Join(examples, "look"))); err != nil {
		return err
	}
	if err := r.step(ctx, "look", look, "apply", flagAutoApprove, flagNoInput); err != nil {
		return stopped(err)
	}
	out, err := r.output(look, "output", "-json")
	pick, perr := walkthrough.Pick(out)
	if err = cmp.Or(err, perr); err != nil {
		bad("look-output", err)
		return nil
	}
	if sd == hwReal {
		// What the runner named, not what look/ listed first: on a shared
		// landscape the first project or cluster type is someone else's.
		pick.Region, pick.Project, pick.ClusterType, pick.Filtered = hw.region, hw.project, hw.clusterType, hw.clusterType
		pick.Organization = cmp.Or(os.Getenv("REAL_API_ORGANIZATION"), pick.Organization)
	}
	key, err := sshKey(r.dir, "walkthrough@ci")
	if err != nil {
		return err
	}
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	r.env = append(slices.Clip(r.env), "TF_VAR_webhook_secret="+hex.EncodeToString(secret))
	keep := sd == hwReal && os.Getenv("REAL_API_KEEP") == "1"
	dirs, err := walkthrough.Dirs(examples)
	if err != nil {
		return err
	}
	prefix := "rapi"
	if hw != nil {
		prefix = hw.id
	}
	for _, d := range dirs[1:] {
		if (sd == hwFake || sd == hwReal) && d != fullEverything {
			continue
		}
		dir := filepath.Join(r.dir, d)
		if err = os.CopyFS(dir, os.DirFS(filepath.Join(examples, strings.TrimSuffix(d, "-everything")))); err != nil {
			return err
		}
		f := walkthrough.Reader(d, prefix, key, pick)
		if sd == hwFake || sd == hwReal {
			hw.switches(&f, sd)
		} else if err = kindGaps(&f, dir, d, sd); err != nil {
			bad(d+"-gaps", err)
			continue
		}
		if err = f.Fill(d, dir); err != nil {
			bad(d+"-tfvars", err)
			continue
		}
		if err = r.step(ctx, d+"-apply", dir, "apply", flagAutoApprove, flagNoInput); err == nil {
			err = r.step(ctx, d+"-replan", dir, "plan", flagDetailedExitcode, flagNoInput)
		}
		if errors.Is(err, errStopped) {
			return err
		}
		// A run with no cluster grows the group's worker pool by one and
		// plans again, so the scale path meets the landscape too. On a quota
		// of three servers that is the peak: two for the group, one more
		// while it grows.
		if hw != nil && !hw.on("cluster") && hw.on("instance_group") {
			if err = hw.grow(r, dir); err != nil {
				bad(d+"-grow", fail("could not read the instance group's worker pool from %s: %v", dir, err))
			} else if err = r.step(ctx, d+"-grow-apply", dir, "apply", flagAutoApprove, flagNoInput); err == nil {
				err = r.step(ctx, d+"-grow-replan", dir, "plan", flagDetailedExitcode, flagNoInput)
			}
		}
		if errors.Is(err, errStopped) || ctx.Err() != nil {
			return errStopped
		}
		if !keep {
			if err := r.destroyWalkthrough(ctx, d, dir, pick, prefix); err != nil {
				return err
			}
		}
	}
	if !keep {
		return r.destroyAndCheck(ctx, "look-destroy", look, pick.Region, pick.Project, "")
	}
	return nil
}

// stopped passes on only a step a signal stopped.
func stopped(err error) error {
	if err == errStopped {
		return err
	}
	return nil
}

// kindGaps changes the copy dir of walkthrough d for each gap
// REAL_API_WALKTHROUGH_GAPS names, in one stated way each, and fails when the
// line it changes has moved. subnet-cidr drops a check, so only the real
// side's copy. The others turn a resource off, so both sides' copies, or the
// fake records requests the stack never got and the compare reads them as
// drift.
//
//	subnet-cidr    the stack answers a subnet's CIDR without allocating it
//	               from the pool, as kind does. full/ drops its check that
//	               each subnet is inside its pool
//	no-file-store  the stack runs no storage service, as kind doesn't.
//	               full-everything leaves file_store off
//	no-hosts       the stack has no server for an instance group's host, as
//	               kind has none. full-everything leaves instance_group off,
//	               and vpc_peering, which peers with the group's VPC
func kindGaps(f *walkthrough.Tfvars, dir, d string, sd side) error {
	named := strings.Fields(os.Getenv("REAL_API_WALKTHROUGH_GAPS"))
	if d != "full" && d != fullEverything {
		return nil
	}
	if sd == kindReal && slices.Contains(named, "subnet-cidr") {
		path := filepath.Join(dir, "main.tf")
		raw, err := os.ReadFile(path) //nolint:gosec // a copy under the run's own directory
		if err != nil {
			return err
		}
		s := string(raw)
		i := strings.Index(s, "    postcondition {\n      condition = self.cidr != \"\"")
		if i < 0 {
			return fail("the subnet-cidr gap: full/main.tf has no subnet postcondition on self.cidr any more")
		}
		j := strings.Index(s[i:], "error_message")
		k := strings.Index(s[i+j:], "    }\n")
		if j < 0 || k < 0 {
			return fail("the subnet-cidr gap: full/main.tf's subnet postcondition has no end")
		}
		if err := os.WriteFile(path, []byte(s[:i]+s[i+j+k+6:]), 0o600); err != nil {
			return err
		}
	}
	if d == fullEverything {
		f.Build = map[string]bool{}
		if slices.Contains(named, "no-file-store") {
			f.Build["file_store"] = false
		}
		if slices.Contains(named, "no-hosts") {
			f.Build["instance_group"], f.Build["vpc_peering"] = false, false
		}
	}
	return nil
}

// failedSteps names each step in dir/steps that didn't exit 0.
func failedSteps(dir string) []string {
	raw := []byte(readText(filepath.Join(dir, "steps")))
	var bad []string
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if name, code, _ := strings.Cut(l, " "); code != "0" && name != "" {
			bad = append(bad, fmt.Sprintf("%s (exit %s)", name, code))
		}
	}
	return bad
}

// passed says whether every step in dir passed, naming the ones that didn't.
func passed(o *output, dir, label string) bool {
	if bad := failedSteps(dir); len(bad) > 0 {
		o.warn("%s: %s", label, strings.Join(bad, " "))
		o.warn("logs in %s", dir)
		return false
	}
	raw := []byte(readText(filepath.Join(dir, "steps")))
	o.good("%s: %d steps passed", label, strings.Count(string(raw), "\n"))
	return true
}

// checkRun is make real-api-check: the lifecycle and the walkthroughs against
// the fake and against the kind stack, through fakedrift's recorder, then
// fakedrift compare, then make live against the stack. It writes
// ci/real-api/record.json when every step passes, and refuses an endpoint
// that isn't on localhost.
func checkRun(ctx context.Context, o *output, repo string) error {
	s, err := readStackEnv("TESTING.md lists what make real-api-check needs.")
	if err != nil {
		return err
	}
	for _, v := range []string{"CLIENT_ID", "CLIENT_SECRET"} {
		if getenv(v) == "" {
			return fail("%s is not set. TESTING.md lists what make real-api-check needs", envVar(v))
		}
	}
	landscapeGaps := strings.Fields(os.Getenv("REAL_API_WALKTHROUGH_GAPS"))
	for _, g := range landscapeGaps {
		if !slices.Contains(gaps, g) {
			return fail("REAL_API_WALKTHROUGH_GAPS names %s. The gaps are: %s", g, strings.Join(gaps, " "))
		}
	}
	clusterType := os.Getenv("REAL_API_CLUSTER_TYPE")
	if clusterType == "" {
		return fail("REAL_API_CLUSTER_TYPE is not set. It is a cluster type id in %s with a worker pool", envVar("REGION"))
	}
	if err = need("kubectl", "go", "ssh-keygen"); err != nil {
		return err
	}
	bin, err := terraformBin()
	if err != nil {
		return err
	}
	api, err := s.vet(ctx, o, repo, "the comparison would count it")
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "real-api-check-")
	if err != nil {
		return err
	}
	o.step("Build")
	t, err := buildTools(ctx, o, repo, work)
	if err != nil {
		return err
	}
	key, err := sshKey(work, "real-api-check")
	if err != nil {
		return err
	}
	pub, err := os.ReadFile(key) //nolint:gosec // under the run's own directory
	if err != nil {
		return err
	}
	common := map[string]string{"TF_CLI_CONFIG_FILE": t.rc, "TF_IN_AUTOMATION": "1", "TF_VAR_ssh_public_key": strings.TrimSpace(string(pub))}

	o.step("Fake drift: the lifecycle against the fake")
	fake, err := start(t.fake, filepath.Join(work, "fake.log"), "-secrets-file", filepath.Join(work, "fake-secrets.env"))
	if err != nil {
		return err
	}
	defer fake.stop()
	secrets, err := fakeSecrets(filepath.Join(work, "fake-secrets.env"))
	if err != nil {
		return err
	}
	rec, err := start(t.drift, filepath.Join(work, "fake.ndjson.log"), "record", "-upstream", fake.url, "-out", filepath.Join(work, "fake.ndjson"))
	if err != nil {
		return err
	}
	defer rec.stop()
	fakeEnv := map[string]string{envVar("ENDPOINT"): rec.url, envVar("CLIENT_ID"): secrets["FAKE_CLIENT_ID"], envVar("CLIENT_SECRET"): secrets["FAKE_CLIENT_SECRET"]}
	merge := func(ms ...map[string]string) map[string]string {
		out := map[string]string{}
		for _, m := range ms {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}
	run := func(dir string, set map[string]string, unset ...string) *tfRun {
		return &tfRun{o: o, bin: bin, dir: filepath.Join(work, dir), env: env(set, append(unset, envVar("API_KEY"))...)}
	}
	r := run("fake", merge(common, fakeEnv, map[string]string{envVar("REGION"): fakeRegion, envVar("PROJECT"): fakeProject, "TF_VAR_cluster_type": fakeClusterType}))
	if err = lifecycle(ctx, r, repo, fakeRegion, fakeProject); err != nil {
		return err
	}
	if err = walkthroughs(ctx, run("fake-walkthrough", merge(common, fakeEnv), envVar("REGION"), envVar("PROJECT")), repo, kindFake, nil); err != nil {
		return err
	}
	drift := passed(o, filepath.Join(work, "fake"), "the lifecycle against the fake")
	drift = passed(o, filepath.Join(work, "fake-walkthrough"), "the walkthroughs against the fake") && drift

	o.step("Fake drift: the lifecycle against the real API")
	recorder, err := start(t.drift, filepath.Join(work, "real.ndjson.log"), "record", "-upstream", s.endpoint, "-out", filepath.Join(work, "real.ndjson"))
	if err != nil {
		return err
	}
	defer recorder.stop()
	pace, err := seconds("REAL_API_MINT_PACE", 7)
	if err != nil {
		return err
	}
	c, err := client(s.endpoint, k0rdent.NewServiceAccountCredential(s.orgID, s.orgSecret, nil))
	if err != nil {
		return err
	}
	inventory := &destroyInventory{client: c, seedProject: s.project, otherProject: os.Getenv("REAL_API_OTHER_PROJECT")}
	r = run("real", merge(common, map[string]string{envVar("ENDPOINT"): recorder.url, "TF_VAR_cluster_type": clusterType}))
	r.pace = pace
	r.inventory = inventory
	if err = lifecycle(ctx, r, repo, s.region, s.project); err != nil {
		return err
	}
	// The walkthroughs as a reader with an organization's account runs
	// them: the endpoint and the credential only.
	r = run("real-walkthrough", merge(common, map[string]string{envVar("ENDPOINT"): recorder.url, envVar("CLIENT_ID"): s.orgID, envVar("CLIENT_SECRET"): s.orgSecret}),
		envVar("REGION"), envVar("PROJECT"))
	r.pace = pace
	r.inventory = inventory
	if err = walkthroughs(ctx, r, repo, kindReal, nil); err != nil {
		return err
	}
	drift = passed(o, filepath.Join(work, "real"), "the lifecycle against the real API") && drift
	drift = passed(o, filepath.Join(work, "real-walkthrough"), "the walkthroughs against the real API") && drift

	o.step("Fake drift: compare")
	// -landscape kind: this run's real recording is the kind stack's, so an
	// accepted line for the hardware landscape is neither matched nor stale.
	compared, ok := compare(ctx, t.drift, repo, work, "kind", false)
	if ok {
		o.good("%s", firstLine(compared, " operations compared, "))
		// An operation only one side made isn't compared, so it's listed.
		if i := strings.Index(compared, "recorded on the "); i >= 0 {
			o.say("%s", strings.TrimRight(compared[i:], "\n"))
		}
	} else {
		drift = false
		o.say("%s", compared)
		o.warn("fix the fake to answer as the real API does, or add a line with the reason to ci/fake-drift-accepted.json")
	}

	o.step("make live against the stack")
	// make live mints a token per command, and the fake drift legs just used
	// some of the minute's.
	pause, err := seconds("REAL_API_MINT_PAUSE", 60)
	if err != nil {
		return err
	}
	if err = sleep(ctx, pause); err != nil {
		return stoppedBy(ctx)
	}
	if os.Getenv("TF_VAR_cluster_type_id") == "" {
		_ = os.Setenv("TF_VAR_cluster_type_id", clusterType)
	}
	_ = os.Setenv("LIVE_CONFIRM", host(s.endpoint))
	live := liveRun(ctx, o, repo) == nil
	// A skipped step proves nothing, so the record needs every step run.
	if raw := []byte(readText(filepath.Join(repo, ".live", "results.txt"))); bytes.Contains(raw, []byte("\nSKIP")) {
		live = false
		o.warn("make live skipped a step")
	}
	if !drift || !live {
		status := map[bool]string{true: "PASS", false: "FAIL"}
		return fail("fake drift %s, live %s. %s is unchanged, so CI still asks for a run", status[drift], status[live], recordFile)
	}
	if err := WriteRecord(repo, api, cliVersion(bin), landscapeGaps, inventory.steps); err != nil {
		return err
	}
	o.good("wrote %s. Commit it with the change.", recordFile)
	_ = os.RemoveAll(work)
	return nil
}

// compare runs fakedrift compare on the run's two recordings, judging the
// named landscape's, and returns what it printed and whether it passed.
// partial lists an accepted line the run didn't see instead of failing on it.
func compare(ctx context.Context, drift, repo, work, landscape string, partial bool) (string, bool) {
	args := []string{"compare", "-landscape", landscape, "-spec", filepath.Join(repo, "internal", "k0rdent", "spec", "openapi.yaml"),
		"-fake", filepath.Join(work, "fake.ndjson"), "-real", filepath.Join(work, "real.ndjson"), "-accepted", filepath.Join(repo, "ci", "fake-drift-accepted.json")}
	if partial {
		args = append([]string{"compare", "-partial"}, args[1:]...)
	}
	out, err := exec.CommandContext(ctx, drift, args...).CombinedOutput() //nolint:gosec // the tool this run built
	if werr := os.WriteFile(filepath.Join(work, "compare.txt"), out, 0o600); werr != nil {
		out = fmt.Appendf(out, "\ncould not keep this in compare.txt: %v", werr)
	}
	return string(out), err == nil
}

// firstLine is the first line of s that holds sub.
func firstLine(s, sub string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			return l
		}
	}
	return ""
}

// jsonState is the part of `terraform show -json` the runs read.
type jsonState struct {
	Values struct {
		RootModule jsonModule `json:"root_module"`
	} `json:"values"`
}

type jsonModule struct {
	Resources []struct {
		Address, Mode, Type string
		Values              map[string]any
	}
	ChildModules []jsonModule `json:"child_modules"`
}

// showState reads dir's state through the CLI.
func showState(r *tfRun, dir string) (jsonState, error) {
	var s jsonState
	out, err := r.output(dir, "show", "-json")
	if err == nil {
		err = json.Unmarshal(out, &s)
	}
	return s, err
}
