package realapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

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
	code, err := s.runTerraform(stdout, stderr, action)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
	}
	return code
}

func (s *storage) runTerraform(stdout, stderr io.Writer, action tfAction) (int, error) {
	args, err := action.args(true)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1, nil
	}
	if err = s.bin.Check(); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1, nil
	}
	// #nosec G204 -- The storage harness pins the selected Terraform executable and checks the file is unchanged. tfAction fixes the operations and validates output, worker, cluster and resource operands.
	cmd := exec.Command(s.bin.Path(), args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = s.dir, stdout, stderr
	cmd.Env = env(map[string]string{"TF_CLI_CONFIG_FILE": s.rc, "TF_DATA_DIR": filepath.Join(s.run, "tfdata"), "TF_IN_AUTOMATION": "1"}, kubeVariables()...)
	receipt, lost := context.WithCancelCause(context.Background())
	defer lost(nil)
	closeProxy, err := startSweepProxy(cmd, action, getenv("ENDPOINT"), lost, func(err error) {
		s.o.warn("storage apply: %v", err)
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1, nil
	}
	err = s.waitTerraform(cmd, receipt.Done())
	closeProxy()
	if lostErr := context.Cause(receipt); lostErr != nil {
		return 1, lostErr
	}
	return exitCode(err), nil
}

func (s *storage) waitTerraform(cmd *exec.Cmd, lost <-chan struct{}) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-lost:
		interruptTerraform(cmd, s.o)
		return <-done
	}
}

