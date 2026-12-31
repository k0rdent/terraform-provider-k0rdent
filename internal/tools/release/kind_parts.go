package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

// kindReleaseStacks lists the env files of the kind stacks a release run may
// use, separated by spaces. A stack runs one part of the checks at a time.
const kindReleaseStacks = "KIND_RELEASE_STACKS"

const kindPartCommand = "kind-part"

// kindPartVerify, stepUpgrade, and stepPipeline are the parts of the kind
// release. Each starts with an empty stack and cleans up its resources. The
// parts can run in any order on stacks that meet the release requirements.
const kindPartVerify = "verify"

// kindPartNames is in order of length, longest first, so that the last parts to
// start are short.
var kindPartNames = []string{kindPartVerify, stepPipeline, stepUpgrade}

func kindParts(clis []string) []releaseStep {
	var parts []releaseStep
	for _, name := range kindPartNames {
		for _, cli := range clis {
			parts = append(parts, releaseStep{cli, name})
		}
	}
	return parts
}

// kindPartGrace lets an interrupted part stop its own steps and remove its
// fixture before it's killed.
const kindPartGrace = kindFixtureCleanupTimeout + 2*time.Minute

const kindPartReceiptFile = "part.json"

// kindPartReceipt says that one part passed, and for which source and API.
type kindPartReceipt struct {
	releaseStep
	GoVersion  string `json:"go_version"`
	Tree       string `json:"tree"`
	Source     string `json:"source"`
	APIVersion string `json:"api_version"`
}

func (r *releaseReceipt) kindPart(part releaseStep) kindPartReceipt {
	return kindPartReceipt{releaseStep: part, GoVersion: r.GoVersion, Tree: r.Tree, Source: r.Source, APIVersion: r.APIVersion}
}

// addKindParts turns the parts into the receipt's steps. It refuses unless
// every part passed on every CLI, for this source and one API version.
func (r *releaseReceipt) addKindParts(clis, pipeline []string, passed []kindPartReceipt) error {
	for _, part := range kindParts(clis) {
		if n := countKindPart(passed, r.kindPart(part)); n != 1 {
			return fmt.Errorf("kind %s %s has %d receipts for tree %s, %s and API %s, want one", part.CLI, part.Step, n, r.Tree, r.GoVersion, r.APIVersion)
		}
	}
	for _, step := range kindRunSteps(clis) {
		r.Steps = append(r.Steps, releaseProofRow{releaseStep: step, Status: proofPassed})
		// A passed pipeline has checked every case in its logs.
		if step.Step == stepPipeline {
			for _, check := range provenSecondProjectChecks(pipeline) {
				r.SecondProject = append(r.SecondProject, releaseStep{step.CLI, check})
			}
			for _, failedCreate := range kindFailedCreateSteps(step.CLI) {
				r.Steps = append(r.Steps, releaseProofRow{releaseStep: failedCreate, Status: proofPassed})
			}
		}
	}
	return nil
}

func countKindPart(passed []kindPartReceipt, want kindPartReceipt) int {
	n := 0
	for _, got := range passed {
		if got == want {
			n++
		}
	}
	return n
}

type kindStack struct {
	file string
	do   env
}

// kindPartRunner runs one part on one stack and returns its receipt.
type kindPartRunner func(ctx context.Context, stack int, part releaseStep) (kindPartReceipt, error)

// readKindStacks adds each stack's settings to a copy of the caller's.
func readKindStacks(e env) ([]kindStack, error) {
	var stacks []kindStack
	owner := map[string]string{}
	for _, file := range strings.Fields(e[kindReleaseStacks]) {
		body, err := os.ReadFile(filepath.Clean(file))
		if err != nil {
			return nil, fmt.Errorf("read a kind stack's settings: %w", err)
		}
		do := maps.Clone(e)
		delete(do, kindReleaseStacks)
		if err := applyKindStackFile(do, string(body)); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		delete(do, realapi.StackShared)
		if _, err := kindReleasePreflight(do); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		for _, name := range []string{"K0RDENT_ENDPOINT", "REAL_API_KUBE_CONTEXT"} {
			if other, taken := owner[name+"="+do[name]]; taken {
				return nil, fmt.Errorf("%s and %s name the same stack. Two parts on one stack change each other's results", other, file)
			}
			owner[name+"="+do[name]] = file
		}
		stacks = append(stacks, kindStack{file: file, do: do})
	}
	return stacks, nil
}

