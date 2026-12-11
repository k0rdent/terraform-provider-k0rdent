package realapi

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

func TestGrowRefusesUnsafePoolID(t *testing.T) {
	dir := t.TempDir()
	pool := "worker}\ninjected = true"
	state := `{"values":{"root_module":{"resources":[{"mode":"managed","type":"k0rdent_instance_group","values":{"node_pool":{` +
		strconv.Quote(pool) + `:{"size":1}}}}]}}}`
	tf := stub(t, dir, "tf", "cat <<'EOF'\n"+state+"\nEOF")
	err := (&hwRun{}).grow(&tfRun{bin: tf}, dir)
	if err == nil {
		t.Fatal("grow accepted a pool ID that can inject tfvars")
	}
	t.Logf("grow error: %v", err)
	if _, err := os.Stat(filepath.Join(dir, "terraform.tfvars")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("grow wrote tfvars for an unsafe pool ID: %v", err)
	}
}

// TestHardwareAgainstAStandIn runs hardware mode against the fake standing in
// for a landscape, five runs at once, each in its own copy of the tree
// against its own stand-in, so nothing here needs hardware:
//
//   - a run that passes writes ci/real-api/hardware-record.json, naming the
//     resources it created, and prints a line while Terraform waits.
//   - a run with REAL_API_BUILD_OFF="cluster vpc_peering file_store" runs the
//     instance group alone, grows it by one, and merges what it covers into a
//     record an earlier run on the same code wrote.
//   - a run killed while it creates stops Terraform, destroys what it made,
//     and leaves results.txt saying so.
//   - a run stopped with ctrl-C does the same, with one interrupt to
//     Terraform, and says what's left.
//   - a run whose landscape goes away while it creates lists what it left,
//     with each id and the command that removes it.
//
// The provider polls every 5s, so a create in the run that passes outlasts
// the 10s Terraform waits before it says "Still creating", and a kill has a
// poll to land in. The run whose landscape goes away polls every second.
func TestHardwareAgainstAStandIn(t *testing.T) {
	if os.Getenv("REAL_API_HARDWARE_TEST") != "1" {
		t.Skip("make real-api-check-hardware-test sets REAL_API_HARDWARE_TEST=1")
	}
	work := t.TempDir()
	tree := copyTree(t, filepath.Join(work, "tree"))
	// The provider and fakedrift are compiled once here, so each run's own
	// builds compile only this module's packages.
	for _, args := range [][]string{{"-o", filepath.Join(work, "fakeapi"), "./internal/tools/fakeapi"},
		{"-o", filepath.Join(work, "realapi"), "./internal/tools/realapi"}, {".", "./internal/tools/fakedrift"}} {
		cmd := exec.Command("go", append([]string{"build"}, args...)...) //nolint:gosec // this tree's own tools
		cmd.Dir = tree
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build %s: %v: %s", strings.Join(args, " "), err, b)
		}
	}
	s := func(name, latency, poll string) *scenario {
		return &scenario{t: t, work: work, tree: tree, name: name, latency: latency, poll: poll}
	}
	t.Run("passes", func(t *testing.T) {
		t.Parallel()
		checkPassingHardwareRun(t, s("pass", "50ms", "5s"))
	})
	t.Run("group-only", func(t *testing.T) {
		t.Parallel()
		checkGroupOnlyHardwareRun(t, s("group-only", "50ms", "1s"))
	})
	t.Run("killed", func(t *testing.T) {
		t.Parallel()
		checkTerminatedHardwareRun(t, s("kill", "400ms", "5s"))
	})
	t.Run("ctrl-c", func(t *testing.T) {
		t.Parallel()
		checkInterruptedHardwareRun(t, s("ctrl-c", "400ms", "5s"))
	})
	t.Run("gone", func(t *testing.T) {
		t.Parallel()
		checkHardwareRunAfterLandscapeLoss(t, s("gone", "400ms", "1s"))
	})
}

