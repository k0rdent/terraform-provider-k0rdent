//go:build unix

package acceptance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

type interruptedPostCase struct {
	name, address, api, collection, parent, config string
	cleanup                                        func(*testing.T)
}

// interruptedPostCases is one create of each kind under an ID the
// configuration sets, with no create token to find it by later.
func interruptedPostCases(tag string) []interruptedPostCase {
	cluster := "acc-post-" + tag
	cases := []interruptedPostCase{{
		cleanup: func(t *testing.T) { cancelAndRemoveFromFake(t, cluster) },
		name:    "cluster", address: clusterAddr, api: clusterAPIPath(cluster), collection: clusterCollection,
		config: claimClusterConfig("test", cluster, createsSlowly, 2, ""),
	}}
	group := "acc-post-" + tag + "-group"
	groups := generatedProjectPath + accProject + "/compute/instance-groups"
	cases = append(cases, interruptedPostCase{name: "instance-group", address: instanceGroupType + ".test",
		api: groups + "/" + group, collection: groups, config: instanceGroupConfig(group, 1),
		cleanup: func(t *testing.T) { removeSettledFixture(t, groups+"/"+group) }})
	for _, tc := range generatedCreateCases() {
		// Each run needs a parent of its own.
		rename := func(s string) string { return strings.ReplaceAll(s, "acc-derived-", "acc-post-"+tag+"-") }
		id := "acc-post-" + tag + "-" + tc.name
		collection := rename(tc.collection)
		api, parent := collection+"/"+id, rename(tc.parentID)
		cleanup := func(t *testing.T) {
			removeSettledFixture(t, api)
			switch {
			case tc.resource == peeringType:
				cancelAndRemoveFromFake(t, parent)
			case parent != "":
				removeSettledFixture(t, parent)
			}
		}
		cases = append(cases, interruptedPostCase{
			name: tc.name, address: tc.resource + ".test", api: api, collection: collection, parent: rename(tc.parent),
			cleanup: cleanup,
			config:  generatedCreateConfig(tc.resource, id, fmt.Sprintf("  id = %q\n", id)+rename(tc.fields), false),
		})
	}
	return cases
}

// removeSettledFixture deletes api once reads show it finished creating, since
// the platform refuses to delete some kinds before that.
func removeSettledFixture(t *testing.T, api string) {
	t.Helper()
	testwait.Retry(context.Background(), 20, 0, func(int) (bool, time.Duration) {
		_, body, err := readFake(api)
		return err != nil || !strings.Contains(string(body), `"state":"creating"`), 0
	})
	removeGeneratedCreateFixture(t, api)
}

type interruptedPost struct {
	c        *cliRun
	recorder *pipelineRecorder
	gate     *pipelineResponseGate
	pid      int
	signal   func(syscall.Signal)
	done     <-chan string
}

// holdPost applies tc until the platform has made the object and its answer
// is held.
func holdPost(t *testing.T, tc interruptedPostCase) interruptedPost {
	t.Helper()
	c := newCLIRun(t) // It skips without TF_ACC, when there's nothing to clean up.
	t.Cleanup(func() { tc.cleanup(t) })
	p := interruptedPost{c: c, recorder: newPipelineRecorder(t, endpoint)}
	p.c.addEnv(provider.EnvVar("ENDPOINT"), p.recorder.endpoint)
	if tc.parent != "" {
		p.c.write(tc.parent)
		p.c.must("apply", "-auto-approve")
	}
	p.c.write(tc.parent + tc.config)
	p.gate = p.recorder.holdAcceptedWrite(t, http.MethodPost, tc.collection)
	p.start(t)
	select {
	case <-p.gate.accepted:
	case out := <-p.done:
		t.Fatalf("the apply ended before its create was sent:\n%s", out)
	case <-time.After(time.Minute):
		t.Fatal("the create was never sent")
	}
	return p
}