// applyKindStackFile reads what make real-api-stack writes: comments, unset
// lines and exports of single-quoted values. It never runs the file, and its
// errors name a line by number because the file holds secrets.
func applyKindStackFile(do env, body string) error {
	for i, line := range strings.Split(body, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if names, ok := strings.CutPrefix(line, "unset "); ok {
			for _, name := range strings.Fields(names) {
				delete(do, name)
			}
			continue
		}
		assignment, ok := strings.CutPrefix(line, "export ")
		name, quoted, assigned := strings.Cut(assignment, "=")
		value := strings.ReplaceAll(quoted, `'"'"'`, "\x00")
		if !ok || !assigned || len(value) < 2 || value[0] != '\'' || value[len(value)-1] != '\'' || strings.Contains(value[1:len(value)-1], "'") {
			return fmt.Errorf("line %d isn't a setting that make real-api-stack writes", i+1)
		}
		do[name] = strings.ReplaceAll(value[1:len(value)-1], "\x00", "'")
	}
	return nil
}

func startKindParts(ctx context.Context, e env, report io.Writer) error {
	stacks, err := readKindStacks(e)
	if err != nil {
		return err
	}
	run, err := openKindRun(e)
	if err != nil {
		return err
	}
	defer run.lock.Close()
	pipeline, err := releasePipelineCases()
	if err != nil {
		return err
	}
	receipt, err := newReleaseReceipt(e, "kind", run.tree)
	if err != nil {
		return err
	}
	if receipt.APIVersion, err = realapi.WantAPIVersion("."); err != nil {
		return err
	}
	checkouts, err := cloneKindCheckouts(ctx, run.directory, len(stacks))
	if err != nil {
		return err
	}
	out := &lockedWriter{w: report}
	kept, parts := splitPassedKindParts(run.directory, &receipt, kindParts(run.clis))
	for _, part := range kept {
		fmt.Fprintf(out, "%s %s passed for this tree in an earlier run with this proof directory\n", part.CLI, part.Step)
	}
	passed, err := runKindParts(ctx, len(stacks), parts, func(ctx context.Context, i int, part releaseStep) (kindPartReceipt, error) {
		started := time.Now()
		got, partErr := runKindPartOn(ctx, stacks[i], part, run.directory, checkouts[i], out)
		if partErr == nil {
			fmt.Fprintf(out, "%s %s passed on %s in %s\n", part.CLI, part.Step, stacks[i].do["REAL_API_KUBE_CONTEXT"], time.Since(started).Round(time.Second))
		}
		return got, partErr
	})
	if err != nil {
		return err
	}
	if err = receipt.addKindParts(run.clis, pipeline, append(kept, passed...)); err != nil {
		return err
	}
	if err = keepKindRecord(run.directory, run.clis[len(run.clis)-1]); err != nil {
		return err
	}
	return writeReleaseReceipt(run.directory, receipt)
}

// keepKindRecord copies the record of the last CLI into this checkout, which is
// the one that a run on one stack leaves there.
func keepKindRecord(directory, cli string) error {
	return copyKindRecord(kindPartDirectory(directory, releaseStep{cli, kindPartVerify}), recordDirectory)
}

func copyKindRecord(from, to string) error {
	record, err := readKindFile(from, kindRecordName)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(to)
	if err != nil {
		return err
	}
	return errors.Join(root.WriteFile(kindRecordName, record, 0o600), root.Close())
}

func readKindFile(directory, name string) ([]byte, error) {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile(name)
}

// runKindParts gives each free stack the next part. The first failure stops the
// other parts and fails the run.
func runKindParts(ctx context.Context, stacks int, parts []releaseStep, run kindPartRunner) ([]kindPartReceipt, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	next := make(chan int, len(parts))
	for i := range parts {
		next <- i
	}
	close(next)
	passed, failures := make([]kindPartReceipt, len(parts)), make([]error, len(parts))
	var workers sync.WaitGroup
	for stack := range stacks {
		workers.Go(func() {
			for i := range next {
				err := ctx.Err()
				if err == nil {
					passed[i], err = run(ctx, stack, parts[i])
				}
				if err != nil {
					failures[i] = fmt.Errorf("kind %s %s: %w", parts[i].CLI, parts[i].Step, err)
					cancel()
				}
			}
		})
	}
	workers.Wait()
	return passed, errors.Join(failures...)
}

