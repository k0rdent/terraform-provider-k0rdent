package realapi

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sync"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const (
	commandLimitVariable = "REAL_API_COMMAND_LIMIT"
	killGraceVariable    = "REAL_API_KILL_GRACE"
)

// operationWindow is how long the examples let one create, update, or delete
// take. A run gives every resource at least that, also the ones with no
// timeouts of their own.
const operationWindow = 3 * time.Hour

func operationLimit() string {
	set := getenv("OPERATION_TIMEOUT")
	if limit, err := time.ParseDuration(set); set == "" || err == nil && limit < operationWindow {
		return "3h"
	}
	return set
}

func pollInterval() string {
	def := provider.DefaultPollInterval.String()
	if os.Getenv("REAL_API_HARDWARE_TEST_LOOPBACK") == "1" {
		return cmp.Or(getenv("POLL_INTERVAL"), def)
	}
	return def
}

func operationDuration() time.Duration {
	window, err := time.ParseDuration(operationLimit())
	if err != nil {
		return operationWindow
	}
	return window
}

func checkHardwareCommandLimit() error {
	least := 3 * operationDuration()
	limit, err := seconds(commandLimitVariable, int(least/time.Second))
	if err != nil {
		return err
	}
	if value := os.Getenv(commandLimitVariable); value != "" && limit < least {
		return fail("%s is %q, want at least %d seconds for hardware", commandLimitVariable, value, (least+time.Second-1)/time.Second)
	}
	return nil
}

// HardwareUpgradeTimeout is the cluster update timeout used by the hardware
// walkthrough and the release sweep waiting for its interrupted upgrade.
func HardwareUpgradeTimeout() time.Duration { return operationDuration() }

// commandLimit is how long one Terraform command may run, and how long it has
// to stop by itself after an interrupt.
type commandLimit struct{ run, grace time.Duration }

// before shortens the limit so that the command ends by a deadline.
func (l commandLimit) before(deadline time.Time) commandLimit {
	if !deadline.IsZero() {
		l.run = max(0, min(l.run, time.Until(deadline)))
	}
	return l
}

// limitFor sets the default apply and destroy timeout to three full operation
// windows. Without a deadline, a stalled command could hold the run's servers
// and lock indefinitely.
func limitFor(operation tfOperation) (commandLimit, error) {
	window := operationDuration()
	limit := 10 * time.Minute
	switch operation {
	case tfApply, tfDestroy:
		limit = 3 * window
	case tfPlan, tfImport, tfInit:
		limit = time.Hour
	}
	limit, err := seconds(commandLimitVariable, int(limit/time.Second))
	if err != nil {
		return commandLimit{run: 3 * window, grace: 10 * time.Minute}, err
	}
	grace, err := seconds(killGraceVariable, 600)
	return commandLimit{run: limit, grace: grace}, err
}

func (r *tfRun) stepLimit(operation tfOperation, dir string) (commandLimit, error) {
	limit, err := limitFor(operation)
	if !r.hardware || (operation != tfApply && operation != tfDestroy) {
		return limit, err
	}
	chain := 3
	if operation == tfDestroy {
		raw, readErr := readTreeFile(dir, terraformStateFile)
		chain = 4
		if readErr == nil {
			chain = max(3, deleteChain(raw))
		}
	}
	limit.run = max(limit.run, time.Duration(chain)*operationDuration()+30*time.Minute)
	return limit, err
}

type stateFile struct {
	Version   int
	Resources []struct {
		Module, Mode, Type, Name string
		Instances                []struct{ Dependencies []string }
	}
}

func readStateFile(raw []byte) (stateFile, bool) {
	var state stateFile
	if err := json.Unmarshal(raw, &state); err != nil || state.Version != 4 || state.Resources == nil {
		return state, false
	}
	for _, resource := range state.Resources {
		if (resource.Mode != "managed" && resource.Mode != "data") || resource.Type == "" || resource.Name == "" || resource.Instances == nil {
			return state, false
		}
	}
	return state, true
}

func stateReadable(dir string) bool {
	raw, err := readTreeFile(dir, terraformStateFile)
	if err != nil {
		return false
	}
	_, ok := readStateFile(raw)
	return ok
}

