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
)

// make live-storage: against a real control plane, a volume claim binds
// through the cluster's own storage class, reached through the kubeconfig the
// provider hands over. validate needs no endpoint and creates nothing. run
// creates a cluster, a claim and a pod inside it, and destroys all of it
// again, also after a failure, and refuses to start unless LIVE_CONFIRM names
// the endpoint's host. TF_VAR_storage_class_name, TF_VAR_namespace,
// TF_VAR_claim_size, TF_VAR_probe_image and TF_VAR_cluster_type_id reach the
// configuration as they are. A kind stack (MOCK_MODE=true) hands over a
// kubeconfig for a mock server, so the run fails there, and says that's the
// stack and not the provider.

type storage struct {
	o                 *output
	bin, dir, run, rc string
	vars              []string
	pace              time.Duration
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

// build builds the provider into the run directory, where Terraform's data
// directory goes too, so neither a provider download nor a state lock lands
// next to the configuration.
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

// tf runs Terraform in examples/live/storage, with output to w. No KUBE_*
// variable and no KUBECONFIG reach it: with a null host the kubernetes
// provider falls back to them, and the claim would bind on whatever cluster
// this shell points at.
func (s *storage) tf(w io.Writer, args ...string) int {
	var unset []string
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "KUBE_") || k == "KUBECONFIG" {
			unset = append(unset, k)
		}
	}
	cmd := exec.Command(s.bin, args...) //nolint:gosec // the CLI under test
	cmd.Dir, cmd.Stdout, cmd.Stderr = s.dir, w, w
	cmd.Env = env(map[string]string{"TF_CLI_CONFIG_FILE": s.rc, "TF_DATA_DIR": filepath.Join(s.run, "tfdata"), "TF_IN_AUTOMATION": "1"}, unset...)
	return exitCode(cmd.Run())
}

func (s *storage) toFile(name string, args ...string) (int, string) {
	path := filepath.Join(s.run, name)
	f, err := os.Create(path) //nolint:gosec // under the run's own directory
	if err != nil {
		return 1, path
	}
	defer func() { _ = f.Close() }()
	return s.tf(f, args...), path
}