// kubeVariables names this shell's settings the kubernetes provider would use.
func kubeVariables() []string {
	var names []string
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "KUBE_") || k == "KUBECONFIG" {
			names = append(names, k)
		}
	}
	return names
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
	if err = RecordHardwareName(sweepListFromEnv(os.Getenv), "cluster", cluster); err != nil {
		return err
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
	out := io.MultiWriter(o.out, f)
	code, lost := s.runTerraform(out, out, tfAction{operation: tfApply, vars: s.vars})
	if lost != nil {
		_, _ = fmt.Fprintln(out, lost)
	}
	_ = f.Close()
	if lost != nil {
		s.record("FAIL", "apply", lost.Error())
		return "", lost
	}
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
	const file = "replan.tfplan"
	code, plan := s.toFile("replan.txt", tfAction{operation: tfPlan, detailed: true, file: file, vars: s.vars})
	defer func() { _ = os.Remove(filepath.Join(s.dir, file)) }()
	if code == 0 || code == 2 {
		var saved bytes.Buffer
		if shown := s.tfStreams(&saved, io.Discard, tfAction{operation: tfShow, file: file}); shown != 0 {
			return s.failed("replan", "the saved plan can't be read, see "+plan, "terraform show failed with exit %d on the saved plan", shown)
		}
		faults, claimFaults := planFaults(saved.Bytes(), true)
		if faults = append(faults, claimFaults...); len(faults) > 0 {
			said := strings.Join(faults, ", ")
			return s.failed("replan", "the plan isn't clean: "+said+", see "+plan, "the plan proposes changes after an apply that changed nothing: %s. Full output: %s", said, plan)
		}
		code = 0
	}
	if raw := []byte(readText(plan)); bytes.Contains(raw, []byte("Check block assertion failed")) {
		return s.failed("replan", "a check block failed on a fresh read, see "+plan, "a check block failed on the re-plan. Full output: %s", plan)
	}
	switch code {
	case 0:
		o.good("exit 0, no changes, the claim still names its volume and the pod still runs")
		s.record("PASS", "replan", "exit 0, no changes, claim_bound and pod_running hold")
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

const (
	storageExample       = "examples/live/storage"
	storageClaimFile     = "storage_claim.tf"
	storageClaimOverride = "storage_claim_override.tf"
	terraformLockFile    = ".terraform.lock.hcl"
	claimAddress         = "kubernetes_persistent_volume_claim_v1.probe"
	podAddress           = "kubernetes_pod_v1.probe"
	claimCheck           = "check.claim_bound"
	podCheck             = "check.pod_running"
	exampleSleep         = "exec sleep 3600"
	workerSleep          = "exec sleep 172800"
)

// storageClaimConfig takes the claim, the pod, their checks and the kubeconfig
// hand-off out of the storage example, and points them at the full example's
// cluster. With connectionOnly it leaves the claim and the pod out, so the next
// apply deletes them.
func storageClaimConfig(example []byte, connectionOnly bool) (config, override string, err error) {
	file, diags := hclsyntax.ParseConfig(example, "main.tf", hcl.InitialPos)
	if diags.HasErrors() {
		return "", "", diags
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return "", "", errors.New("the storage example is not native HCL syntax")
	}
	text := func(r hcl.Range) string { return string(example[r.Start.Byte:r.End.Byte]) }
	cluster := resourceName("kubernetes_cluster")
	var out []string
	for _, block := range body.Blocks {
		if block.Type == "terraform" {
			for _, inner := range block.Body.Blocks {
				if attr := inner.Body.Attributes["kubernetes"]; attr != nil {
					override = "terraform {\n  required_providers {\n    " + text(attr.SrcRange) + "\n  }\n}\n"
				}
			}
			continue
		}
		if !keepStorageBlock(block, connectionOnly) {
			continue
		}
		source := text(block.Range())
		if strings.HasPrefix(source, `resource "kubernetes_pod_v1"`) {
			// Growing a pool takes longer than the example's hour, and a pod
			// that finished isn't Running any more.
			longer := strings.Replace(source, exampleSleep, workerSleep, 1)
			if longer == source {
				return "", "", errors.New("the storage example's pod no longer runs " + exampleSleep)
			}
			source = longer
		}
		if block.Type == "ephemeral" {
			// The full example names its project, and its provider has no default one.
			source = strings.Replace(source, " {\n", " {\n  project = local.project\n", 1)
		}
		out = append(out, strings.ReplaceAll(source, cluster+".storage", cluster+".this[0]"))
	}
	config = strings.Join(out, "\n\n") + "\n"
	if override == "" || !strings.Contains(config, "project = local.project") || !strings.Contains(config, cluster+".this[0]") {
		return "", "", errors.New("the storage example changed shape. Update storageClaimConfig with it")
	}
	return config, override, nil
}

func keepStorageBlock(block *hclsyntax.Block, connectionOnly bool) bool {
	label := strings.Join(block.Labels, ".")
	switch block.Type {
	case "ephemeral":
		return true
	case "provider":
		return label == "kubernetes"
	case "variable":
		return !slices.Contains([]string{"cluster_type_id", "worker_nodes"}, label)
	case "resource":
		return !connectionOnly && strings.HasPrefix(label, "kubernetes_")
	case "check":
		return !connectionOnly
	case "locals":
		return !connectionOnly && block.Body.Attributes["claim_name"] != nil
	default:
		return false
	}
}

func writeStorageClaim(repo, dir string, connectionOnly bool) error {
	example := filepath.Join(repo, filepath.FromSlash(storageExample))
	raw, err := readTreeFile(example, "main.tf")
	if err != nil {
		return err
	}
	config, override, err := storageClaimConfig(raw, connectionOnly)
	if err != nil {
		return err
	}
	lock, err := readTreeFile(example, terraformLockFile)
	if err != nil {
		return err
	}
	return errors.Join(
		os.WriteFile(filepath.Join(dir, storageClaimFile), []byte(config), 0o600),
		os.WriteFile(filepath.Join(dir, storageClaimOverride), []byte(override), 0o600),
		os.WriteFile(filepath.Join(dir, terraformLockFile), lock, 0o600),
	)
}

// dropStorageClaim takes the claim and the pod out of state and configuration.
// They go with the cluster, whose destroy then needs no kubeconfig.
func (r *tfRun) dropStorageClaim(dir string) error {
	if !hasStorageClaim(dir) {
		return nil
	}
	kube, err := r.claimInState(dir)
	if err != nil {
		return err
	}
	if len(kube) > 0 {
		if _, err := r.output(dir, tfAction{operation: tfStateRM, addresses: kube}); err != nil {
			return err
		}
	}
	return errors.Join(os.Remove(filepath.Join(dir, storageClaimFile)), os.Remove(filepath.Join(dir, storageClaimOverride)))
}

func (r *tfRun) claimInState(dir string) ([]string, error) {
	if _, err := os.Stat(filepath.Join(dir, "terraform.tfstate")); os.IsNotExist(err) {
		return nil, nil
	}
	list, err := r.output(dir, tfAction{operation: tfStateLS})
	if err != nil {
		return nil, err
	}
	var kube []string
	for address := range strings.FieldsSeq(string(list)) {
		if strings.HasPrefix(address, "kubernetes_") {
			kube = append(kube, address)
		}
	}
	return kube, nil
}

func hasStorageClaim(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, storageClaimFile))
	return err == nil
}

type savedPlan struct {
	Errored   bool
	Complete  *bool
	Resources []plannedResource                     `json:"resource_changes"`
	Drift     []plannedResource                     `json:"resource_drift"`
	Outputs   map[string]struct{ Actions []string } `json:"output_changes"`
	Checks    []struct {
		Address struct {
			Name string `json:"to_display"`
		}
		Status string
	}
	Deferred        []json.RawMessage `json:"deferred_changes"`
	Actions         []json.RawMessage `json:"action_invocations"`
	DeferredActions []json.RawMessage `json:"deferred_action_invocations"`
}

