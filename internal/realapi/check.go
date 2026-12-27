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
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

const (
	fakeRegion      = "us-texas-1"
	fakeProject     = "demo"
	fakeClusterType = "gpu-training"
)

type server struct {
	cmd *exec.Cmd
	url string
}

type fakeServerConfig struct {
	secrets, reservedTypes       string
	kindCatalog, emptyShareTypes bool
}

func (c fakeServerConfig) args() []string {
	args := []string{"-secrets-file", c.secrets}
	if c.kindCatalog {
		args = append(args, "-kind-storage-exports", "-kind-catalog", "-reserved-cluster-types", c.reservedTypes)
	}
	if c.emptyShareTypes {
		args = append(args, "-empty-share-types")
	}
	return args
}

func startFake(ctx context.Context, bin builtTool, log string, config fakeServerConfig) (*server, error) {
	if err := execpath.CheckBuilt(bin.path); err != nil {
		return nil, err
	}
	// #nosec G204 -- The harness builds the fake API in its run directory and CheckBuilt checks the absolute path and mode. fakeServerConfig supplies fixed flags with separate secrets path and catalog values.
	cmd := exec.CommandContext(context.Background(), bin.path, config.args()...)
	return superviseServer(ctx, log, cmd)
}

func startRecorder(ctx context.Context, bin builtTool, log, upstream, capture string) (*server, error) {
	if err := execpath.CheckBuilt(bin.path); err != nil {
		return nil, err
	}
	// #nosec G204 -- The harness builds the drift recorder and CheckBuilt checks the absolute path and mode. The upstream URL and capture path are values of fixed record flags.
	cmd := exec.CommandContext(context.Background(), bin.path, "record", "-upstream", upstream, "-out", capture)
	return superviseServer(ctx, log, cmd)
}

func superviseServer(ctx context.Context, log string, cmd *exec.Cmd) (*server, error) {
	bin := cmd.Path
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	f, err := openRunFile(filepath.Dir(log), filepath.Base(log), os.O_CREATE|os.O_TRUNC|os.O_WRONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	cmd.Stderr = f
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	type firstLine struct {
		text string
		err  error
	}
	first := make(chan firstLine, 1)
	reader := bufio.NewReader(stdout)
	go func() {
		line, err := reader.ReadString('\n')
		first <- firstLine{text: line, err: err}
	}()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case line := <-first:
		if line.err != nil {
			stopProcess(cmd)
			return nil, fail("%s did not start: %s", filepath.Base(bin), readText(log))
		}
		announcement := strings.TrimSpace(line.text)
		u, err := url.Parse(announcement)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			stopProcess(cmd)
			return nil, fail("%s did not announce an absolute HTTP or HTTPS URL with a host", filepath.Base(bin))
		}
		go drain(reader)
		return &server{cmd: cmd, url: announcement}, nil
	case <-ctx.Done():
		stopProcess(cmd)
		return nil, fail("%s did not start: %w", filepath.Base(bin), ctx.Err())
	case <-timer.C:
		stopProcess(cmd)
		return nil, fail("%s did not start within 10 seconds: %s", filepath.Base(bin), readText(log))
	}
}

func (s *server) stop() {
	if s != nil {
		stopProcess(s.cmd)
	}
}

func stopProcess(cmd *exec.Cmd) {
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		fmt.Fprintln(os.Stderr, "could not stop", filepath.Base(cmd.Path)+":", err)
	}
	if err := cmd.Wait(); err == nil {
		return
	}
}

// Without the drain a server blocks on a full pipe and stops serving.
func drain(r io.Reader) {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return
	}
}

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

type tools struct {
	rc          string
	fake, drift builtTool
}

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

func sshKey(dir, comment string) (string, error) {
	key := filepath.Join(dir, "id_ed25519")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", comment, "-f", key).CombinedOutput(); err != nil { //nolint:gosec // a path under the run's own directory
		return "", fail("could not make an SSH key: %v: %s", err, out)
	}
	return key + ".pub", nil
}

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
			if _, err := r.output(r.dir, s.args...); err != nil {
				r.o.warn("%s: %v", strings.Join(s.args, " "), err)
			}
		} else if r.step(ctx, s.name, r.dir, s.args...) == errStopped {
			return errStopped
		}
	}
	return r.destroyAndCheck(ctx, "destroy", r.dir, region, project, "")
}