// mayHoldServers reports whether the state in dir could contain a managed
// cluster or instance group. It treats unreadable state as potentially holding
// servers.
func mayHoldServers(dir string) bool {
	raw, err := readTreeFile(dir, terraformStateFile)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	state, ok := readStateFile(raw)
	if err != nil || !ok {
		return true
	}
	for _, r := range state.Resources {
		if r.Mode == "managed" && (r.Type == resourceName("kubernetes_cluster") || r.Type == resourceName("instance_group")) {
			return true
		}
	}
	return false
}

var instanceKey = regexp.MustCompile(`\[(?:[0-9]+|"(?:[^"\\]|\\.)*")\]`)

func deleteChain(raw []byte) int {
	state, ok := readStateFile(raw)
	if !ok {
		return 4
	}
	links := map[string][]string{}
	for _, resource := range state.Resources {
		if resource.Mode != "managed" || resource.Type == "terraform_data" || len(resource.Instances) == 0 {
			continue
		}
		address := resource.Type + "." + resource.Name
		if resource.Module != "" {
			address = instanceKey.ReplaceAllString(resource.Module, "") + "." + address
		}
		deps := links[address]
		for _, instance := range resource.Instances {
			for _, dependency := range instance.Dependencies {
				deps = append(deps, instanceKey.ReplaceAllString(dependency, ""))
			}
		}
		links[address] = deps
	}
	longest := 0
	lengths := map[string]int{}
	for address := range links {
		length := chainLength(address, links, lengths)
		if length < 0 {
			return 4
		}
		longest = max(longest, length)
	}
	return longest
}

func chainLength(address string, links map[string][]string, lengths map[string]int) int {
	if n, seen := lengths[address]; seen {
		return n
	}
	deps, managed := links[address]
	if !managed {
		return 0
	}
	lengths[address] = -1
	longest := 1
	for _, dep := range deps {
		n := chainLength(dep, links, lengths)
		if n < 0 {
			return n
		}
		longest = max(longest, n+1)
	}
	lengths[address] = longest
	return longest
}

// supervised is a started command with a limit. done gives its end once.
type supervised struct {
	done      chan error
	quit      chan struct{}
	watched   chan struct{} // closed when the watcher has ended
	interrupt func()
}

// stop ends the watcher of a finished command. Nothing is printed after it returns.
func (s *supervised) stop() {
	close(s.quit)
	<-s.watched
}

// supervise waits for Terraform. It interrupts Terraform if the command times
// out or the recorder can't log a create. This gives Terraform a chance to save
// state. If Terraform doesn't exit, supervise kills it and its children.
// Terraform gets one interrupt, whoever asks, since a second can lose state.
func supervise(cmd *exec.Cmd, limit commandLimit, lost <-chan struct{}, warn func(string, ...any)) *supervised {
	s := &supervised{done: make(chan error, 1), quit: make(chan struct{}), watched: make(chan struct{})}
	s.interrupt = sync.OnceFunc(func() {
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			warn("could not interrupt Terraform: %v", err)
		}
	})
	ended, overdue := make(chan struct{}), make(chan struct{})
	// Wait must return after the kill even if a child keeps the output stream open.
	cmd.WaitDelay = limit.grace
	go func() {
		err := cmd.Wait()
		close(ended)
		select {
		case <-overdue:
			err = fmt.Errorf("stopped after its limit of %s: %w", took(limit.run), errOr(err))
		default:
		}
		s.done <- err
	}()
	go func() {
		defer close(s.watched)
		s.watch(cmd, limit, ended, lost, overdue, warn)
	}()
	return s
}

// watch interrupts a command that is over its limit or whose creates can't be
// recorded, and kills it if it goes on.
func (s *supervised) watch(cmd *exec.Cmd, limit commandLimit, ended, lost <-chan struct{}, overdue chan<- struct{}, warn func(string, ...any)) {
	timer := time.NewTimer(limit.run)
	defer timer.Stop()
	late := false
	select {
	case <-ended:
		return
	case <-s.quit:
		return
	case <-lost:
	case <-timer.C:
		late = true
	}
	// The recorder closes after each command, so lost can be ready beside ended.
	select {
	case <-ended:
		return
	default:
	}
	if late {
		close(overdue)
		warn("still running after %s, its limit. Interrupting it, and killing it in %s if it goes on", took(limit.run), took(limit.grace))
	}
	s.interrupt()
	timer.Reset(limit.grace)
	select {
	case <-ended:
	case <-timer.C:
		if err := killProcess(cmd); err != nil {
			warn("could not kill it: %v", err)
		}
	}
}

func errOr(err error) error {
	if err == nil {
		return fail("it ended by itself after the interrupt")
	}
	return err
}