type plannedResource struct {
	Address  string
	Previous string `json:"previous_address"`
	Reason   string `json:"action_reason"`
	Change   struct {
		Actions       []string
		Before, After map[string]any
		Importing     json.RawMessage
	}
}

func (r plannedResource) does(action string) bool {
	return slices.Equal(r.Change.Actions, []string{action})
}

// planFaults lists what keeps a saved plan from being clean. What belongs to
// the volume claim and its pod comes apart from the rest. With claim set, both
// have to be in the plan with their checks passing.
func planFaults(raw []byte, claim bool) (faults, claimFaults []string) {
	var plan savedPlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return []string{"the saved plan can't be read: " + err.Error()}, nil
	}
	add := func(address, said string) {
		if ofClaim(address) {
			claimFaults = append(claimFaults, address+" "+said)
		} else {
			faults = append(faults, address+" "+said)
		}
	}
	if plan.Errored || plan.Complete != nil && !*plan.Complete || len(plan.Deferred)+len(plan.DeferredActions) > 0 {
		add("the plan", "isn't complete")
	}
	if len(plan.Actions) > 0 {
		add("the plan", "invokes actions")
	}
	seen := map[string]bool{}
	for _, r := range plan.Resources {
		seen[r.Address] = true
		if !r.clean() {
			add(r.Address, "plans "+strings.Join(r.Change.Actions, " and ")+r.moved())
		}
	}
	for _, r := range plan.Drift {
		if !settled(r) {
			add(r.Address, "drifted in "+strings.Join(r.changed(), " "))
		}
	}
	for name, change := range plan.Outputs {
		if !slices.Equal(change.Actions, []string{"no-op"}) {
			add("output "+name, "changes")
		}
	}
	plan.checkResults(seen, claim, add)
	slices.Sort(faults)
	slices.Sort(claimFaults)
	return faults, claimFaults
}

func (plan savedPlan) checkResults(seen map[string]bool, claim bool, add func(address, said string)) {
	for _, check := range plan.Checks {
		seen[check.Address.Name] = true
		if check.Status != "pass" {
			add(check.Address.Name, "is "+check.Status)
		}
	}
	if claim {
		for _, address := range []string{claimAddress, podAddress, claimCheck, podCheck} {
			if !seen[address] {
				add(address, "isn't in the plan")
			}
		}
	}
}

func ofClaim(address string) bool {
	return slices.Contains([]string{claimAddress, podAddress, "data." + claimAddress, "data." + podAddress, claimCheck, podCheck}, address)
}

func (r plannedResource) imports() bool {
	return len(r.Change.Importing) > 0 && string(r.Change.Importing) != "null"
}

// clean allows one thing beside no-op: the read of the data source inside one
// of the claim's two check blocks.
func (r plannedResource) clean() bool {
	if r.Previous != "" || r.imports() {
		return false
	}
	probe := r.Address == "data."+claimAddress || r.Address == "data."+podAddress
	return r.does("no-op") || probe && r.Reason == "read_because_check_nested" && r.does("read")
}

func (r plannedResource) moved() string {
	switch {
	case r.Previous != "":
		return ", moved from " + r.Previous
	case r.imports():
		return ", with an import"
	default:
		return ""
	}
}

func (r plannedResource) changed() []string {
	names := map[string]bool{}
	for _, side := range []map[string]any{r.Change.Before, r.Change.After} {
		for name := range side {
			if !reflect.DeepEqual(r.Change.Before[name], r.Change.After[name]) {
				names[name] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(names))
}

// settled tells whether a claim or pod kept every value it had. A refresh of
// one always reports drift: Kubernetes raises the resource version on every
// status update, and fills in fields the create's answer left empty.
func settled(r plannedResource) bool {
	return (r.Address == claimAddress || r.Address == podAddress) && slices.Equal(r.Change.Actions, []string{"update"}) &&
		keeps(r.Change.Before, r.Change.After)
}

func keeps(before, after any) bool {
	switch was := before.(type) {
	case nil:
		return true
	case map[string]any:
		is, ok := after.(map[string]any)
		if !ok {
			return len(was) == 0
		}
		for name, value := range was {
			if name != "resource_version" && !keeps(value, is[name]) {
				return false
			}
		}
		return true
	case []any:
		is, ok := after.([]any)
		if len(was) == 0 {
			return true
		}
		if !ok || len(is) != len(was) {
			return false
		}
		for i := range was {
			if !keeps(was[i], is[i]) {
				return false
			}
		}
		return true
	default:
		return before == "" || before == after
	}
}
