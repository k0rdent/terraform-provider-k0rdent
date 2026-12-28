package realapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

type walkthroughNodes struct {
	dir         string
	runner      *tfRun
	pick        walkthrough.Picks
	seen        map[string]string // Node UID to name
	observation string
	worker      string // one observed worker's name
	updated     bool   // a previously seen worker now has both updated pool sets
	judge       func(plan []byte) error
}

type walkthroughNode struct {
	Metadata struct {
		Name   string            `json:"name"`
		UID    string            `json:"uid"`
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		Taints []walkthroughTaint `json:"taints"`
	} `json:"spec"`
}

const (
	nodesPath     = "/api/v1/nodes"
	nodeLocalStep = fullEverything + "-pool-node-local"
)

var (
	nodeLocalTaint  = walkthroughTaint{Key: "walkthrough.example.com/external", Value: "node-only", Effect: "PreferNoSchedule"}
	errNodeConflict = errors.New("conflict: the Node changed before the taint could be written. Check for controllers updating the Node and rerun the check")
)

func walkthroughClient(environment []string) (*k0rdent.ClientWithResponses, error) {
	vars := make(map[string]string)
	for _, line := range environment {
		k, v, _ := strings.Cut(line, "=")
		vars[k] = v
	}
	cred := k0rdent.NewServiceAccountCredential(vars[envVar("CLIENT_ID")], vars[envVar("CLIENT_SECRET")], nil)
	return client(vars[envVar("ENDPOINT")], cred)
}

func (n *walkthroughNodes) kubeconfig(ctx context.Context, id string) (string, error) {
	api, err := walkthroughClient(n.runner.env)
	if err != nil {
		return "", err
	}
	deadline, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var body []byte
	for {
		body, err = get(deadline, func(ctx context.Context) (*http.Response, error) {
			return api.GetClusterKubeconfig(ctx, n.pick.Region, n.pick.Project, id)
		})
		if err == nil {
			break
		}
		var apiErr *k0rdent.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound || sleep(deadline, 2*time.Second) != nil {
			return "", kubeconfigError(id, err)
		}
	}
	f, err := os.CreateTemp(n.dir, "workload-kubeconfig-")
	if err != nil {
		return "", err
	}
	_, err = f.Write(body)
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func workloadKubectl(ctx context.Context, config, verb, path string, input []byte) ([]byte, error) {
	args := []string{"--kubeconfig=" + config, "--request-timeout=20s", verb, "--raw=" + path}
	if input != nil {
		args = append(args, "-f", "-")
	}
	// #nosec G204 -- Pin checks the kubectl path. Callers use fixed verbs and API paths, with Node names escaped as a single path segment.
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	if err := execpath.Pin(cmd); err != nil {
		return nil, err
	}
	cmd.Stdin = bytes.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, workloadCommandError(verb, exit.Stderr)
		}
		return nil, fmt.Errorf("kubectl %s: %w. Check that kubectl is installed and the workload API is reachable", verb, err)
	}
	return out, nil
}

func kubeconfigError(id string, err error) error {
	var apiErr *k0rdent.APIError
	if errors.As(err, &apiErr) {
		return fail("download workload kubeconfig for %s: HTTP %d. Verify the cluster is active and the service account can read its kubeconfig", id, apiErr.StatusCode)
	}
	return fail("download workload kubeconfig for %s failed. Check gateway reachability and service account credentials", id)
}

func workloadCommandError(verb string, stderr []byte) error {
	// Only report recognized causes. Credential plugins and servers may put
	// arbitrary text, including bearer tokens, on stderr.
	message := strings.ToLower(string(stderr))
	switch {
	case strings.Contains(message, "error from server (conflict)"):
		return errNodeConflict
	case strings.Contains(message, "unauthorized"), strings.Contains(message, "provide credentials"):
		return fail("kubectl %s: Unauthorized. Check that the workload kubeconfig token is valid", verb)
	case strings.Contains(message, "forbidden"):
		return fail("kubectl %s: Forbidden. Check the service account's workload Node RBAC", verb)
	case strings.Contains(message, "notfound"):
		return fail("kubectl %s: NotFound. Check whether the target Node was replaced", verb)
	case strings.Contains(message, "x509"):
		return fail("kubectl %s: x509 certificate error. Check the workload kubeconfig's CA and API address", verb)
	case strings.Contains(message, "connection refused"), strings.Contains(message, "unable to connect"),
		strings.Contains(message, "i/o timeout"), strings.Contains(message, "no such host"), strings.Contains(message, "deadline exceeded"):
		return fail("kubectl %s: unable to connect. Check routing and DNS from the runner to the workload API", verb)
	default:
		return fail("kubectl %s failed. Check the workload API and kubeconfig credential helper", verb)
	}
}