func checkPassingHardwareRun(t *testing.T, sc *scenario) {
	t.Helper()
	sc.start(t)
	if code := sc.wait(); code != 0 {
		t.Fatalf("a run against the stand-in exited %d:\n%s", code, sc.output())
	}
	sc.passed("preflight", "build", "real/look", "real/full-everything-apply", "real/full-everything-replan",
		"real/full-everything-destroy", "real/look-destroy", "fake drift", "record")
	sc.says(`real/full-everything-apply: [0-9]+[sm] so far, still creating k0rdent_`, "nothing left on "+sc.host+" from this run")
	sc.leftNothing()
	var r HardwareRecord
	if err := readJSON(sc.record, &r); err != nil {
		t.Fatalf("a run that passed wrote no record: %v", err)
	}
	want := []string{"k0rdent_file_store", "k0rdent_instance_group", "k0rdent_kubernetes_cluster", "k0rdent_subnet", "k0rdent_vpc_peering"}
	raw := []byte(readText(sc.record))
	switch {
	case !containsAll(r.Covered, want):
		t.Errorf("covered %q, want at least %q", r.Covered, want)
	case r.Landscape != "stand-in" || r.APIVersion != "v1.3.0-rc.5" || r.APIVersionSource != "stated by the runner":
		t.Errorf("landscape or API version wrong: %+v", r)
	case r.Build["webhook"] != "off, kind covers it" || r.Build["file_store"] != "on":
		t.Errorf("build switches wrong: %v", r.Build)
	case bytes.Contains(raw, []byte("127.0.0.1")):
		t.Error("the record names the host")
	}
	sc.unlocked()
}