// init fetches the kubernetes provider from the registry. The k0rdent one is
// the dev override, which init skips and says so.
func (s *storage) init() error {
	if code, log := s.toFile("init.txt", "init", "-backend=false", "-input=false", "-no-color"); code != 0 {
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
	if s.tf(o.out, "validate", "-no-color") != 0 {
		return fail("terraform validate failed")
	}
	_ = os.Remove(filepath.Join(s.dir, ".terraform.lock.hcl"))
	o.good("examples/live/storage validates")
	return nil
}

// destroyAll destroys what the run made. It returns 0 when a full destroy
// did it, 1 when only the targeted fallback did, and 2 when the cluster may
// still exist. A full destroy opens the kubeconfig, which fails for a
// `failed` cluster. The fallback drops the kubernetes resources from state and
// destroys the cluster alone, which doesn't open it.
func (s *storage) destroyAll(log string) int {
	f, err := os.Create(log) //nolint:gosec // under the run's own directory
	if err != nil {
		return 2
	}
	defer func() { _ = f.Close() }()
	if s.tf(f, append([]string{"destroy", "-auto-approve", "-input=false", "-no-color"}, s.vars...)...) == 0 {
		return 0
	}
	s.o.warn("the full destroy failed. Dropping the kubernetes resources from state and destroying the cluster alone")
	var list bytes.Buffer
	s.tf(&list, "state", "list")
	var kube []string
	for _, a := range strings.Fields(list.String()) {
		if strings.HasPrefix(a, "kubernetes_") {
			kube = append(kube, a)
		}
	}
	if len(kube) > 0 && s.tf(f, append([]string{"state", "rm", "-no-color"}, kube...)...) != 0 {
		s.o.warn("terraform state rm failed, see %s", log)
		return 2
	}
	if s.tf(f, append([]string{"destroy", "-auto-approve", "-input=false", "-no-color", "-target=" + resourceName("kubernetes_cluster") + ".storage"}, s.vars...)...) == 0 {
		return 1
	}
	return 2
}

func (s *storage) record(status, step, detail string) {
	if privateDir(s.run) == nil {
		appendLine(filepath.Join(s.run, "results.txt"), strings.TrimRight(fmt.Sprintf("%-5s %-22s %s", status, step, detail), " "))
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
	switch {
	case endpoint == "":
		return fail("%s is not set. It is the API base URL, scheme and host only", envVar("ENDPOINT"))
	case !encrypted(endpoint):
		return fail("%s is %s, and the credential goes in the body of the token request.\n\n   Use https. http is accepted only for localhost or a loopback IP, which is\n   where a kind stack and the local fake run. The provider refuses the same", envVar("ENDPOINT"), endpoint)
	case region == "":
		return fail("%s is not set. Run 'make live-preflight' to list the region ids this deployment serves", envVar("REGION"))
	case project == "":
		return fail("%s is not set. It is the project's id", envVar("PROJECT"))
	}
	h := host(endpoint)
	switch confirm := os.Getenv("LIVE_CONFIRM"); {
	case confirm == "":
		return fail("make live-storage creates REAL resources on %s.\n\n   Confirm the deployment by naming its host:\n\n       LIVE_CONFIRM=%s make live-storage", endpoint, h)
	case confirm != h:
		return fail("LIVE_CONFIRM is %q but %s's host is %q. They have to match", confirm, envVar("ENDPOINT"), h)
	}
	cluster := cmp.Or(os.Getenv("LIVE_CLUSTER"), fmt.Sprintf("tf-live-storage-%d", time.Now().Unix()))
	workers := cmp.Or(os.Getenv("LIVE_WORKERS"), "1")
	if n, aerr := strconv.Atoi(workers); aerr != nil || n < 1 {
		return fail("LIVE_WORKERS is %q. The pod needs a node, so it has to be 1 or more", workers)
	}
	s.vars = []string{"-var", "cluster_name=" + cluster, "-var", "worker_nodes=" + workers}
	keep := os.Getenv("LIVE_KEEP") == "1"
	if err = privateDir(s.run); err != nil {
		return err
	}
	results := filepath.Join(s.run, "results.txt")
	if err = os.WriteFile(results, fmt.Appendf(nil, "k0rdent AI Terraform provider, live storage run\ndate:       %s\nendpoint:   %s\nregion:     %s\nproject:    %s\ncluster:    %s, %s worker(s)\nclass:      %s\n\n",
		now(), endpoint, region, project, cluster, workers, cmp.Or(os.Getenv("TF_VAR_storage_class_name"), "the cluster default")), 0o600); err != nil {
		return err
	}
	destroyed := false
	defer func() {
		switch {
		case destroyed:
		case keep:
			o.warn("LIVE_KEEP=1, leaving %s in place. Destroy it with:", cluster)
			o.warn("  TF_CLI_CONFIG_FILE=%s/terraform.rc TF_DATA_DIR=%s/tfdata %s -chdir=%s destroy -var cluster_name=%s -var worker_nodes=%s", s.run, s.run, filepath.Base(s.bin), s.dir, cluster, workers)
			s.record("SKIP", "destroy", "LIVE_KEEP=1")
		default:
			o.step("Cleaning up")
			o.note("attempting a destroy even though the run did not finish")
			if serr := sleep(context.WithoutCancel(ctx), s.pace); serr != nil {
				o.warn("the pause before the cleanup was cut short: %v", serr)
			}
			log := filepath.Join(s.run, "cleanup.txt")
			switch s.destroyAll(log) {
			case 0:
				o.good("destroyed %s", cluster)
				s.record("PASS", "destroy", "on cleanup")
				destroyed = true
			case 1:
				o.good("destroyed %s by a targeted destroy, after the full one failed", cluster)
				s.record("PASS", "destroy", "on cleanup, targeted at the cluster after the full destroy failed, see "+log)
				destroyed = true
			default:
				o.warn("the cleanup destroy FAILED. %s may still exist on %s. See %s", cluster, h, log)
				s.record("FAIL", "destroy", "cleanup destroy failed, "+cluster+" may still exist")
			}
		}
		if destroyed && !keep {
			removeState(s.dir, ".terraform.lock.hcl", filepath.Join(s.run, "tfdata"))
		}
		o.say("\n%sResults: %s%s", o.dim, results, o.rset)
		if err == nil {
			err = stoppedBy(ctx)
		}
	}()

	o.say("%s", o.bold("k0rdent AI Terraform provider, LIVE storage run"))
	o.warn("this creates real resources on %s and destroys them again", h)
	o.note("cluster id: %s", cluster)

	o.step("1/5  Build the provider and fetch the kubernetes provider")
	for _, f := range []string{"terraform.tfstate", "terraform.tfstate.backup"} {
		_ = os.Remove(filepath.Join(s.dir, f))
	}
	if err = s.build(ctx, repo); err != nil {
		return err
	}
	if err = s.init(); err != nil {
		return s.failed("build", "terraform init failed, see "+filepath.Join(s.run, "init.txt"), "%v", err)
	}
	s.record("PASS", "build", "and terraform init")

	o.step("2/5  terraform apply: the cluster, the kubeconfig, the claim and the pod")
	o.note("the claim's create waits for Bound and the pod's for Running")
	if sleep(ctx, s.pace) != nil {
		return nil
	}
	applyOut := filepath.Join(s.run, "apply.txt")
	f, err := os.Create(applyOut) //nolint:gosec // under the run's own directory
	if err != nil {
		return err
	}
	code := s.tf(io.MultiWriter(o.out, f), append([]string{"apply", "-auto-approve", "-input=false", "-no-color"}, s.vars...)...)
	_ = f.Close()
	if code != 0 {
		s.explain(applyOut)
		return s.failed("apply", fmt.Sprintf("terraform apply exit %d, see %s", code, applyOut), "terraform apply failed")
	}
	s.record("PASS", "apply", "cluster "+cluster+", then a claim and a pod through the handed-over kubeconfig")

	o.step("3/5  The claim, as the cluster bound it")
	var out bytes.Buffer
	s.tf(&out, "output", "-no-color", "-json", "claim")
	var claim struct {
		Namespace, Name, Volume string
		StorageClass            string `json:"storage_class"`
	}
	if err = json.Unmarshal(out.Bytes(), &claim); err != nil {
		o.warn("could not read the claim output: %v", err)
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

	o.step("4/5  terraform plan: nothing to change, and both checks hold on a fresh read")
	o.note("this opens the kubeconfig during the plan, with a token minted for it")
	if sleep(ctx, s.pace) != nil {
		return nil
	}
	code, plan := s.toFile("replan.txt", append([]string{"plan", "-detailed-exitcode", "-input=false", "-no-color"}, s.vars...)...)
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

	o.step("5/5  terraform destroy: the pod and the claim, then the cluster")
	if keep {
		o.warn("LIVE_KEEP=1, not destroying %s", cluster)
		s.record("SKIP", "destroy", "LIVE_KEEP=1")
		destroyed = true
		return nil
	}
	if sleep(ctx, s.pace) != nil {
		return nil
	}
	log := filepath.Join(s.run, "destroy.txt")
	switch s.destroyAll(log) {
	case 0:
		o.good("destroyed")
		s.record("PASS", "destroy", "")
	case 1:
		// The cluster is gone, but a full destroy of a healthy run failing is
		// a finding in its own right.
		destroyed = true
		return s.failed("destroy", "the full destroy failed, then a destroy targeted at the cluster removed it, see "+log,
			"the full destroy failed. A targeted destroy removed %s. Full output: %s", cluster, log)
	default:
		return s.failed("destroy", "terraform destroy failed, see "+log, "terraform destroy failed. %s may still exist on %s. Full output: %s", cluster, h, log)
	}
	destroyed = true
	o.step("Results")
	raw := []byte(readText(results))
	o.say("%s", raw)
	if bytes.Contains(raw, []byte("\nFAIL")) {
		return fail("FAIL against %s. See the lines above", h)
	}
	o.say("%s against %s: a claim bound through the cluster's own storage class.\n", o.bold(o.green+"PASS"), h)
	return nil
}

var (
	mockServer = regexp.MustCompile(`mock\.k0rdent\.local|no such host`)
	badCA      = regexp.MustCompile(`(?i)certificate|x509|PEM`)
	unsettled  = regexp.MustCompile(`timeout while waiting for state|context deadline exceeded`)
)

// explain names the deployment gaps a failed apply or plan most often comes
// down to, so a run on the wrong kind of stack says so.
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
