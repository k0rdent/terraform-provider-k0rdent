package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/kindtarget"
)

func TestPipelineRetryRequiresInPlaceWait(t *testing.T) {
	t.Parallel()
	raw := `{"format_version":"1.2","terraform_version":"1.5.0","prior_state":{"format_version":"1.2","values":{"root_module":{"resources":[{"mode":"managed","type":"k0rdent_kubernetes_cluster","values":{"state":"creating"}}]}}},"resource_changes":[{"mode":"managed","type":"k0rdent_kubernetes_cluster","change":{"actions":["update"],"after_unknown":{"state":true}}}]}`
	var plan tfjson.Plan
	if err := json.Unmarshal([]byte(raw), &plan); err != nil {
		t.Fatal(err)
	}
	p := &pipelineRun{cliRun: &cliRun{t: t}, recorder: &pipelineRecorder{}}
	if !p.retryWaitPlan("creating", &plan) {
		t.Fatal("a regenerated creating plan didn't enter the in-place wait path")
	}
	source, err := os.ReadFile("pipeline_retry_test.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"case \"creating\":\n\t\t\twaited = true\n\t\t\tpipelineRequireRetryWait",
		"\n\t\tp.requireNoWrites(start, label+\" in-place wait\")\n",
	} {
		if !strings.Contains(string(source), want) {
			t.Errorf("creating retry lacks every-run evidence %q", want)
		}
	}
}

func TestPipelineSavedPlanRetryRegeneratesPlan(t *testing.T) {
	oldReal := realAPI
	oldDelay := tokenThrottleRetryDelay
	realAPI = true
	tokenThrottleRetryDelay = 0
	t.Cleanup(func() {
		realAPI = oldReal
		tokenThrottleRetryDelay = oldDelay
	})
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	stub := filepath.Join(dir, "terraform")
	body := `#!/bin/sh
printf '%s\n' "$1" >> "$PIPELINE_RETRY_CALLS"
case "$1" in
apply)
  if [ "$(grep -c '^apply$' "$PIPELINE_RETRY_CALLS")" = 1 ]; then
    printf '%s\n' "couldn't get an access token: 429 Too Many Requests"
    exit 1
  fi
  if ! grep -q '^plan$' "$PIPELINE_RETRY_CALLS"; then
    printf '%s\n' 'stale saved plan'
    exit 2
  fi
  ;;
show)
  printf '%s\n' '{"format_version":"1.2","terraform_version":"1.5.0","prior_state":{"format_version":"1.2","values":{"root_module":{"resources":[{"address":"k0rdent_kubernetes_cluster.test","mode":"managed","type":"k0rdent_kubernetes_cluster","values":{"state":"active"}}]}}},"resource_changes":[{"address":"k0rdent_kubernetes_cluster.test","mode":"managed","type":"k0rdent_kubernetes_cluster","change":{"actions":["no-op"]}}]}'
  ;;
esac
`
	if err := os.WriteFile(stub, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PIPELINE_RETRY_CALLS", calls)
	p := &pipelineRun{cliRun: &cliRun{t: t, terraform: stub, dir: dir}, token: "fixture-token"}
	out, code := p.applySavedPlanUnthrottled("retry", func(plan *tfjson.Plan) {
		if p.retryWaitPlan("regenerated active plan", plan) {
			t.Error("the active regenerated plan was classified with stale creating state")
		}
	})
	if code != 0 {
		t.Fatalf("saved-plan retry exited %d: %s", code, out)
	}
	raw, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(raw))
	if want := []string{"apply", "plan", "show", "apply"}; !slices.Equal(got, want) {
		t.Fatalf("saved-plan retry commands = %v, want %v", got, want)
	}
}

func (p *pipelineRun) timedOutCreate() string {
	p.t.Helper()
	if !realAPI {
		p.addEnv("TF_VAR_display_name", createsSlowly)
	}
	p.addEnv("TF_VAR_create_timeout", realOr("ACC_REAL_PIPELINE_SHORT_TIMEOUT", "1s"))
	p.plan("timeout", 0)
	pipelineRequireWaitFailure(p.t, "timed-out create", p.applyExpect("timeout", 1))
	row := p.observe()
	uid := row.UID
	p.owned[uid] = true
	p.checkState(uid, "creating", true)
	p.requireCreates(1)
	return uid
}

func pipelineRequireWaitFailure(t *testing.T, step, out string) {
	t.Helper()
	mustSay(t, step, out, "Resource postcondition failed", "is still being created", "The cluster isn't active.")
}

func pipelineRequireRetryWait(t *testing.T, label string, plan *tfjson.Plan) {
	t.Helper()
	actions := pipelineActions(plan)
	changes := pipelineManagedChanges(plan)
	valid := len(actions) == 1 && actions[0] == "update" && len(changes) == 1
	var afterUnknown any
	if len(changes) == 1 {
		afterUnknown = changes[0].Change.AfterUnknown
		unknown, ok := afterUnknown.(map[string]any)
		valid = valid && ok && unknown["state"] == true
	}
	if !valid {
		t.Fatalf("%s didn't plan an in-place wait with unknown state: actions = %v, after_unknown = %v",
			label, actions, afterUnknown)
	}
}