func kindPartDirectory(directory string, part releaseStep) string {
	return filepath.Join(directory, "parts", strings.ReplaceAll(part.CLI, "/", "-")+"-"+part.Step)
}

// cloneKindCheckouts makes one clone of the tested commit for each stack.
func cloneKindCheckouts(ctx context.Context, directory string, stacks int) ([]string, error) {
	commit, err := checkoutHead()
	if err != nil {
		return nil, err
	}
	parent, err := os.MkdirTemp(directory, "checkouts-*")
	if err != nil {
		return nil, err
	}
	checkouts := make([]string, stacks)
	for i := range checkouts {
		checkouts[i] = filepath.Join(parent, strconv.Itoa(i+1))
		if err := cloneKindCheckout(ctx, checkouts[i], commit); err != nil {
			return nil, err
		}
	}
	return checkouts, nil
}

// splitPassedKindParts finds the steps an interrupted run can reuse. A receipt
// must match the expected source, Go version, API version, and other fields.
func splitPassedKindParts(directory string, receipt *releaseReceipt, parts []releaseStep) (kept []kindPartReceipt, left []releaseStep) {
	for _, part := range parts {
		got, err := readKindPart(kindPartDirectory(directory, part))
		if err == nil && got == receipt.kindPart(part) {
			kept = append(kept, got)
		} else {
			left = append(left, part)
		}
	}
	return kept, left
}

// runKindPartOn runs a part from the stack's own clone of the commit. Parts
// that run at once need their own checkout because verify writes the real-API
// record and .live there.
func runKindPartOn(ctx context.Context, stack kindStack, part releaseStep, directory, checkout string, report io.Writer) (kindPartReceipt, error) {
	proof := kindPartDirectory(directory, part)
	do := maps.Clone(stack.do)
	do["RELEASE_PROOF_DIR"] = proof
	// Without paths in the build, the checkouts share compiled packages.
	do["GOFLAGS"] = strings.TrimSpace(do["GOFLAGS"] + " -trimpath")
	// #nosec G204 -- The command is this checkout's release tool under the pinned go command. The CLI comes from the workflow pins, which parseReleaseCLIs checks, and the part from kindPartNames.
	cmd := exec.Command("go", "run", "./internal/tools/release", kindPartCommand, part.CLI, part.Step)
	if err := execpath.Pin(cmd); err != nil {
		return kindPartReceipt{}, err
	}
	cmd.Dir, cmd.Env = checkout, do.List()
	cmd.Stdout, cmd.Stderr = report, report
	if err := runHardwareProcess(ctx, cmd, kindPartGrace); err != nil {
		return kindPartReceipt{}, err
	}
	return readKindPart(proof)
}

// writeKindPart leaves verify's record beside its receipt, since the next part
// on the stack uses the same checkout.
func writeKindPart(directory string, receipt kindPartReceipt) error {
	if receipt.Step == kindPartVerify {
		if err := copyKindRecord(recordDirectory, directory); err != nil {
			return err
		}
	}
	return writeHardwareJSON(filepath.Join(directory, kindPartReceiptFile), receipt)
}

func readKindPart(directory string) (kindPartReceipt, error) {
	var receipt kindPartReceipt
	body, err := readKindFile(directory, kindPartReceiptFile)
	if err == nil {
		err = json.Unmarshal(body, &receipt)
	}
	if err != nil {
		return receipt, fmt.Errorf("read the part's receipt: %w", err)
	}
	return receipt, nil
}

func cloneKindCheckout(ctx context.Context, checkout, commit string) error {
	root, err := hardwareGit(exec.Command("git", "rev-parse", "--show-toplevel"))
	if err != nil {
		return err
	}
	for _, args := range [][]string{
		{"clone", "--quiet", "--no-checkout", "--", root, checkout},
		{"-C", checkout, "-c", "advice.detachedHead=false", "checkout", "--quiet", "--detach", commit},
	} {
		// #nosec G204 -- Pin makes the git path absolute and checks it. The operations are fixed, the paths are this checkout and the proof directory, and the commit is a full hash from rev-parse.
		cmd := exec.CommandContext(ctx, "git", args...)
		if err := execpath.Pin(cmd); err != nil {
			return err
		}
		cmd.Env = releaseCheckoutGitEnv(cmd.Environ())
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("copy the checkout to %s: %w\n%s", checkout, err, out)
		}
	}
	return nil
}
