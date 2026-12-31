package acceptance

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/kindtarget"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const (
	kindWorkerDeployment     = "workflow-worker"
	kindWorkerChartReplicas  = "1"
	kindWorkerDeleteTimeout  = "60s"
	kindWorkerRolloutTimeout = "120s"
	kindWorkerResumeTimeout  = 150 * time.Second
)

type kindKubeCommand func(context.Context, ...string) (string, error)

// onLocalKind is whether the tests run against a kind stack on this machine.
func onLocalKind() bool {
	return realAPI && kindtarget.IsLocalPipeline(endpoint, os.Getenv("REAL_API_KUBE_CONTEXT"))
}

// parallelWithoutServers lets a test run beside others on the fake and on kind,
// where its clusters hold no servers. On hardware they take turns.
func parallelWithoutServers(t *testing.T) {
	t.Helper()
	if !realAPI || onLocalKind() {
		t.Parallel()
	}
}

// pauseKindWorkflowWorker holds the mock's one-second create path open. The
// cleanup has its own context because testing cancels t.Context before cleanup.
func pauseKindWorkflowWorker(t *testing.T) func() {
	t.Helper()
	// The release runner starts these tests before the ones it runs together.
	if test, _, _ := strings.Cut(t.Name(), "/"); !slices.Contains(testmatrix.WorkerPauseTests(), test) {
		t.Fatalf("%s pauses the kind workflow worker and isn't in testmatrix.WorkerPauseTests", test)
	}
	resume, pauseErr := pauseWorkflowWorker(t.Context(), os.Getenv("REAL_API_KUBE_CONTEXT"), endpoint, os.Getenv("KIND_NAMESPACE"), runKindKubectl)
	if resume != nil {
		t.Cleanup(func() {
			if err := resume(); err != nil {
				t.Errorf("resume the kind workflow worker during cleanup: %v", err)
			}
		})
	}
	if pauseErr != nil {
		t.Fatalf("pause the kind workflow worker: %v", pauseErr)
	}
	return func() {
		t.Helper()
		if err := resume(); err != nil {
			t.Fatalf("resume the kind workflow worker: %v", err)
		}
	}
}

// pauseWorkflowWorker returns a resume function even when the pause fails after
// reading the replica count. The caller can then register cleanup immediately.
func pauseWorkflowWorker(ctx context.Context, kubeContext, apiEndpoint, namespace string, run kindKubeCommand) (func() error, error) {
	if err := requireLocalKindContext(ctx, kubeContext, apiEndpoint, run); err != nil {
		return nil, err
	}
	args := func(args ...string) []string {
		return append([]string{"--context", kubeContext, "-n", namespace}, args...)
	}
	mode, err := run(ctx, args("get", "configmap/workflow-config", "-o", "jsonpath={.data.MOCK_MODE}")...)
	if err != nil {
		return nil, fmt.Errorf("read the kind workflow worker's mock mode: %w", err)
	}
	if strings.TrimSpace(mode) != "true" {
		return nil, errors.New("the kind workflow worker must explicitly use MOCK_MODE=true")
	}
	replicas, err := run(ctx, args("get", "deployment/"+kindWorkerDeployment, "-o", "jsonpath={.spec.replicas}")...)
	if err != nil {
		return nil, fmt.Errorf("read the original replica count: %w", err)
	}
	replicas = strings.TrimSpace(replicas)
	if n, parseErr := strconv.Atoi(replicas); parseErr != nil || n < 1 {
		return nil, fmt.Errorf("original replica count is %q, want a positive integer", replicas)
	}

	var once sync.Once
	var resumeErr error
	resume := func() error {
		once.Do(func() {
			resumeCtx, cancel := context.WithTimeout(context.Background(), kindWorkerResumeTimeout)
			defer cancel()
			if _, resumeErr = run(resumeCtx, args("scale", "deployment/"+kindWorkerDeployment, "--replicas="+replicas)...); resumeErr != nil {
				resumeErr = fmt.Errorf("restore %s replicas: %w", replicas, resumeErr)
				return
			}
			if _, resumeErr = run(resumeCtx, args("rollout", "status", "deployment/"+kindWorkerDeployment, "--timeout="+kindWorkerRolloutTimeout)...); resumeErr != nil {
				resumeErr = fmt.Errorf("wait for the restored worker to become available: %w", resumeErr)
			}
		})
		return resumeErr
	}

	if _, err = run(ctx, args("scale", "deployment/"+kindWorkerDeployment, "--replicas=0")...); err != nil {
		return resume, fmt.Errorf("scale the worker to zero: %w", err)
	}
	if _, err = run(ctx, args("wait", "--for=delete", "pod", "--selector=app="+kindWorkerDeployment, "--timeout="+kindWorkerDeleteTimeout)...); err != nil &&
		!strings.Contains(err.Error(), "no matching resources found") {
		return resume, fmt.Errorf("wait for the worker pod to stop: %w", err)
	}
	return resume, nil
}