func checkGroupOnlyHardwareRun(t *testing.T, sc *scenario) {
	t.Helper()
	sc.prepare(t)
	code, err := TreeHash("code", sc.repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(sc.record, HardwareRecord{Landscape: "stand-in", APIVersion: "v1.3.0-rc.5", APIVersionSource: "stated by the runner",
		Code: code, Covered: []string{"k0rdent_kubernetes_cluster"}, Ran: "2026-11-01T00:00:00Z",
		Runs: []HardwareRun{{ID: "rapi-hw-earlier", Ran: "2026-11-01T00:00:00Z", Covered: []string{"k0rdent_kubernetes_cluster"}}}}); err != nil {
		t.Fatal(err)
	}
	// file_store stays off: growing a group re-grants a file store to
	// the new host asynchronously, so the grow replan isn't empty yet.
	sc.off = "cluster vpc_peering file_store"
	sc.run(t)
	sc.waitFor(sc.out, "real/full-everything-apply passed")
	sc.namesWhatItIs()
	if code := sc.wait(); code != 0 {
		t.Fatalf("a run of the group alone exited %d:\n%s", code, sc.output())
	}
	sc.passed("preflight", "build", "real/look", "real/full-everything-apply", "real/full-everything-replan", "real/full-everything-grow-apply",
		"real/full-everything-grow-replan", "real/full-everything-destroy", "real/look-destroy", "fake drift", "record")
	sc.says("this run creates: k0rdent_instance_group k0rdent_network k0rdent_security_group k0rdent_subnet k0rdent_vpc_security_groups",
		"no cluster: the instance group runs alone, and grows by one host before the destroy", "nothing left on "+sc.host+" from this run")
	checkGroupOnlyApplies(t, sc)
	sc.leftNothing()
	var r HardwareRecord
	if err := readJSON(sc.record, &r); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, run := range r.Runs {
		ids = append(ids, run.ID)
	}
	switch {
	case !containsAll(r.Covered, []string{"k0rdent_kubernetes_cluster", "k0rdent_instance_group", "k0rdent_subnet"}):
		t.Errorf("the merged record covers %q", r.Covered)
	case r.Build["cluster"] != "off for this run" || r.Build["instance_group"] != "on":
		t.Errorf("build switches wrong: %v", r.Build)
	case r.Runs[len(r.Runs)-1].Build["cluster"] != "off for this run":
		t.Errorf("the run entry has no build switches: %+v", r.Runs[len(r.Runs)-1])
	case !slices.Equal(ids, []string{"rapi-hw-earlier", filepath.Base(sc.runDir())}):
		t.Errorf("runs %q, want the earlier run and this one", ids)
	}
	sc.unlocked()
}

func checkGroupOnlyApplies(t *testing.T, sc *scenario) {
	t.Helper()
	for _, side := range []string{"fake", "real"} {
		apply, grow := sc.read(side, "full-everything-apply.log"), sc.read(side, "full-everything-grow-apply.log")
		if !strings.Contains(apply, "k0rdent_instance_group.this[0]: Creation complete") || strings.Contains(apply, "k0rdent_kubernetes_cluster.this[0]: Creation complete") {
			t.Errorf("the %s side didn't create the group alone:\n%s", side, apply)
		}
		if !strings.Contains(grow, "k0rdent_instance_group.this[0]: Modifications complete") {
			t.Errorf("the grow apply did not scale the group on the %s side:\n%s", side, grow)
		}
	}
}

func checkTerminatedHardwareRun(t *testing.T, sc *scenario) {
	t.Helper()
	sc.start(t)
	sc.midCreate()
	if err := sc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := sc.wait(); code != 143 {
		t.Fatalf("a killed run exited %d, want 143:\n%s", code, sc.output())
	}
	sc.has(filepath.Join(sc.runDir(), "results.txt"), "STOP  real/full-everything-apply")
	sc.has(filepath.Join(sc.runDir(), "real", "full-everything-apply.log"), "Interrupt received")
	sc.cleanedUp()
	sc.saysWhatIsLeft()
	if _, err := os.Stat(sc.record); err == nil {
		t.Error("a killed run wrote a record")
	}
	sc.unlocked()
}

func checkInterruptedHardwareRun(t *testing.T, sc *scenario) {
	t.Helper()
	// A terminal's ctrl-C signals the whole foreground process group.
	// The run gets a group of its own here, as a terminal would give it,
	// and the interrupt goes to all of it. Two interrupts make Terraform
	// exit at once, which can lose the state of what it's creating.
	sc.start(t)
	sc.midCreate()
	if err := syscall.Kill(-sc.cmd.Process.Pid, syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if code := sc.wait(); code != 130 {
		t.Fatalf("a run stopped with ctrl-C exited %d, want 130:\n%s", code, sc.output())
	}
	apply := sc.read("real", "full-everything-apply.log")
	if strings.Contains(apply, "Two interrupts received") {
		t.Errorf("ctrl-C reached Terraform twice:\n%s", apply)
	}
	sc.has(filepath.Join(sc.runDir(), "real", "full-everything-apply.log"), "Interrupt received")
	sc.cleanedUp()
	sc.saysWhatIsLeft()
	sc.unlocked()
}

func checkHardwareRunAfterLandscapeLoss(t *testing.T, sc *scenario) {
	t.Helper()
	sc.start(t)
	sc.midCreate()
	sc.stopLand()
	if code := sc.wait(); code == 0 {
		t.Fatalf("a run whose landscape went away passed:\n%s", sc.output())
	}
	dir := filepath.Join(sc.runDir(), "real", "full-everything")
	sc.says("real/full-everything still holds, on "+sc.host+":", "could not read "+sc.host+" to check what's left there, outside state",
		"cd "+dir+" && TF_CLI_CONFIG_FILE="+filepath.Join(sc.runDir(), "terraform.rc")+" .* destroy")
	cmd := exec.Command(os.Getenv("TF_BIN"), "state", "list") //nolint:gosec // the CLI under test
	cmd.Dir = dir
	held, err := cmd.Output()
	if err != nil {
		t.Fatalf("state list: %v", err)
	}
	var n int
	for _, a := range strings.Fields(string(held)) {
		if strings.HasPrefix(a, "data.") {
			continue
		}
		n++
		if !strings.Contains(sc.output(), "       "+a+"  id ") {
			t.Errorf("state holds %s, and the summary doesn't say so", a)
		}
	}
	if n == 0 {
		t.Error("the run's state holds nothing, so the summary has nothing to list")
	}
	// The apply fails once the landscape is gone, and the destroy after
	// it fails too: as the run's own step, or in the cleanup when the run
	// ends first.
	sc.has(filepath.Join(sc.runDir(), "results.txt"), `FAIL  (cleanup real/full-everything|real/full-everything-destroy)`)
	sc.unlocked()
}

// scenario is one hardware run against a stand-in of its own.
type scenario struct {
	t                                     *testing.T
	work, tree, name, latency, poll       string
	dir, repo, record, out, landURL, host string
	off                                   string
	secrets                               map[string]string
	cmd, land                             *exec.Cmd
	done                                  chan int
}

func (sc *scenario) prepare(t *testing.T) {
	sc.t = t
	sc.dir = filepath.Join(sc.work, sc.name)
	sc.repo = filepath.Join(sc.dir, "repo")
	if err := os.CopyFS(sc.repo, os.DirFS(sc.tree)); err != nil {
		t.Fatal(err)
	}
	sc.record = filepath.Join(sc.repo, hwRecordFile)
	sc.out = filepath.Join(sc.dir, "out")
	sc.land = exec.Command(filepath.Join(sc.work, "fakeapi"), "-secrets-file", filepath.Join(sc.dir, "land.env"), "-latency", sc.latency) //nolint:gosec // this tree's fake
	stdout, err := sc.land.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = sc.land.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sc.stopLand)
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("the stand-in did not start: %v", err)
	}
	go drain(stdout)
	sc.landURL = strings.TrimSpace(line)
	sc.host = strings.TrimPrefix(sc.landURL, "http://")
	if sc.secrets, err = fakeSecrets(filepath.Join(sc.dir, "land.env")); err != nil {
		t.Fatal(err)
	}
}