func pipelineRefreshedClusterState(t *testing.T, label string, plan *tfjson.Plan) string {
	t.Helper()
	if plan.PriorState == nil || plan.PriorState.Values == nil || plan.PriorState.Values.RootModule == nil {
		t.Fatalf("%s has no refreshed prior state", label)
	}
	var cluster *tfjson.StateResource
	for _, resource := range plan.PriorState.Values.RootModule.Resources {
		if resource.Mode != tfjson.ManagedResourceMode || resource.Type != clusterType {
			continue
		}
		if cluster != nil {
			t.Fatalf("%s refreshed more than one cluster resource", label)
		}
		cluster = resource
	}
	if cluster == nil {
		t.Fatalf("%s has no cluster in its refreshed prior state", label)
	}
	value, ok := cluster.AttributeValues["state"]
	if !ok {
		t.Fatalf("%s refreshed cluster has no state", label)
	}
	state, ok := value.(string)
	if !ok {
		t.Fatalf("%s refreshed cluster state = %v, want a string", label, value)
	}
	return state
}

func (p *pipelineRun) retryWaitPlan(label string, plan *tfjson.Plan) bool {
	p.t.Helper()
	switch state := pipelineRefreshedClusterState(p.t, label, plan); state {
	case "creating":
		pipelineRequireRetryWait(p.t, label, plan)
		return true
	case "active":
		p.requireActions(label, plan)
		return false
	default:
		p.t.Fatalf("%s refresh saw cluster state %q, want %q or %q", label, state, "creating", "active")
		return false
	}
}

func pipelineFinishRetry(t *testing.T, p *pipelineRun, uid string) {
	t.Helper()
	p.checkState(uid, "active", true)
	if got := p.observe().UID; got != uid {
		t.Fatalf("retry changed the platform UID from %s to %s", uid, got)
	}
	out, plan := p.plan("empty", 0, "-detailed-exitcode")
	p.requireActions("empty", plan)
	mustSay(t, "plan after recovery", out, "No changes.")
	p.requireCreates(1)
	p.adopt()
	p.destroy(1, uid)
	p.requireCreates(1)
}

func TestAccPipeline_RetryWhileCreating(t *testing.T) { //nolint:paralleltest // the kind pause scales a shared worker, so this test must run alone
	kind := realAPI && kindtarget.IsLocalPipeline(endpoint, os.Getenv("REAL_API_KUBE_CONTEXT"))
	if !kind {
		t.Parallel()
	}
	p := newPipelineRun(t, "retry-creating", false)
	defer p.verifyBackend()
	var resumeWorker func()
	if kind {
		resumeWorker = pauseKindWorkflowWorker(t)
	}
	uid := p.timedOutCreate()

	deadline := pipelineDeadline(t)
	waited := false
	for attempt := 1; time.Now().Before(deadline); attempt++ {
		label := fmt.Sprintf("retry-%d", attempt)
		if !realAPI && attempt == 1 {
			p.editReads(func(row map[string]any) int {
				row["state"] = "creating"
				return http.StatusOK
			})
		}
		start := p.recorder.mark()
		out, plan := p.plan(label, 0)
		p.editReads(nil)
		state := pipelineRefreshedClusterState(t, label, plan)
		switch state {
		case "creating":
			waited = true
			pipelineRequireRetryWait(t, label, plan)
		case "active":
			p.requireActions(label, plan)
			mustSay(t, "settled retry", out, "No changes.")
		default:
			t.Fatalf("%s refresh saw cluster state %q, want %q or %q", label, state, "creating", "active")
		}
		if kind {
			pipelineRequireRetryExercised(t, waited)
		}

		out, code := p.applySavedPlanUnthrottled(label, func(plan *tfjson.Plan) {
			creating := p.retryWaitPlan(label+" regenerated", plan)
			if kind {
				pipelineRequireRetryExercised(t, creating)
			}
		})
		p.requireNoWrites(start, label+" in-place wait")
		p.t.Logf("terraform apply retry %d\n%s", attempt, out)
		if code != 0 && code != 1 {
			t.Fatalf("terraform apply %s exited %d, want 0 or 1:\n%s", label, code, out)
		}
		p.requireNoManualRecovery("apply "+label, out)
		p.requireCreates(1)
		if code == 0 {
			if kind {
				t.Fatal("the retry settled while the kind workflow worker was paused")
			}
			pipelineRequireRetryExercised(t, waited)
			pipelineFinishRetry(t, p, uid)
			return
		}
		pipelineRequireWaitFailure(t, "timed-out "+label, out)
		p.checkState(uid, "creating", true)
		row := p.observe()
		if row.UID != uid {
			t.Fatalf("timed-out %s changed the platform UID from %s to %s", label, uid, row.UID)
		}
		if kind {
			if row.State != "creating" {
				t.Fatalf("cluster state after %s = %q while the worker was paused, want creating", label, row.State)
			}
			resumeWorker()
			pipelineRequireSettledRetry(t, p, uid)
			pipelineFinishRetry(t, p, uid)
			return
		}
	}
	t.Fatal("the create didn't settle within the retry window")
}

func pipelineRequireRetryExercised(t *testing.T, waited bool) {
	t.Helper()
	if !waited {
		t.Fatal("the cluster settled before a retry, so the in-place wait path wasn't exercised")
	}
}

func pipelineRequireSettledRetry(t *testing.T, p *pipelineRun, uid string) {
	t.Helper()
	settled := p.wait("active")
	if settled.UID != uid {
		t.Fatalf("settled create changed the platform UID from %s to %s", uid, settled.UID)
	}
	out, plan := p.plan("retry", 0)
	p.requireActions("settled retry", plan)
	mustSay(t, "settled retry", out, "No changes.")
	p.apply("retry")
}