// start runs the apply in a separate process group. A terminal's Ctrl-C,
// timeout(1), and systemd can signal the entire group, including the provider.
// With a saved plan it applies that one.
func (p *interruptedPost) start(t *testing.T, saved ...string) {
	t.Helper()
	args := []string{"apply", "-auto-approve", "-no-color"}
	if len(saved) != 0 {
		args = append([]string{"apply", "-input=false", "-no-color"}, saved...)
	}
	cmd := p.c.command(args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	// A provider that outlives a killed CLI keeps the output open.
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p.pid = cmd.Process.Pid
	p.signal = func(sig syscall.Signal) {
		if err := syscall.Kill(-p.pid, sig); err != nil {
			t.Errorf("%s to the apply's process group: %v", sig, err)
		}
	}
	done := make(chan string, 1)
	go func() {
		err := cmd.Wait()
		done <- fmt.Sprintf("%s\n%v", out.String(), err)
	}()
	p.done = done
}

// stopsWithin gives the interrupt time to reach the provider, and reports
// whether the apply ended in it.
func (p interruptedPost) stopsWithin(limit time.Duration) bool {
	return testwait.Within(context.Background(), limit, 20*time.Millisecond, func(context.Context) bool { return len(p.done) > 0 })
}

func (p interruptedPost) creates(collection string) int {
	count := 0
	for _, row := range p.recorder.snapshot() {
		if row.method == http.MethodPost && row.path == collection {
			count++
		}
	}
	return count
}

func (p interruptedPost) rows(t *testing.T) []string {
	t.Helper()
	return strings.Fields(p.c.must("state", "list"))
}

// TestAccCreate_InterruptedPostKeepsTheAnsweredObject sends Ctrl-C or SIGTERM
// once while apply waits for a create response. The response includes the
// object's UID, so Terraform keeps the row and the next apply completes the
// create.
func TestAccCreate_InterruptedPostKeepsTheAnsweredObject(t *testing.T) {
	fakeOnly(t, "it holds the fake's answer to a create")
	t.Parallel()
	for tag, sig := range map[string]syscall.Signal{"kept": syscall.SIGINT, "term": syscall.SIGTERM} {
		for _, tc := range interruptedPostCases(tag) {
			t.Run(tag+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				p := holdPost(t, tc)
				p.signal(sig)
				p.stopsWithin(time.Second)
				close(p.gate.release)
				p.requireRecovered(t, <-p.done, tc)
			})
		}
	}
}

// One SIGTERM to the run while several creates wait for the platform. Each
// has its UID, so every row is kept and the next apply finishes them all.
func TestAccCreate_SIGTERMKeepsEveryWaitingCreate(t *testing.T) {
	fakeOnly(t, "it holds the fake's objects in creating")
	t.Parallel()
	var cases []interruptedPostCase
	config := ""
	for _, tc := range interruptedPostCases("waiting") {
		if tc.name == "cluster" || tc.name == "instance-group" || tc.name == "file-store" {
			cases = append(cases, tc)
			config += tc.config
		}
	}
	p := interruptedPost{c: newCLIRun(t), recorder: newPipelineRecorder(t, endpoint)}
	p.c.addEnv(provider.EnvVar("ENDPOINT"), p.recorder.endpoint)
	for _, tc := range cases {
		t.Cleanup(func() { tc.cleanup(t) })
	}
	p.c.write(config)
	waiting := make(chan string, 1024)
	p.recorder.setResponseEdit(func(resp *http.Response) error {
		for _, tc := range cases {
			if pipelineResponseIs(resp, http.MethodGet, tc.api, http.StatusOK) {
				waiting <- tc.api
				return editPipelineResponseBody(resp, func(row map[string]any) { row["state"] = "creating" })
			}
		}
		return nil
	})
	p.start(t)
	seen := map[string]bool{}
	for len(seen) < len(cases) {
		select {
		case api := <-waiting:
			seen[api] = true
		case out := <-p.done:
			t.Fatalf("the apply ended before every create waited:\n%s", out)
		}
	}
	p.signal(syscall.SIGTERM)
	out := <-p.done
	p.recorder.setResponseEdit(nil)
	p.requireRecovered(t, out, cases...)
}

