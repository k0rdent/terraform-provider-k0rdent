package realapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

const storageResultsFile = "results.txt"

type storage struct {
	o            *output
	bin          execpath.TerraformCLI
	dir, run, rc string
	vars         tfVariables
	pace         time.Duration
}

func newStorage(o *output, repo string) (*storage, error) {
	bin, err := terraformBin()
	if err != nil {
		return nil, err
	}
	pace, err := seconds("LIVE_MINT_PACE", 6)
	if err != nil {
		return nil, err
	}
	return &storage{o: o, bin: bin, dir: filepath.Join(repo, "examples", "live", "storage"), run: filepath.Join(repo, ".live", "storage"), pace: pace}, nil
}

func (s *storage) build(ctx context.Context, repo string) error {
	if err := privateDir(s.run); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(s.run, "tfdata")); err != nil {
		return err
	}
	var err error
	s.rc, err = buildProvider(ctx, s.o, repo, s.run, "0.0.0-live")
	return err
}

// Drops KUBE_* and KUBECONFIG: with a null host the kubernetes provider would bind to this shell's cluster.
func (s *storage) tf(w io.Writer, action tfAction) int {
	return s.tfStreams(w, w, action)
}

func (s *storage) tfStreams(stdout, stderr io.Writer, action tfAction) int {
	var unset []string
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "KUBE_") || k == "KUBECONFIG" {
			unset = append(unset, k)
		}
	}
	args, err := action.args(true)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if err := s.bin.Check(); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	// #nosec G204 -- The storage harness pins the selected Terraform executable and checks the file is unchanged. tfAction fixes the operations and validates output, worker, cluster and resource operands.
	cmd := exec.Command(s.bin.Path(), args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = s.dir, stdout, stderr
	cmd.Env = env(map[string]string{"TF_CLI_CONFIG_FILE": s.rc, "TF_DATA_DIR": filepath.Join(s.run, "tfdata"), "TF_IN_AUTOMATION": "1"}, unset...)
	return exitCode(cmd.Run())
}