func (sc *scenario) start(t *testing.T) *scenario {
	sc.prepare(t)
	sc.run(t)
	return sc
}

// run starts the check against the stand-in, in a process group of its own.
func (sc *scenario) run(t *testing.T) {
	out, err := os.Create(sc.out)
	if err != nil {
		t.Fatal(err)
	}
	sc.cmd = exec.Command(filepath.Join(sc.work, "realapi"), "hardware") //nolint:gosec // this tree's own check
	sc.cmd.Dir, sc.cmd.Stdout, sc.cmd.Stderr = sc.repo, out, out
	sc.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	sc.cmd.Env = env(map[string]string{envVar("ENDPOINT"): sc.landURL, "REAL_API_CONFIRM": sc.host, "REAL_API_HARDWARE_TEST_LOOPBACK": "1",
		envVar("REGION"): "us-texas-1", envVar("PROJECT"): "demo", envVar("CLIENT_ID"): sc.secrets["FAKE_CLIENT_ID"],
		envVar("CLIENT_SECRET"): sc.secrets["FAKE_CLIENT_SECRET"], envVar("POLL_INTERVAL"): sc.poll, "REAL_API_CLUSTER_TYPE": "gpu-training",
		"REAL_API_VERSION": "v1.3.0-rc.5", "REAL_API_LANDSCAPE": "stand-in", "REAL_API_HEARTBEAT": "5", "REAL_API_MINT_PACE": "0",
		"REAL_API_BUILD_OFF": sc.off}, envVar("API_KEY"), "REAL_API_KUBE_CONTEXT", "REAL_API_ADDRESS_POOL", "REAL_API_KEEP")
	if err := sc.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sc.done = make(chan int, 1)
	go func() {
		err := sc.cmd.Wait()
		sc.done <- exitCode(err)
		if cerr := out.Close(); cerr != nil {
			t.Error(cerr)
		}
	}()
	// Everything the run started goes when the test does, Terraform
	// included, which runs in a group of its own.
	t.Cleanup(func() {
		for _, pid := range append(below(sc.cmd.Process.Pid), sc.cmd.Process.Pid) {
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				t.Error(err)
			}
		}
	})
}