const kindSubnetType = "kind-ct-subnets"

const peeringFixture = "ci/real-api/peering"
const peeringDestroyStep = "peering-destroy"

func (r *tfRun) peering(ctx context.Context, repo, region, project, clusterType string, enabled bool) error {
	if !enabled {
		return nil
	}
	dir := filepath.Join(r.dir, "peering")
	if err := os.CopyFS(dir, os.DirFS(filepath.Join(repo, peeringFixture))); err != nil {
		return err
	}
	vars := "-var=cluster_type=" + clusterType
	target := "-var=enable_peering=true"
	steps := []struct {
		name string
		args []string
	}{
		{"peering-owners", []string{"apply", flagAutoApprove, flagNoInput, vars}},
		{"peering-apply", []string{"apply", flagAutoApprove, flagNoInput, vars, target}},
		{"peering-replan", []string{"plan", flagDetailedExitcode, flagNoInput, vars, target}},
	}
	var result error
	for _, step := range steps {
		result = r.step(ctx, step.name, dir, step.args...)
		if result != nil {
			break
		}
	}
	if result == nil {
		result = r.peeringRefresh(ctx, dir, vars, target)
	}
	if errors.Is(result, errStopped) {
		return result
	}
	return errors.Join(result, r.destroyAndCheck(ctx, peeringDestroyStep, dir, region, project, "", vars, target))
}

func (r *tfRun) peeringRefresh(ctx context.Context, dir string, vars ...string) error {
	const file = "refresh.tfplan"
	args := append([]string{"plan", "-refresh-only", flagNoInput, "-out=" + file}, vars...)
	if err := r.step(ctx, "peering-refresh", dir, args...); err != nil {
		return err
	}
	raw, err := r.output(dir, "show", "-json", file)
	if err != nil {
		return err
	}
	return checkPeeringRefresh(raw)
}

func checkPeeringRefresh(raw []byte) error {
	var plan tfjson.Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return fmt.Errorf("decode the peering refresh plan: %w", err)
	}
	if len(plan.ResourceDrift)+len(plan.OutputChanges)+len(plan.DeferredChanges) != 0 {
		return fail("peering refresh reported drift, output changes or deferred actions")
	}
	for _, change := range plan.ResourceChanges {
		if change.Change == nil || !change.Change.Actions.NoOp() {
			return fail("peering refresh planned a change to %s", change.Address)
		}
	}
	return nil
}

type side string

const (
	kindFake side = "fake"
	kindReal side = "real"
	hwFake   side = "hw-fake"
	hwReal   side = "hw-real"
)

const fullEverything = "full-everything"

func walkthroughs(ctx context.Context, r *tfRun, repo string, sd side, hw *hwRun) error {
	job := walkthroughRun{runner: r, examples: filepath.Join(repo, "examples", "walkthrough"), mode: sd, hw: hw}
	ready, err := job.prepare(ctx)
	if !ready {
		return err
	}
	dirs, err := walkthrough.Dirs(job.examples)
	if err != nil {
		return err
	}
	for _, name := range dirs[1:] {
		if job.hardware() && name != fullEverything {
			continue
		}
		if err := job.run(ctx, name); err != nil {
			return err
		}
	}
	if job.keep {
		return nil
	}
	return r.destroyAndCheck(ctx, "look-destroy", job.look, job.pick.Region, job.pick.Project, "")
}

type walkthroughRun struct {
	runner   *tfRun
	examples string
	mode     side
	hw       *hwRun
	pick     walkthrough.Picks
	look     string
	key      string
	prefix   string
	keep     bool
}

func (w *walkthroughRun) prepare(ctx context.Context) (bool, error) {
	r := w.runner
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return false, err
	}
	w.look = filepath.Join(r.dir, "look")
	if err := os.CopyFS(w.look, os.DirFS(filepath.Join(w.examples, "look"))); err != nil {
		return false, err
	}
	if err := r.step(ctx, "look", w.look, "apply", flagAutoApprove, flagNoInput); err != nil {
		return false, stopped(err)
	}
	out, err := r.output(w.look, "output", "-json")
	pick, pickErr := walkthrough.Pick(out)
	if outputErr := cmp.Or(err, pickErr); outputErr != nil {
		r.failStep("look-output", outputErr)
		return false, nil
	}
	w.pick = pick
	if w.mode == hwReal {
		w.pick.Region, w.pick.Project = w.hw.region, w.hw.project
		w.pick.ClusterType, w.pick.Filtered = w.hw.clusterType, w.hw.clusterType
		w.pick.Organization = cmp.Or(os.Getenv("REAL_API_ORGANIZATION"), pick.Organization)
	}
	w.key, err = sshKey(r.dir, "walkthrough@ci")
	if err != nil {
		return false, err
	}
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	r.env = append(slices.Clip(r.env), "TF_VAR_webhook_secret="+hex.EncodeToString(secret))
	w.keep = w.mode == hwReal && os.Getenv("REAL_API_KEEP") == "1"
	w.prefix = "rapi"
	if w.hw != nil {
		w.prefix = w.hw.id
	}
	return true, nil
}