// restoreKindWorkflowWorker recovers a worker left at zero by a killed run.
func restoreKindWorkflowWorker(ctx context.Context, kubeContext, apiEndpoint, namespace string, run kindKubeCommand) (bool, error) {
	if err := requireLocalKindContext(ctx, kubeContext, apiEndpoint, run); err != nil {
		return false, err
	}
	args := func(args ...string) []string {
		return append([]string{"--context", kubeContext, "-n", namespace}, args...)
	}
	replicas, err := run(ctx, args("get", "deployment/"+kindWorkerDeployment, "-o", "jsonpath={.spec.replicas}")...)
	if err != nil {
		return false, fmt.Errorf("read the worker replica count: %w", err)
	}
	replicas = strings.TrimSpace(replicas)
	n, parseErr := strconv.Atoi(replicas)
	if parseErr != nil || n < 0 {
		return false, fmt.Errorf("worker replica count is %q, want a non-negative integer", replicas)
	}
	if n != 0 {
		return false, nil
	}
	if _, err = run(ctx, args("scale", "deployment/"+kindWorkerDeployment, "--replicas="+kindWorkerChartReplicas)...); err != nil {
		return false, fmt.Errorf("restore the chart's %s worker replica: %w", kindWorkerChartReplicas, err)
	}
	if _, err = run(ctx, args("rollout", "status", "deployment/"+kindWorkerDeployment, "--timeout="+kindWorkerRolloutTimeout)...); err != nil {
		return false, fmt.Errorf("wait for the restored worker to become available: %w", err)
	}
	return true, nil
}

func requireLocalKindContext(ctx context.Context, kubeContext, apiEndpoint string, run kindKubeCommand) error {
	if err := requireLocalKind(kubeContext, apiEndpoint); err != nil {
		return err
	}
	server, err := run(ctx, "config", "view", "--minify", "--context", kubeContext, "-o", "jsonpath={.clusters[0].cluster.server}")
	if err != nil {
		return fmt.Errorf("read the kind context's cluster server: %w", err)
	}
	return requireLoopbackURL("cluster server", strings.TrimSpace(server))
}

func requireLocalKind(kubeContext, apiEndpoint string) error {
	if !strings.HasPrefix(kubeContext, "kind-") {
		return fmt.Errorf("kube context %q doesn't have the kind- prefix", kubeContext)
	}
	return requireLoopbackURL("API endpoint", apiEndpoint)
}

func requireLoopbackURL(name, rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("%s %q isn't a valid URL", name, rawURL)
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("%s host %q isn't loopback", name, host)
}