func (n *walkthroughNodes) withConfig(ctx context.Context, id string, use func(string) error) error {
	config, err := n.kubeconfig(ctx, id)
	if err != nil {
		return err
	}
	defer os.Remove(config)
	return use(config)
}

func (n *walkthroughNodes) check(ctx context.Context, id, phase string, pools map[string]*walkthroughPool) error {
	wait, err := seconds("REAL_API_NODE_WAIT", 300)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	return n.withConfig(ctx, id, func(config string) error {
		for {
			// Each update sample compares against the UIDs seen before apply.
			sample := *n
			err := sample.checkList(ctx, config, phase, pools)
			if err == nil && (phase != "update" || sample.updated) {
				*n = sample
				return nil
			}
			if sleep(ctx, 2*time.Second) != nil {
				if err == nil {
					*n = sample
				}
				return err
			}
		}
	})
}

func (n *walkthroughNodes) checkList(ctx context.Context, config, phase string, pools map[string]*walkthroughPool) error {
	raw, err := workloadKubectl(ctx, config, "get", nodesPath, nil)
	if err != nil {
		return err
	}
	var list struct {
		Items []walkthroughNode `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	return n.observeNodes(phase, list.Items, pools)
}

func nodePoolCounts(pools map[string]*walkthroughPool) map[string]int {
	want := map[string]int{}
	for _, pool := range pools {
		if pool.Count > 0 {
			want[pool.Value] = pool.Count
		}
	}
	return want
}

func (n *walkthroughNodes) observeNodes(phase string, items []walkthroughNode, pools map[string]*walkthroughPool) error {
	want := nodePoolCounts(pools)
	counts, seen := map[string]int{}, map[string]string{}
	var worker string
	var unchanged, oldMetadata int
	var updated bool
	for _, node := range items {
		value := node.Metadata.Labels[walkthroughPoolKey]
		if value == "" {
			continue
		}
		uid := node.Metadata.UID
		previouslySeen := n.seen[uid] != ""
		if previouslySeen {
			unchanged++
		}
		role, err := checkNodePool(node, value, want, previouslySeen)
		if err != nil {
			return err
		}
		if role == updatedWorkerPool && value == "worker" {
			oldMetadata++
		}
		if previouslySeen && value == updatedWorkerPool && hasWalkthroughTaint(node, walkthroughPoolTaint(value)) {
			updated = true
		}
		if role != "system" {
			worker = node.Metadata.Name
		}
		counts[role]++
		seen[uid] = node.Metadata.Name
	}
	if !maps.Equal(counts, want) {
		return fail("Node counts by pool label %v, want %v", counts, want)
	}
	n.observation = fmt.Sprintf("%s: %d of %d observed Nodes retained their UID, %d still register the prior worker label", phase, unchanged, len(seen), oldMetadata)
	n.seen, n.worker, n.updated = seen, worker, updated
	return nil
}

func checkNodePool(node walkthroughNode, value string, want map[string]int, previouslySeen bool) (string, error) {
	role := value
	if value == "worker" && want[updatedWorkerPool] > 0 && previouslySeen {
		// An existing Node may keep its original registration metadata.
		role = updatedWorkerPool
	}
	if want[role] == 0 {
		return "", fail("Node %s: unexpected pool label %q", node.Metadata.Name, value)
	}
	wantTaint := walkthroughPoolTaint(value)
	if previouslySeen && role == updatedWorkerPool {
		if hasWalkthroughTaint(node, walkthroughPoolTaint(updatedWorkerPool)) || hasWalkthroughTaint(node, walkthroughPoolTaint("worker")) {
			return role, nil
		}
	} else if hasWalkthroughTaint(node, wantTaint) {
		return role, nil
	}
	return "", fail("Node %s: pool taints %v, want %v", node.Metadata.Name, node.Spec.Taints, wantTaint)
}

func hasWalkthroughTaint(node walkthroughNode, want walkthroughTaint) bool {
	return slices.Contains(node.Spec.Taints, want) && !slices.ContainsFunc(node.Spec.Taints, func(t walkthroughTaint) bool {
		return t.Key == walkthroughPoolKey && t.Effect == want.Effect && t != want
	})
}

func (n *walkthroughNodes) summary() string {
	return fmt.Sprintf("verified labels and taints on Kubernetes Nodes %v (%s)", slices.Sorted(maps.Values(n.seen)), n.observation)
}

func (w walkthroughRun) checkNodeLocalTaint(ctx context.Context, dir, worker string, pool *walkthroughPool, n *walkthroughNodes) error {
	r := w.runner
	cluster, err := readWalkthroughCluster(r, dir, "")
	const plan = "node-local.tfplan"
	defer os.Remove(filepath.Join(dir, plan))
	if err == nil {
		err = n.withNodeLocalTaint(ctx, cluster.ID, func() error {
			return r.step(ctx, nodeLocalStep+"-replan", dir, tfAction{operation: tfPlan, detailed: true, file: plan, judge: n.judge})
		})
	}
	if err == nil {
		cluster, err = readWalkthroughCluster(r, dir, plan)
	}
	if err == nil && !sameTaints(cluster.Pools[worker].Taints, pool.taints()) {
		err = fail("pool %s: effective_taints changed after a Node-local taint: %v", worker, cluster.Pools[worker].Taints)
	}
	if err != nil {
		r.failStep(nodeLocalStep, err)
		return err
	}
	r.passPoolStep(nodeLocalStep, "the Node kept its out-of-band taint and effective_taints kept the platform pool set")
	return nil
}

func (n *walkthroughNodes) withNodeLocalTaint(ctx context.Context, id string, replan func() error) (err error) {
	path := nodesPath + "/" + url.PathEscape(n.worker)
	if editErr := n.editNodeTaint(ctx, id, path, true); editErr != nil {
		return editErr
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		err = errors.Join(err, n.editNodeTaint(cleanup, id, path, false))
	}()
	if planErr := replan(); planErr != nil {
		return planErr
	}
	return n.withConfig(ctx, id, func(config string) error {
		return n.readNodeLocalTaint(ctx, config, path)
	})
}

func (n *walkthroughNodes) readNodeLocalTaint(ctx context.Context, config, path string) error {
	raw, err := workloadKubectl(ctx, config, "get", path, nil)
	if err != nil {
		return err
	}
	var after walkthroughNode
	if err := json.Unmarshal(raw, &after); err != nil {
		return err
	}
	if n.seen[after.Metadata.UID] != n.worker || !slices.Contains(after.Spec.Taints, nodeLocalTaint) {
		return fail("Node %s did not keep the out-of-band taint through the empty plan", n.worker)
	}
	return nil
}

func (n *walkthroughNodes) editNodeTaint(ctx context.Context, id, path string, add bool) error {
	return n.withConfig(ctx, id, func(config string) error {
		var err error
		for range 3 {
			err = editNodeLocalTaint(ctx, config, path, add)
			if !errors.Is(err, errNodeConflict) {
				return err
			}
		}
		return err
	})
}

func editNodeLocalTaint(ctx context.Context, config, path string, add bool) error {
	raw, err := workloadKubectl(ctx, config, "get", path, nil)
	if err != nil {
		return err
	}
	// Keep the Node's resourceVersion and all fields from its GET.
	var node map[string]json.RawMessage
	if err = json.Unmarshal(raw, &node); err != nil {
		return err
	}
	var spec map[string]json.RawMessage
	if err = json.Unmarshal(node["spec"], &spec); err != nil {
		return err
	}
	var taints []json.RawMessage
	if raw := spec["taints"]; raw != nil {
		if err = json.Unmarshal(raw, &taints); err != nil {
			return err
		}
	}
	outside, err := json.Marshal(nodeLocalTaint)
	if err != nil {
		return err
	}
	taints = slices.DeleteFunc(taints, func(raw json.RawMessage) bool {
		var t walkthroughTaint
		return json.Unmarshal(raw, &t) == nil && t == nodeLocalTaint
	})
	if add {
		taints = append(taints, outside)
	}
	spec["taints"], err = json.Marshal(taints)
	if err != nil {
		return err
	}
	node["spec"], err = json.Marshal(spec)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(node)
	if err != nil {
		return err
	}
	_, err = workloadKubectl(ctx, config, "replace", path, payload)
	return err
}