func (w walkthroughRun) hardware() bool {
	return w.mode == hwFake || w.mode == hwReal
}

func (w walkthroughRun) run(ctx context.Context, name string) error {
	r := w.runner
	dir := filepath.Join(r.dir, name)
	if err := os.CopyFS(dir, os.DirFS(filepath.Join(w.examples, strings.TrimSuffix(name, "-everything")))); err != nil {
		return err
	}
	f := walkthrough.Reader(name, w.prefix, w.key, w.pick)
	if w.hardware() {
		w.hw.switches(&f, w.mode)
	} else if err := kindGaps(&f, dir, name, w.mode); err != nil {
		r.failStep(name+"-gaps", err)
		return nil
	}
	if err := f.Fill(name, dir); err != nil {
		r.failStep(name+"-tfvars", err)
		return nil
	}
	err := r.applyAndReplan(ctx, name, dir)
	if errors.Is(err, errStopped) {
		return err
	}
	if w.hw != nil && !w.hw.on("cluster") && w.hw.on("instance_group") {
		err = errors.Join(err, r.growAndReplan(ctx, name, dir, w.hw))
	}
	if errors.Is(err, errStopped) || ctx.Err() != nil {
		return errStopped
	}
	if w.keep {
		return err
	}
	return errors.Join(err, r.destroyWalkthrough(ctx, name, dir, w.pick, w.prefix))
}

func (r *tfRun) failStep(step string, err error) {
	appendLine(filepath.Join(r.dir, "steps"), step+" 1")
	appendLine(filepath.Join(r.dir, step+".log"), err.Error())
	r.result("FAIL", filepath.Base(r.dir)+"/"+step, err.Error())
}

func (r *tfRun) applyAndReplan(ctx context.Context, step, dir string) error {
	if err := r.step(ctx, step+"-apply", dir, "apply", flagAutoApprove, flagNoInput); err != nil {
		return err
	}
	return r.step(ctx, step+"-replan", dir, "plan", flagDetailedExitcode, flagNoInput)
}

func (r *tfRun) growAndReplan(ctx context.Context, step, dir string, hw *hwRun) error {
	if err := hw.grow(r, dir); err != nil {
		r.failStep(step+"-grow", fail("could not read the instance group's worker pool from %s: %v", dir, err))
		return err
	}
	return r.applyAndReplan(ctx, step+"-grow", dir)
}

func stopped(err error) error {
	if err == errStopped {
		return err
	}
	return nil
}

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
		if slices.Contains(named, gapNoHosts) {
			f.Build["instance_group"], f.Build["vpc_peering"] = false, false
		}
	}
	return nil
}

func failedStepLines(raw string) []string {
	var bad []string
	for _, l := range strings.Split(strings.TrimSpace(raw), "\n") {
		if name, code, _ := strings.Cut(l, " "); code != "0" && name != "" {
			bad = append(bad, fmt.Sprintf("%s (exit %s)", name, code))
		}
	}
	return bad
}

func passed(o *output, dir, label string) bool {
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "steps")))
	if err != nil {
		o.warn("%s: could not read the step journal: %v", label, err)
		o.warn("logs in %s", dir)
		return false
	}
	steps := strings.TrimSpace(string(raw))
	if steps == "" {
		o.warn("%s: the step journal contains no steps", label)
		o.warn("logs in %s", dir)
		return false
	}
	if bad := failedStepLines(steps); len(bad) > 0 {
		o.warn("%s: %s", label, strings.Join(bad, " "))
		o.warn("logs in %s", dir)
		return false
	}
	o.good("%s: %d steps passed", label, strings.Count(steps, "\n")+1)
	return true
}