// requireRecovered checks that the interrupted apply recorded every object,
// that the next apply finishes without issuing another create, and that destroy
// removes all the objects.
func (p interruptedPost) requireRecovered(t *testing.T, out string, cases ...interruptedPostCase) {
	t.Helper()
	uids := map[string]string{}
	rows := p.rows(t)
	for _, tc := range cases {
		uids[tc.api] = liveFakeUID(t, tc.api)
		if !slices.Contains(rows, tc.address) {
			t.Fatalf("one signal during the create left %s with no state row:\n%s", tc.api, out)
		}
		requireUntaintedUID(t, p.c, tc.address, uids[tc.api])
	}
	p.c.must("apply", "-auto-approve")
	for _, tc := range cases {
		if got := liveFakeUID(t, tc.api); got != uids[tc.api] {
			t.Errorf("the next apply left UID %s, want %s", got, uids[tc.api])
		}
		if n := p.creates(tc.collection); n != 1 {
			t.Errorf("sent %d creates to %s, want 1", n, tc.collection)
		}
	}
	if out, code := p.c.runCode("plan", "-detailed-exitcode"); code != 0 {
		t.Errorf("the plan after recovery exited %d:\n%s", code, out)
	}
	p.c.must("destroy", "-auto-approve")
	for _, tc := range cases {
		if status, _, err := readFakeStore(tc.api); err != nil || status != http.StatusNotFound {
			t.Errorf("%s is still on the platform after the destroy: %d %v", tc.api, status, err)
		}
	}
}

// TestAccCreate_ProviderEndsWithAKilledCLI checks that the provider exits on
// its own when the CLI is killed, even if the provider received SIGTERM
// earlier.
func TestAccCreate_ProviderEndsWithAKilledCLI(t *testing.T) {
	fakeOnly(t, "it holds the fake's answer to a create")
	t.Parallel()
	for _, tag := range []string{"killed", "sigterm-killed"} {
		t.Run(tag, func(t *testing.T) {
			t.Parallel()
			p := holdPost(t, interruptedPostCases(tag)[0])
			release := sync.OnceFunc(func() { close(p.gate.release) })
			defer release()
			t.Cleanup(func() {
				if err := killInterruptedReplacementProcessGroup(p.pid); err != nil {
					t.Error(err)
				}
			})
			if members, err := interruptedReplacementProcessGroupPIDs(p.pid); err != nil || len(members) < 2 {
				t.Fatalf("the apply's process group is %v, want the CLI and its provider: %v", members, err)
			}
			if tag == "sigterm-killed" {
				p.signal(syscall.SIGTERM)
			}
			if err := syscall.Kill(p.pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			<-p.done
			if tag == "killed" {
				// Without a signal, the provider still waits a few seconds for the
				// answer to the create it sent.
				release()
			}
			requireInterruptedReplacementProcessGroupGone(t, p.pid, interruptedReplacementProcessGroupPIDs)
		})
	}
}

func requireUntaintedUID(t *testing.T, c *cliRun, address, uid string) {
	t.Helper()
	var state struct {
		Resources []struct {
			Type, Name string
			Instances  []struct {
				Status     string
				Attributes struct{ UID string }
				// Private is a JSON object of base64 values.
				Private []byte
			}
		}
	}
	if err := json.Unmarshal([]byte(c.must("state", "pull")), &state); err != nil {
		t.Fatal(err)
	}
	for _, r := range state.Resources {
		if r.Type+"."+r.Name != address {
			continue
		}
		row := r.Instances[0]
		if row.Status == "tainted" {
			t.Errorf("%s is tainted", address)
		}
		held := row.Attributes.UID == uid
		var private map[string][]byte
		if len(row.Private) > 0 {
			if err := json.Unmarshal(row.Private, &private); err != nil {
				t.Fatal(err)
			}
		}
		for _, value := range private {
			held = held || strings.Contains(string(value), uid)
		}
		if !held {
			t.Errorf("%s doesn't record UID %s", address, uid)
		}
	}
}

// The wait for the answer is short. If it runs out, the apply reads the object
// back once, records it, and sends no other create.
func TestAccCreate_InterruptedPostStopsWithoutAnAnswer(t *testing.T) {
	fakeOnly(t, "it holds the fake's answer to a create")
	t.Parallel()
	for _, tc := range interruptedPostCases("silent") {
		if tc.name != "cluster" && tc.name != "network" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := holdPost(t, tc)
			p.signal(syscall.SIGINT)
			interrupted := time.Now()
			out := <-p.done
			took := time.Since(interrupted)
			close(p.gate.release)
			if took > 7*time.Second {
				t.Errorf("the apply took %s to stop. A CI cancel allows 7.5 seconds", took)
			}
			mustSay(t, "interrupted apply", out, "The "+tc.name+" was created, though the create did not say so")
			if got, want := p.c.heldUID(tc.address), fakeUID(t, tc.api); got != want {
				t.Errorf("the row holds UID %q, want %q", got, want)
			}
			if n := p.creates(tc.collection); n != 1 {
				t.Errorf("sent %d creates, want 1", n)
			}
		})
	}
}