func (s *storage) output(name string) (string, error) {
	path := filepath.Join(s.run, "output-"+name+".txt")
	root, err := os.OpenRoot(s.run)
	if err != nil {
		return "", fail("could not open the run directory for Terraform output: %v", err)
	}
	defer func() { _ = root.Close() }()
	f, err := root.OpenFile("output-"+name+".txt", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", fail("could not save Terraform output to %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	var stdout bytes.Buffer
	if code := s.tfStreams(&stdout, f, tfAction{operation: tfOutput, format: tfJSON, name: name}); code != 0 {
		return "", fail("terraform output %s failed with exit %d. Full output: %s", name, code, path)
	}
	return stdout.String(), nil
}

func (s *storage) toFile(name string, action tfAction) (int, string) {
	path := filepath.Join(s.run, name)
	f, err := openRunFile(s.run, name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY)
	if err != nil {
		return 1, path
	}
	defer func() { _ = f.Close() }()
	return s.tf(f, action), path
}

func (s *storage) init() error {
	if code, log := s.toFile("init.txt", tfAction{operation: tfInit}); code != 0 {
		raw := []byte(readText(log))
		return fail("terraform init failed, see %s:\n%s", log, raw)
	}
	return nil
}

func storageValidate(ctx context.Context, o *output, repo string) error {
	s, err := newStorage(o, repo)
	if err != nil {
		return err
	}
	o.step("Validate examples/live/storage")
	if err := s.build(ctx, repo); err != nil {
		return err
	}
	if err := s.init(); err != nil {
		return err
	}
	o.good("initialised, the kubernetes provider from the registry and the provider from the build")
	if s.tf(o.out, tfAction{operation: tfValidate}) != 0 {
		return fail("terraform validate failed")
	}
	o.good("examples/live/storage validates")
	return nil
}

// 0: full destroy, 1: only the targeted fallback, 2: the cluster may still exist.
func (s *storage) destroyAll(name string) int {
	f, err := openRunFile(s.run, name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY)
	if err != nil {
		return 2
	}
	defer func() { _ = f.Close() }()
	if s.tf(f, tfAction{operation: tfDestroy, vars: s.vars}) == 0 {
		return 0
	}
	s.o.warn("the full destroy failed. Dropping the kubernetes resources from state and destroying the cluster alone")
	var list bytes.Buffer
	s.tf(&list, tfAction{operation: tfStateLS})
	var kube []string
	for _, a := range strings.Fields(list.String()) {
		if strings.HasPrefix(a, "kubernetes_") {
			kube = append(kube, a)
		}
	}
	if len(kube) > 0 && s.tf(f, tfAction{operation: tfStateRM, addresses: kube}) != 0 {
		s.o.warn("terraform state rm failed, see %s", filepath.Join(s.run, name))
		return 2
	}
	if s.tf(f, tfAction{operation: tfDestroy, vars: s.vars, addresses: []string{resourceName("kubernetes_cluster") + ".storage"}}) == 0 {
		return 1
	}
	return 2
}

func (s *storage) record(status, step, detail string) {
	if privateDir(s.run) == nil {
		appendRunRecord(filepath.Join(s.run, storageResultsFile), status, step, detail)
	}
}

func (s *storage) failed(step, detail, f string, a ...any) error {
	s.record("FAIL", step, detail)
	return fail(f, a...)
}

func storageRun(ctx context.Context, o *output, repo string) (err error) {
	s, err := newStorage(o, repo)
	if err != nil {
		return err
	}
	endpoint, region, project := getenv("ENDPOINT"), getenv("REGION"), getenv("PROJECT")
	h, err := checkStorageTarget(endpoint, region, project)
	if err != nil {
		return err
	}
	cluster := cmp.Or(os.Getenv("LIVE_CLUSTER"), fmt.Sprintf("tf-live-storage-%d", time.Now().Unix()))
	workers := cmp.Or(os.Getenv("LIVE_WORKERS"), "1")
	if n, aerr := strconv.Atoi(workers); aerr != nil || n < 1 {
		return fail("LIVE_WORKERS is %q. The pod needs a node, so it has to be 1 or more", workers)
	}
	s.vars = tfVariables{clusterName: cluster, workers: workers}
	if err = requireNoState(s.dir); err != nil {
		return err
	}
	keep := os.Getenv("LIVE_KEEP") == "1"
	if err = privateDir(s.run); err != nil {
		return err
	}
	results := filepath.Join(s.run, storageResultsFile)
	root, err := os.OpenRoot(s.run)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err = root.WriteFile(storageResultsFile, fmt.Appendf(nil, "k0rdent AI Terraform provider, live storage run\ndate:       %s\nendpoint:   %s\nregion:     %s\nproject:    %s\ncluster:    %s, %s worker(s)\nclass:      %s\n\n",
		now(), endpoint, region, project, cluster, workers, cmp.Or(os.Getenv("TF_VAR_storage_class_name"), "the cluster default")), 0o600); err != nil {
		return err
	}
	destroyed := false
	defer func() {
		s.finishLifecycle(ctx, h, keep, destroyed)
		o.say("\n%sResults: %s%s", o.dim, results, o.rset)
		if err == nil {
			err = stoppedBy(ctx)
		}
	}()

	destroyed, err = s.executeLifecycle(ctx, repo, h, keep)
	if err != nil || !destroyed || keep {
		return err
	}
	o.step("Results")
	raw := []byte(readText(results))
	o.say("%s", raw)
	if bytes.Contains(raw, []byte("\nFAIL")) {
		return fail("FAIL against %s. See the lines above", h)
	}
	o.say("%s against %s: a claim bound through the cluster's own storage class.\n", o.bold(o.green+"PASS"), h)
	return nil
}

func (s *storage) executeLifecycle(ctx context.Context, repo, host string, keep bool) (bool, error) {
	o, cluster := s.o, s.vars.clusterName
	o.say("%s", o.bold("k0rdent AI Terraform provider, LIVE storage run"))
	o.warn("this creates real resources on %s and destroys them again", host)
	o.note("cluster id: %s", cluster)

	o.step("1/5  Build the provider and fetch the kubernetes provider")
	if err := s.build(ctx, repo); err != nil {
		return false, err
	}
	if err := s.init(); err != nil {
		return false, s.failed("build", "terraform init failed, see "+filepath.Join(s.run, "init.txt"), "%v", err)
	}
	s.record("PASS", "build", "and terraform init")

	o.step("2/5  terraform apply: the cluster, the kubeconfig, the claim and the pod")
	o.note("the claim's create waits for Bound and the pod's for Running")
	if !s.pauseBeforeTerraform(ctx) {
		return false, nil
	}
	applyOut, err := s.applyAndRecord()
	if err != nil {
		return false, err
	}

	if err = s.checkBoundClaim(applyOut); err != nil {
		return false, err
	}

	o.step("4/5  terraform plan: nothing to change, and both checks hold on a fresh read")
	o.note("this opens the kubeconfig during the plan, with a token minted for it")
	if !s.pauseBeforeTerraform(ctx) {
		return false, nil
	}
	if err = s.checkStorageReplan(); err != nil {
		return false, err
	}

	o.step("5/5  terraform destroy: the pod and the claim, then the cluster")
	if keep {
		o.warn("LIVE_KEEP=1, not destroying %s", cluster)
		s.record("SKIP", "destroy", "LIVE_KEEP=1")
		return true, nil
	}
	if !s.pauseBeforeTerraform(ctx) {
		return false, nil
	}
	return s.destroyStorage(host)
}

func (s *storage) pauseBeforeTerraform(ctx context.Context) bool {
	return sleep(ctx, s.pace) == nil
}

func checkStorageTarget(endpoint, region, project string) (string, error) {
	switch {
	case endpoint == "":
		return "", fail("%s is not set. It is the API base URL, scheme and host only", envVar("ENDPOINT"))
	case !encrypted(endpoint):
		return "", fail("%s is %s, and the credential goes in the body of the token request.\n\n   Use https. http is accepted only for localhost or a loopback IP, which is\n   where a kind stack and the local fake run. The provider refuses the same", envVar("ENDPOINT"), endpoint)
	case region == "":
		return "", fail("%s is not set. Run 'make live-preflight' to list the region ids this deployment serves", envVar("REGION"))
	case project == "":
		return "", fail("%s is not set. It is the project's id", envVar("PROJECT"))
	}
	h := host(endpoint)
	switch confirm := os.Getenv("LIVE_CONFIRM"); {
	case confirm == "":
		return "", fail("make live-storage creates REAL resources on %s.\n\n   Confirm the deployment by naming its host:\n\n       LIVE_CONFIRM=%s make live-storage", endpoint, h)
	case confirm != h:
		return "", fail("LIVE_CONFIRM is %q but %s's host is %q. They have to match", confirm, envVar("ENDPOINT"), h)
	}
	return h, nil
}

func (s *storage) finishLifecycle(ctx context.Context, host string, keep, destroyed bool) {
	o, cluster, workers := s.o, s.vars.clusterName, s.vars.workers
	switch {
	case destroyed:
	case keep:
		o.warn("LIVE_KEEP=1, leaving %s in place. Destroy it with:", cluster)
		o.warn("  TF_CLI_CONFIG_FILE=%s/terraform.rc TF_DATA_DIR=%s/tfdata %s -chdir=%s destroy -var cluster_name=%s -var worker_nodes=%s", s.run, s.run, filepath.Base(s.bin.Path()), s.dir, cluster, workers)
		s.record("SKIP", "destroy", "LIVE_KEEP=1")
	default:
		destroyed = s.cleanInterrupted(ctx, host)
	}
	if destroyed && !keep {
		removeState(s.dir, filepath.Join(s.run, "tfdata"))
	}
}

func (s *storage) cleanInterrupted(ctx context.Context, host string) bool {
	o, cluster := s.o, s.vars.clusterName
	o.step("Cleaning up")
	o.note("attempting a destroy even though the run did not finish")
	if serr := sleep(context.WithoutCancel(ctx), s.pace); serr != nil {
		o.warn("the pause before the cleanup was cut short: %v", serr)
	}
	log := filepath.Join(s.run, "cleanup.txt")
	switch s.destroyAll("cleanup.txt") {
	case 0:
		o.good("destroyed %s", cluster)
		s.record("PASS", "destroy", "on cleanup")
		return true
	case 1:
		o.good("destroyed %s by a targeted destroy, after the full one failed", cluster)
		s.record("PASS", "destroy", "on cleanup, targeted at the cluster after the full destroy failed, see "+log)
		return true
	default:
		o.warn("the cleanup destroy FAILED. %s may still exist on %s. See %s", cluster, host, log)
		s.record("FAIL", "destroy", "cleanup destroy failed, "+cluster+" may still exist")
	}
	return false
}

func (s *storage) applyAndRecord() (string, error) {
	o := s.o
	applyOut := filepath.Join(s.run, "apply.txt")
	f, err := openRunFile(s.run, "apply.txt", os.O_CREATE|os.O_TRUNC|os.O_WRONLY)
	if err != nil {
		return "", err
	}
	code := s.tf(io.MultiWriter(o.out, f), tfAction{operation: tfApply, vars: s.vars})
	_ = f.Close()
	if code != 0 {
		s.explain(applyOut)
		return "", s.failed("apply", fmt.Sprintf("terraform apply exit %d, see %s", code, applyOut), "terraform apply failed")
	}
	s.record("PASS", "apply", "cluster "+s.vars.clusterName+", then a claim and a pod through the handed-over kubeconfig")

	return applyOut, nil
}

func (s *storage) checkBoundClaim(applyOut string) error {
	o := s.o
	o.step("3/5  The claim, as the cluster bound it")
	claimOutput, err := s.output("claim")
	if err != nil {
		return s.failed("bound", "no claim output", "%v", err)
	}
	var claim struct {
		Namespace, Name, Volume string
		StorageClass            string `json:"storage_class"`
	}
	if err = json.Unmarshal([]byte(claimOutput), &claim); err != nil {
		o.warn("could not read the claim output: %v", err)
		return s.failed("bound", "claim output could not be decoded", "%v", err)
	}
	said := fmt.Sprintf("%s/%s bound to %s through class %s", claim.Namespace, claim.Name, cmp.Or(claim.Volume, "nothing"), cmp.Or(claim.StorageClass, "none"))
	o.note("%s", said)
	if claim.Volume == "" || claim.StorageClass == "" {
		return s.failed("bound", said, "the claim is not bound to a volume")
	}
	if raw := []byte(readText(applyOut)); bytes.Contains(raw, []byte("Check block assertion failed")) {
		return s.failed("check", "a check block failed on apply, see "+applyOut, "a check block failed on apply. Full output: %s", applyOut)
	}
	o.good("%s", said)
	s.record("PASS", "bound", said)

	return nil
}

func (s *storage) checkStorageReplan() error {
	o := s.o
	code, plan := s.toFile("replan.txt", tfAction{operation: tfPlan, detailed: true, vars: s.vars})
	if raw := []byte(readText(plan)); bytes.Contains(raw, []byte("Check block assertion failed")) {
		return s.failed("replan", "a check block failed on a fresh read, see "+plan, "a check block failed on the re-plan. Full output: %s", plan)
	}
	switch code {
	case 0:
		o.good("exit 0, no changes, the claim still names its volume and the pod still runs")
		s.record("PASS", "replan", "exit 0, no changes, claim_bound and pod_running hold")
	case 2:
		return s.failed("replan", "exit 2, plan proposes changes after a no-op apply, see "+plan, "the plan proposes changes after an apply that changed nothing. Full output: %s", plan)
	default:
		s.explain(plan)
		return s.failed("replan", fmt.Sprintf("terraform plan exit %d, see %s", code, plan), "terraform plan failed with exit %d. Full output: %s", code, plan)
	}

	return nil
}

func (s *storage) destroyStorage(host string) (bool, error) {
	o, cluster := s.o, s.vars.clusterName
	log := filepath.Join(s.run, "destroy.txt")
	switch s.destroyAll("destroy.txt") {
	case 0:
		o.good("destroyed")
		s.record("PASS", "destroy", "")
	case 1:
		return true, s.failed("destroy", "the full destroy failed, then a destroy targeted at the cluster removed it, see "+log,
			"the full destroy failed. A targeted destroy removed %s. Full output: %s", cluster, log)
	default:
		return false, s.failed("destroy", "terraform destroy failed, see "+log, "terraform destroy failed. %s may still exist on %s. Full output: %s", cluster, host, log)
	}
	return true, nil
}

var (
	mockServer = regexp.MustCompile(`mock\.k0rdent\.local|no such host`)
	badCA      = regexp.MustCompile(`(?i)certificate|x509|PEM`)
	unsettled  = regexp.MustCompile(`timeout while waiting for state|context deadline exceeded`)
)

func (s *storage) explain(log string) {
	raw := []byte(readText(log))
	if mockServer.Match(raw) {
		s.o.warn("the kubeconfig's server doesn't resolve. On a kind stack in MOCK_MODE it names a")
		s.o.warn("mock server and there's no cluster behind it. This run needs a real deployment.")
	}
	if badCA.Match(raw) {
		s.o.warn("the kubernetes provider couldn't use the CA. A MOCK_MODE kubeconfig carries a")
		s.o.warn("placeholder, not a certificate. This run needs a real deployment.")
	}
	if unsettled.Match(raw) {
		s.o.warn("something didn't settle in time. A claim stuck Pending usually means no default")
		s.o.warn("StorageClass (set TF_VAR_storage_class_name) or no CSI provisioner behind it.")
	}
}