func readCheckInputs() ([]string, bool, string, error) {
	for _, v := range []string{"CLIENT_ID", "CLIENT_SECRET"} {
		if getenv(v) == "" {
			return nil, false, "", fail("%s is not set. TESTING.md lists what make real-api-check needs", envVar(v))
		}
	}
	landscapeGaps := strings.Fields(os.Getenv("REAL_API_WALKTHROUGH_GAPS"))
	for _, g := range landscapeGaps {
		if !slices.Contains(gaps, g) {
			return nil, false, "", fail("REAL_API_WALKTHROUGH_GAPS names %s. The gaps are: %s", g, strings.Join(gaps, " "))
		}
	}
	zeroHostPeering := slices.Contains(landscapeGaps, gapNoHosts)
	clusterType := os.Getenv("REAL_API_CLUSTER_TYPE")
	if clusterType == "" {
		return nil, false, "", fail("REAL_API_CLUSTER_TYPE is not set. It is a cluster type id in %s with a worker pool", envVar("REGION"))
	}
	return landscapeGaps, zeroHostPeering, clusterType, nil
}

func checkRun(ctx context.Context, o *output, repo string) error {
	s, err := readStackEnv("TESTING.md lists what make real-api-check needs.")
	if err != nil {
		return err
	}
	landscapeGaps, zeroHostPeering, clusterType, err := readCheckInputs()
	if err != nil {
		return err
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
	fake, err := startFake(ctx, t.fake, filepath.Join(work, "fake.log"), fakeServerConfig{kindCatalog: true, reservedTypes: os.Getenv("REAL_API_FAKE_RESERVED_CLUSTER_TYPES"), secrets: filepath.Join(work, "fake-secrets.env")})
	if err != nil {
		return err
	}
	defer fake.stop()
	secrets, err := fakeSecrets(filepath.Join(work, "fake-secrets.env"))
	if err != nil {
		return err
	}
	rec, err := startRecorder(ctx, t.drift, filepath.Join(work, "fake.ndjson.log"), fake.url, filepath.Join(work, "fake.ndjson"))
	if err != nil {
		return err
	}
	defer rec.stop()
	fakeEnv := map[string]string{envVar("ENDPOINT"): rec.url, envVar("CLIENT_ID"): secrets["FAKE_CLIENT_ID"], envVar("CLIENT_SECRET"): secrets["FAKE_CLIENT_SECRET"]}

	runner := kindRunner{output: o, bin: bin, repo: repo, work: work, common: common, zeroHostPeering: zeroHostPeering}
	fakePassed, err := runner.run(ctx, kindLeg{
		side: kindFake, label: "the fake", scope: map[string]string{envVar("REGION"): fakeRegion, envVar("PROJECT"): fakeProject},
		baseEnv: fakeEnv, region: fakeRegion, project: fakeProject, clusterType: fakeClusterType, peeringType: fakeClusterType,
	})
	if err != nil {
		return err
	}

	o.step("Fake drift: the lifecycle against the real API")
	recorder, err := startRecorder(ctx, t.drift, filepath.Join(work, "real.ndjson.log"), s.endpoint, filepath.Join(work, "real.ndjson"))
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
	inventory := &destroyInventory{client: c, seedProject: s.project, otherProject: os.Getenv("REAL_API_OTHER_PROJECT"),
		managedResources: make(map[string]struct{})}

	realPassed, err := runner.run(ctx, kindLeg{
		side: kindReal, label: "the real API", region: s.region, project: s.project,
		clusterType: clusterType, peeringType: kindSubnetType, pace: pace, inventory: inventory,
		baseEnv:                map[string]string{envVar("ENDPOINT"): recorder.url},
		walkthroughCredentials: map[string]string{envVar("CLIENT_ID"): s.orgID, envVar("CLIENT_SECRET"): s.orgSecret},
	})
	if err != nil {
		return err
	}
	drift := fakePassed && realPassed

	o.step("Fake drift: compare")
	compared, ok := compare(ctx, t.drift, repo, work, "kind", false)
	if ok {
		o.good("%s", firstLine(compared, " operations compared, "))
		if i := strings.Index(compared, "recorded on the "); i >= 0 {
			o.say("%s", strings.TrimRight(compared[i:], "\n"))
		}
	} else {
		drift = false
		o.say("%s", compared)
		o.warn("fix the fake to answer as the real API does, or add a line with the reason to ci/fake-drift-accepted.json")
	}

	o.step("make live against the stack")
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
	if raw := []byte(readText(filepath.Join(repo, ".live", "results.txt"))); bytes.Contains(raw, []byte("\nSKIP")) {
		live = false
		o.warn("make live skipped a step")
	}
	if !drift || !live {
		status := map[bool]string{true: "PASS", false: "FAIL"}
		return fail("fake drift %s, live %s. %s is unchanged, so CI still asks for a run", status[drift], status[live], recordFile)
	}
	observed := slices.Sorted(maps.Keys(inventory.managedResources))
	if err := WriteRecord(repo, api, cliVersion(bin), landscapeGaps, inventory.steps, observed); err != nil {
		return err
	}
	o.good("wrote %s. Commit it with the change.", recordFile)
	_ = os.RemoveAll(work)
	return nil
}

type kindRunner struct {
	output          *output
	bin, repo, work string
	common          map[string]string
	zeroHostPeering bool
}

type kindLeg struct {
	side                                             side
	label, region, project, clusterType, peeringType string
	baseEnv, scope, walkthroughCredentials           map[string]string
	pace                                             time.Duration
	inventory                                        *destroyInventory
}

func (r kindRunner) run(ctx context.Context, leg kindLeg) (bool, error) {
	name := string(leg.side)
	life := r.terraform(name, leg, []map[string]string{leg.scope, {"TF_VAR_cluster_type": leg.clusterType}})
	if err := lifecycle(ctx, life, r.repo, leg.region, leg.project); err != nil {
		return false, err
	}
	if err := life.peering(ctx, r.repo, leg.region, leg.project, leg.peeringType, r.zeroHostPeering); err != nil {
		return false, err
	}
	walk := r.terraform(name+"-walkthrough", leg, []map[string]string{leg.walkthroughCredentials}, envVar("REGION"), envVar("PROJECT"))
	if err := walkthroughs(ctx, walk, r.repo, leg.side, nil); err != nil {
		return false, err
	}
	lifePassed := passed(r.output, life.dir, "the lifecycle against "+leg.label)
	walkPassed := passed(r.output, walk.dir, "the walkthroughs against "+leg.label)
	return lifePassed && walkPassed, nil
}

func (r kindRunner) terraform(name string, leg kindLeg, overrides []map[string]string, unset ...string) *tfRun {
	values := maps.Clone(r.common)
	maps.Copy(values, leg.baseEnv)
	for _, override := range overrides {
		maps.Copy(values, override)
	}
	return &tfRun{o: r.output, bin: r.bin, dir: filepath.Join(r.work, name),
		env: env(values, append(unset, envVar("API_KEY"))...), pace: leg.pace, inventory: leg.inventory}
}

func compare(ctx context.Context, drift builtTool, repo, work, landscape string, partial bool) (string, bool) {
	args := []string{"compare", "-landscape", landscape, "-spec", filepath.Join(repo, "internal", "k0rdent", "spec", "openapi.yaml"),
		"-fake", filepath.Join(work, "fake.ndjson"), "-real", filepath.Join(work, "real.ndjson"), "-accepted", filepath.Join(repo, "ci", "fake-drift-accepted.json")}
	if partial {
		args = append([]string{"compare", "-partial"}, args[1:]...)
	}
	if err := execpath.CheckBuilt(drift.path); err != nil {
		return saveCompareOutput(work, nil, err)
	}
	// #nosec G204 -- The harness builds the drift tool and CheckBuilt checks its absolute path and mode. Compare uses fixed flags with landscape and paths in value positions.
	cmd := exec.CommandContext(ctx, drift.path, args...)
	out, err := cmd.CombinedOutput()
	return saveCompareOutput(work, out, err)
}

func saveCompareOutput(work string, out []byte, err error) (string, bool) {
	if werr := os.WriteFile(filepath.Join(work, "compare.txt"), out, 0o600); werr != nil {
		return fmt.Sprintf("%s\ncould not save compare.txt: %v", out, werr), false
	}
	return string(out), err == nil
}

func firstLine(s, sub string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			return l
		}
	}
	return ""
}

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

func showState(r *tfRun, dir string) (jsonState, error) {
	var s jsonState
	out, err := r.output(dir, "show", "-json")
	if err == nil {
		err = json.Unmarshal(out, &s)
	}
	return s, err
}