// A second Ctrl-C doesn't wait for the answer. OpenTofu 1.13 starts another
// reader of its interrupts in apply, which takes one of the first two, so it
// stops on the third.
func TestAccCreate_SecondInterruptStopsAtOnce(t *testing.T) {
	fakeOnly(t, "it holds the fake's answer to a create")
	t.Parallel()
	tc := interruptedPostCases("twice")[0]
	p := holdPost(t, tc)
	p.signal(syscall.SIGINT)
	if p.stopsWithin(500 * time.Millisecond) {
		t.Fatal("the first interrupt didn't wait for the answer")
	}
	p.signal(syscall.SIGINT)
	again := time.Now()
	if underOpenTofu(t) && !p.stopsWithin(time.Second) {
		p.signal(syscall.SIGINT)
		again = time.Now()
	}
	out := <-p.done
	close(p.gate.release)
	if took := time.Since(again); took > 2*time.Second {
		t.Errorf("the last interrupt took %s to stop the apply:\n%s", took, out)
	}
}

// The platform picks a subscription's ID, so only the answer to its create
// can name it. State holds no UID for one either.
func TestAccCreate_InterruptedPostKeepsTheWebhookSubscription(t *testing.T) {
	fakeOnly(t, "it holds the fake's answer to a create")
	t.Parallel()
	address := webhookType + ".test"
	p := holdPost(t, interruptedPostCase{
		cleanup: func(*testing.T) {}, name: "webhook-subscription", address: address, collection: generatedWebhooks,
		config: webhookWithoutSecret("acc-post-kept", "  secret_wo = \"0123456789abcdef0123456789abcdef\"\n  secret_wo_version = 1\n"),
	})
	p.c.destroyOnCleanup()
	p.signal(syscall.SIGINT)
	p.stopsWithin(time.Second)
	close(p.gate.release)
	out := <-p.done
	if !slices.Contains(p.rows(t), address) {
		t.Fatalf("one interrupt during the create left the subscription with no state row:\n%s", out)
	}
	made := p.c.cliInstance(address)
	if made.Status == "tainted" {
		t.Errorf("the interrupt tainted the subscription, so the next apply would replace it:\n%s", out)
	}
	if status, body, err := readFake(generatedWebhooks); err != nil || status != http.StatusOK || !strings.Contains(string(body), made.Attributes.ID) {
		t.Errorf("the platform doesn't list %q: %d %v", made.Attributes.ID, status, err)
	}
	p.c.must("apply", "-auto-approve")
	if got := p.c.cliInstance(address).Attributes.ID; got != made.Attributes.ID {
		t.Errorf("the next apply left ID %s, want %s", got, made.Attributes.ID)
	}
	if n := p.creates(generatedWebhooks); n != 1 {
		t.Errorf("sent %d creates, want 1", n)
	}
	p.c.must("plan", "-detailed-exitcode")
	p.c.must("destroy", "-auto-approve")
}