func runKindKubectl(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func TestPauseWorkflowWorkerResumeRestoresOnce(t *testing.T) {
	t.Parallel()
	var commands []string
	run := func(_ context.Context, args ...string) (string, error) {
		commands = append(commands, strings.Join(args, " "))
		if args[0] == "config" {
			return "https://127.0.0.1:6443\n", nil
		}
		switch args[5] {
		case "configmap/workflow-config":
			return "true\n", nil
		case "deployment/workflow-worker":
			return "2\n", nil
		}
		return "", nil
	}
	resume, err := pauseWorkflowWorker(context.Background(), "kind-k0rdent-rc5", "http://localhost:14000", "test-namespace", run)
	if err != nil {
		t.Fatalf("pause a guarded kind stack: %v", err)
	}
	if len(commands) != 5 {
		t.Fatalf("pause ran %d kubectl commands, want 5: %v", len(commands), commands)
	}
	if err = resume(); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if err = resume(); err != nil {
		t.Fatalf("resume a second time: %v", err)
	}
	if len(commands) != 7 {
		t.Fatalf("two resumes ran %d total kubectl commands, want 7: %v", len(commands), commands)
	}
	if !strings.Contains(commands[5], "scale deployment/workflow-worker --replicas=2") {
		t.Fatalf("resume command %q didn't restore the original two replicas", commands[5])
	}
	if !strings.Contains(commands[6], "rollout status deployment/workflow-worker") {
		t.Fatalf("resume command %q didn't wait for availability", commands[6])
	}
}

func TestPauseWorkflowWorkerGuardRunsBeforeScale(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		kubeContext string
		endpoint    string
		server      string
		wantCalls   int
	}{
		{name: "non-kind context", kubeContext: "production", endpoint: "http://127.0.0.1:14000"},
		{name: "non-loopback endpoint", kubeContext: "kind-k0rdent-rc5", endpoint: "https://api.example.com"},
		{name: "remote context server", kubeContext: "kind-x", endpoint: "http://127.0.0.1:14000", server: "https://api.example.com", wantCalls: 1},
		{name: "mock mode off", kubeContext: "kind-x", endpoint: "http://127.0.0.1:14000", server: "https://127.0.0.1:6443", wantCalls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls []string
			resume, err := pauseWorkflowWorker(context.Background(), tc.kubeContext, tc.endpoint, "test-namespace", func(_ context.Context, args ...string) (string, error) {
				calls = append(calls, strings.Join(args, " "))
				if args[0] == "config" {
					return tc.server, nil
				}
				return "false", nil
			})
			if err == nil {
				t.Fatal("an unsafe stack was accepted")
			}
			if resume != nil {
				t.Fatal("an unsafe stack returned a resume function")
			}
			if len(calls) != tc.wantCalls {
				t.Fatalf("kubectl ran %d times before the guard refused the stack, want %d: %v", len(calls), tc.wantCalls, calls)
			}
			for _, call := range calls {
				if strings.Contains(call, "scale deployment/workflow-worker") {
					t.Fatalf("the guard allowed a scale command: %q", call)
				}
			}
		})
	}
}

func TestRestoreKindWorkflowWorkerFromZero(t *testing.T) {
	t.Parallel()
	var commands []string
	run := func(_ context.Context, args ...string) (string, error) {
		commands = append(commands, strings.Join(args, " "))
		if args[0] == "config" {
			return "https://127.0.0.1:6443\n", nil
		}
		if args[4] == "get" {
			return "0\n", nil
		}
		return "", nil
	}
	restored, err := restoreKindWorkflowWorker(context.Background(), "kind-k0rdent-rc5", "http://localhost:14000", "test-namespace", run)
	if err != nil {
		t.Fatalf("restore a worker left at zero: %v", err)
	}
	if !restored {
		t.Fatal("a worker at zero wasn't restored")
	}
	want := []string{
		"config view --minify --context kind-k0rdent-rc5 -o jsonpath={.clusters[0].cluster.server}",
		"--context kind-k0rdent-rc5 -n test-namespace get deployment/workflow-worker -o jsonpath={.spec.replicas}",
		"--context kind-k0rdent-rc5 -n test-namespace scale deployment/workflow-worker --replicas=1",
		"--context kind-k0rdent-rc5 -n test-namespace rollout status deployment/workflow-worker --timeout=120s",
	}
	if !slices.Equal(commands, want) {
		t.Fatalf("restore commands = %v, want %v", commands, want)
	}
}

func TestPauseWorkflowWorkerWaitAllowsPodsAlreadyGone(t *testing.T) {
	t.Parallel()
	run := func(_ context.Context, args ...string) (string, error) {
		if args[0] == "config" {
			return "https://127.0.0.1:6443\n", nil
		}
		switch args[4] {
		case "get":
			if args[5] == "configmap/workflow-config" {
				return "true", nil
			}
			return "1\n", nil
		case "wait":
			return "", errors.New("kubectl wait: exit status 1: error: no matching resources found")
		default:
			return "", nil
		}
	}
	resume, err := pauseWorkflowWorker(context.Background(), "kind-k0rdent-rc5", "http://localhost:14000", "test-namespace", run)
	if err != nil {
		t.Fatalf("pause with worker pods already gone: %v", err)
	}
	if resume == nil {
		t.Fatal("a successful pause returned no resume function")
	}
}