// wait is the run's exit status, after ten minutes at most.
func (sc *scenario) wait() int {
	select {
	case code := <-sc.done:
		sc.done <- code
		return code
	case <-time.After(10 * time.Minute):
		sc.t.Fatalf("the run was still going after ten minutes:\n%s", sc.output())
	}
	return -1
}

func (sc *scenario) output() string {
	b := []byte(readText(sc.out))
	return string(b)
}

func (sc *scenario) runDir() string {
	m := regexp.MustCompile(`results in (.*)/results\.txt`).FindStringSubmatch(sc.output())
	if m == nil {
		sc.t.Fatalf("the run never named its directory:\n%s", sc.output())
	}
	return m[1]
}

func (sc *scenario) read(side, log string) string {
	b := []byte(readText(filepath.Join(sc.runDir(), side, log)))
	return string(b)
}

// waitFor waits until text is in file, for five minutes at most, or fails
// when the run exits first without printing it.
func (sc *scenario) waitFor(file, text string) {
	sc.t.Helper()
	if testwait.Within(sc.t.Context(), 5*time.Minute, 200*time.Millisecond, func() bool {
		if b := []byte(readText(file)); bytes.Contains(b, []byte(text)) {
			return true
		}
		select {
		case code := <-sc.done:
			sc.done <- code
			if b := []byte(readText(file)); bytes.Contains(b, []byte(text)) {
				return true
			}
			sc.t.Fatalf("the run exited %d before %s said %q:\n%s", code, file, text, sc.output())
		default:
		}
		return false
	}) {
		return
	}
	sc.t.Fatalf("%s never said %q:\n%s", file, text, sc.output())
}

// midCreate waits until the landscape side's apply has created its first
// resource, the instance group. The network and security group take one more
// poll, and the subnets and the cluster start after them, so a stop then
// lands with something in state and creates in flight.
func (sc *scenario) midCreate() {
	sc.waitFor(sc.out, "real/full-everything-apply started")
	sc.waitFor(filepath.Join(sc.runDir(), "real", "full-everything-apply.log"), "Creation complete")
}

func (sc *scenario) has(file, pattern string) {
	sc.t.Helper()
	b := []byte(readText(file))
	if !regexp.MustCompile(`(?m)^` + pattern).Match(b) {
		sc.t.Errorf("%s has no line starting %q:\n%s", file, pattern, b)
	}
}

func (sc *scenario) says(patterns ...string) {
	sc.t.Helper()
	for _, p := range patterns {
		if !regexp.MustCompile(p).MatchString(sc.output()) {
			sc.t.Errorf("the run never said %q:\n%s", p, sc.output())
		}
	}
}

func (sc *scenario) passed(steps ...string) {
	sc.t.Helper()
	for _, s := range steps {
		sc.has(filepath.Join(sc.runDir(), "results.txt"), `PASS +`+regexp.QuoteMeta(s)+`( |$)`)
	}
}

func (sc *scenario) unlocked() {
	sc.t.Helper()
	if _, err := os.Stat(filepath.Join(sc.repo, ".real-api", "hardware", sc.host+".lock")); err == nil {
		sc.t.Error("the run left its lock")
	}
}

// cleanedUp: the cleanup passed and left nothing in state.
func (sc *scenario) cleanedUp() {
	sc.t.Helper()
	sc.has(filepath.Join(sc.runDir(), "results.txt"), "PASS  cleanup real/full-everything")
	if strings.Contains(sc.output(), " still holds, on ") {
		sc.t.Errorf("the cleanup passed, and state still holds something:\n%s", sc.output())
	}
}

// objects is every object the stand-in holds for the run, by kind.
func (sc *scenario) objects() map[string][]map[string]any {
	sc.t.Helper()
	status, body, err := call("", http.MethodPost, sc.landURL+"/v1/regions/global/auth/token",
		map[string]string{"grant_type": "client_credentials", "client_id": sc.secrets["FAKE_CLIENT_ID"], "client_secret": sc.secrets["FAKE_CLIENT_SECRET"]})
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err != nil || status != 200 || json.Unmarshal(body, &tok) != nil {
		sc.t.Fatalf("no token from the stand-in: %d %v", status, err)
	}
	id := filepath.Base(sc.runDir())
	out := map[string][]map[string]any{}
	for _, k := range []string{"compute/clusters:clusters", "compute/instance-groups:instanceGroups", "storage/file-stores:fileStores",
		"networking/networks:networks", "networking/security-groups:securityGroups"} {
		path, key, _ := strings.Cut(k, ":")
		_, body, err := call(tok.AccessToken, http.MethodGet, sc.landURL+"/v1/regions/us-texas-1/projects/demo/"+path+"?limit=100", nil)
		var found []map[string]any
		if err == nil {
			found, err = rows(body, key)
		}
		if err != nil {
			sc.t.Fatalf("listing %s on the stand-in: %v", path, err)
		}
		_, kind, _ := strings.Cut(path, "/")
		for _, o := range found {
			if strings.HasPrefix(field(o, "id"), id) {
				out[kind] = append(out[kind], o)
			}
		}
	}
	return out
}

func (sc *scenario) leftNothing() {
	sc.t.Helper()
	if left := sc.objects(); len(left) > 0 {
		sc.t.Errorf("a run that passed left %v", left)
	}
}

// saysWhatIsLeft: the summary names every object the stand-in still holds
// for the run, and says nothing is left only when that's so. A create a stop
// interrupts with its request in flight leaves an object no state holds when
// its id is set in configuration, so a stopped run may leave one.
func (sc *scenario) saysWhatIsLeft() {
	sc.t.Helper()
	left := sc.objects()
	if len(left) == 0 {
		sc.says("nothing left on " + sc.host + " from this run")
		return
	}
	sc.says("the landscape still has, named for this run:")
	for kind, objs := range left {
		for _, o := range objs {
			sc.says(`(?m)^ *` + regexp.QuoteMeta(kind+" "+field(o, "id")) + `$`)
		}
	}
}

// namesWhatItIs: everything the stand-in holds for the run says in its
// display name and description that a Terraform provider automated test
// made it, safe to delete if left over.
func (sc *scenario) namesWhatItIs() {
	sc.t.Helper()
	for kind, objs := range sc.objects() {
		for _, o := range objs {
			if !strings.Contains(field(o, "displayName"), "Terraform provider automated test") || !strings.Contains(field(o, "description"), "safe to delete if left over") {
				sc.t.Errorf("%s %s does not say what it is: %v", kind, field(o, "id"), o)
			}
		}
	}
}

// stopLand stops the stand-in, as a landscape goes away.
func (sc *scenario) stopLand() {
	stopProcess(sc.land)
}

func containsAll(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

// copyTree copies this tree as it is, committed or not, into dir, and makes
// the copy a repository, so a run's record and .real-api/ land there.
func copyTree(t *testing.T, dir string) string {
	t.Helper()
	lsFiles := exec.Command("git", "-C", "../..", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	lsFiles.Env = testutil.GitEnv()
	out, err := lsFiles.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		if f == hwRecordFile {
			continue
		}
		b, err := os.ReadFile(filepath.Join("../..", f)) //nolint:gosec // this tree's own files
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(filepath.Join("../..", f))
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, f), string(b))
		if err := os.Chmod(filepath.Join(dir, f), st.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "add", "-A")
	return dir
}

// below is every process under pid. Terraform runs in a process group of its
// own, so a group's kill misses it.
func below(pid int) []int {
	var all []int
	out, err := exec.Command("pgrep", "-P", strconv.Itoa(pid)).Output()
	if err != nil {
		// pgrep exits 1 when nothing matches.
		return all
	}
	for _, f := range strings.Fields(string(out)) {
		if c, err := strconv.Atoi(f); err == nil {
			all = append(append(all, below(c)...), c)
		}
	}
	return all
}
