package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

var kindTestCLIs = []string{"terraform/1.16.7", "terraform/1.17.3", "terraform/1.15.5", "tofu/1.12.13", "tofu/1.13.11"}

func kindTestReceipt() releaseReceipt {
	return releaseReceipt{Version: sourceReceiptVersion, Environment: "kind", Tree: "tree", Source: "source", GoVersion: "go1", APIVersion: "v1"}
}

func TestKindPartsRunSideBySide(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	parts, receipt := kindParts(kindTestCLIs), kindTestReceipt()
	const stacks = 5
	var started sync.WaitGroup
	started.Add(stacks)
	var mu sync.Mutex
	busy, ran := map[int]bool{}, map[releaseStep]int{}
	passed, err := runKindParts(ctx, stacks, parts, func(ctx context.Context, stack int, part releaseStep) (kindPartReceipt, error) {
		mu.Lock()
		if busy[stack] {
			t.Errorf("stack %d got %v while it ran another part", stack, part)
		}
		busy[stack] = true
		ran[part]++
		first := len(ran) <= stacks
		mu.Unlock()
		defer func() {
			mu.Lock()
			busy[stack] = false
			mu.Unlock()
		}()
		if first {
			started.Done()
			all := make(chan struct{})
			go func() { started.Wait(); close(all) }()
			select {
			case <-all:
			case <-ctx.Done():
				return kindPartReceipt{}, errors.New("the other stacks didn't start")
			}
		}
		return receipt.kindPart(part), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range parts {
		if ran[part] != 1 {
			t.Errorf("%v ran %d times, want once", part, ran[part])
		}
	}
	if err := receipt.addKindParts(kindTestCLIs, nil, passed); err != nil {
		t.Fatal(err)
	}
	var got, want []releaseStep
	for _, row := range receipt.Steps {
		if row.Status != proofPassed {
			t.Errorf("%v is %q", row.releaseStep, row.Status)
		}
		got = append(got, row.releaseStep)
	}
	for _, cli := range kindTestCLIs {
		want = append(want, kindReleaseSteps([]string{cli})...)
	}
	if !slices.Equal(got, want) {
		t.Errorf("the receipt has steps %v, want %v", got, want)
	}
}

func TestOneFailedKindPartFailsTheRunAndStopsTheOthers(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	receipt := kindTestReceipt()
	parts := kindParts(kindTestCLIs)
	bad := parts[2]
	var mu sync.Mutex
	var stopped, started int
	_, err := runKindParts(ctx, 3, parts, func(run context.Context, _ int, part releaseStep) (kindPartReceipt, error) {
		mu.Lock()
		started++
		mu.Unlock()
		if part == bad {
			return kindPartReceipt{}, errors.New("exit status 1")
		}
		<-run.Done()
		mu.Lock()
		stopped++
		mu.Unlock()
		return receipt.kindPart(part), run.Err()
	})
	if err == nil || !strings.Contains(err.Error(), "kind "+bad.CLI+" "+bad.Step+": exit status 1") {
		t.Fatalf("the run returned %v, want the failure of %v", err, bad)
	}
	if ctx.Err() != nil || started != 3 || stopped != 2 {
		t.Errorf("%d parts started and %d stopped, want the 2 beside the failure stopped and no other started", started, stopped)
	}
}

func TestKindReceiptNeedsEveryPartForTheSameSource(t *testing.T) {
	t.Parallel()
	receipt := kindTestReceipt()
	var passed []kindPartReceipt
	for _, part := range kindParts(kindTestCLIs) {
		passed = append(passed, receipt.kindPart(part))
	}
	for i, part := range passed {
		for name, change := range map[string]func([]kindPartReceipt) []kindPartReceipt{
			"missing":      func(p []kindPartReceipt) []kindPartReceipt { return slices.Delete(p, i, i+1) },
			"twice":        func(p []kindPartReceipt) []kindPartReceipt { return append(p, part) },
			"another tree": func(p []kindPartReceipt) []kindPartReceipt { p[i].Tree = "other"; return p },
			"another API":  func(p []kindPartReceipt) []kindPartReceipt { p[i].APIVersion = "v2"; return p },
			"another Go":   func(p []kindPartReceipt) []kindPartReceipt { p[i].GoVersion = "go2"; return p },
			"never ran":    func(p []kindPartReceipt) []kindPartReceipt { p[i] = kindPartReceipt{}; return p },
		} {
			r := kindTestReceipt()
			err := r.addKindParts(kindTestCLIs, nil, change(slices.Clone(passed)))
			if err == nil || !strings.Contains(err.Error(), part.CLI+" "+part.Step) || len(r.Steps) != 0 {
				t.Errorf("%s %s %s: %v with %d steps, want a refusal", part.CLI, part.Step, name, err, len(r.Steps))
			}
		}
	}
}

func TestEveryPipelineCaseIsInOneKindGroup(t *testing.T) {
	t.Chdir("../../..")
	pipeline, err := releasePipelineCases()
	if err != nil {
		t.Fatal(err)
	}
	pausing, others := splitWorkerPauses(kindPipelineCases(pipeline, ""))
	groups := map[string][]string{"worker pauses": pausing, "no fixture": others}
	for _, mode := range kindPipelineFixtures {
		groups[mode] = kindPipelineCases(pipeline, mode)
	}
	var split []string
	for name, cases := range groups {
		if len(cases) == 0 {
			t.Errorf("the pipeline group %q has no case", name)
		}
		split = append(split, cases...)
	}
	slices.Sort(split)
	if want := slices.Sorted(slices.Values(pipeline)); !slices.Equal(split, want) {
		t.Errorf("the groups run %v, want %v", split, want)
	}
}

func stackFile(t *testing.T, endpoint, kube string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stack")
	body := "# Written by make real-api-stack for make real-api-check. Holds secrets.\n" +
		"export K0RDENT_ENDPOINT='" + endpoint + "'\nexport REAL_API_KUBE_CONTEXT='" + kube + "'\n" +
		"export K0RDENT_CLIENT_SECRET='a'\"'\"'b=c'\nunset REAL_API_OTHER_REGION REAL_API_OTHER_PROJECT\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadKindStacks(t *testing.T) {
	t.Parallel()
	one := stackFile(t, "http://localhost:14000", "kind-one")
	base := env{"ACC_REAL_CLUSTER_TYPE": "ct", "ACC_REAL_WORKER_POOL": "worker", "REAL_API_OTHER_PROJECT": "old", "K0RDENT_ENDPOINT": "http://localhost:9999"}
	base[kindReleaseStacks] = one + " " + stackFile(t, "http://localhost:15000", "kind-two")
	stacks, err := readKindStacks(base)
	if err != nil || len(stacks) != 2 {
		t.Fatalf("read %d stacks: %v", len(stacks), err)
	}
	do := stacks[0].do
	if do["K0RDENT_ENDPOINT"] != "http://localhost:14000" || do["K0RDENT_CLIENT_SECRET"] != "a'b=c" || do["ACC_REAL_WORKER_POOL"] != "worker" {
		t.Error("the first stack's settings don't match its file and the caller's")
	}
	if _, left := do["REAL_API_OTHER_PROJECT"]; left {
		t.Error("the file's unset line left the caller's value")
	}
	if _, left := do[kindReleaseStacks]; left {
		t.Error("a part would start its own side-by-side run")
	}
	if stacks[1].do["K0RDENT_ENDPOINT"] != "http://localhost:15000" {
		t.Error("the second stack has the first one's endpoint")
	}

	broken := filepath.Join(t.TempDir(), "broken")
	if err := os.WriteFile(broken, []byte("export K0RDENT_CLIENT_SECRET=$(touch hidden)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, files, want string }{
		{"the same file twice", one + " " + one, "name the same stack"},
		{"the same endpoint", one + " " + stackFile(t, "http://localhost:14000", "kind-three"), "name the same stack"},
		{"the same cluster", one + " " + stackFile(t, "http://localhost:16000", "kind-one"), "name the same stack"},
		{"not this machine", stackFile(t, "http://192.0.2.8:14000", "kind-far"), "loopback API endpoint"},
		{"a command", broken, "line 1 isn't a setting"},
		{"a missing file", filepath.Join(t.TempDir(), "gone"), "no such file"},
	} {
		base[kindReleaseStacks] = tc.files
		if _, err := readKindStacks(base); err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "hidden") {
			t.Errorf("%s: %v, want an error with %q and no file contents", tc.name, err, tc.want)
		}
	}
}

func TestKindCheckoutHasTheTestedCommit(t *testing.T) {
	repo := t.TempDir()
	testGit(t, repo, "init", "-q")
	record := filepath.Join(recordDirectory, kindRecordName)
	if err := os.MkdirAll(filepath.Join(repo, recordDirectory), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(repo, record), "tested\n")
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-qm", "tested")
	testGit(t, repo, "tag", "v0.1.0")
	t.Chdir(repo)
	commit, err := checkoutHead()
	if err != nil {
		t.Fatal(err)
	}
	write(record, "later\n")
	testGit(t, repo, "commit", "-qam", "later")

	checkout := filepath.Join(t.TempDir(), "src")
	if err = cloneKindCheckout(t.Context(), checkout, commit); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(checkout, record))
	if err != nil || string(raw) != "tested\n" {
		t.Fatalf("the stack's checkout has %q, %v, want the tested commit's file", raw, err)
	}
	if out, tagErr := exec.Command("git", "-C", checkout, "rev-parse", "v0.1.0").CombinedOutput(); tagErr != nil {
		t.Errorf("the stack's checkout has no release tag for the upgrade step: %s", out)
	}
}

func TestKindPartReceiptKeepsTheRecordItsRunWrote(t *testing.T) {
	repo, proof := t.TempDir(), t.TempDir()
	t.Chdir(repo)
	receipt := kindTestReceipt()
	want := receipt.kindPart(releaseStep{kindTestCLIs[0], kindPartVerify})
	if err := writeKindPart(proof, want); err == nil {
		t.Error("verify without a record wrote a receipt")
	}
	if err := os.MkdirAll(recordDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recordDirectory, kindRecordName), []byte("this run\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeKindPart(proof, want); err != nil {
		t.Fatal(err)
	}
	if got, err := readKindPart(proof); err != nil || got != want {
		t.Errorf("read %v, %v, want %v", got, err, want)
	}
	if raw, err := os.ReadFile(filepath.Join(proof, kindRecordName)); err != nil || string(raw) != "this run\n" {
		t.Errorf("kept record %q, %v", raw, err)
	}
	if _, err := readKindPart(t.TempDir()); err == nil {
		t.Error("a part without a receipt counted as passed")
	}
}

func TestKindFixturesThatRunAtOnceUseDifferentServers(t *testing.T) {
	t.Parallel()
	if len(kindPipelineFixtures) > kindFixtureSlots {
		t.Fatalf("%d fixtures run at once with %d slots", len(kindPipelineFixtures), kindFixtureSlots)
	}
	owner := map[string]int{}
	for slot := range kindPipelineFixtures {
		for range 50 {
			raw, err := kindFixtureSeed(strconv.Itoa(slot))
			if err != nil {
				t.Fatal(err)
			}
			seed := binary.BigEndian.Uint32(raw)
			// publish numbers its GPU and other servers from these.
			for _, number := range []string{fmt.Sprint("gpu-", seed%490), fmt.Sprint("other-", seed%1900)} {
				if other, taken := owner[number]; taken && other != slot {
					t.Fatalf("slots %d and %d share server number %s", other, slot, number)
				}
				owner[number] = slot
			}
		}
	}
}

func TestKindGroupsRunAtOnceOnlyWithinTheLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ atOnce, want int }{{1, 1}, {5, 5}} {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		var mu sync.Mutex
		running, most, ran := 0, 0, 0
		full := make(chan struct{})
		groups := make([]func(context.Context) error, 5)
		for i := range groups {
			groups[i] = func(ctx context.Context) error {
				mu.Lock()
				running++
				ran++
				most = max(most, running)
				if running == tc.want && tc.want > 1 {
					close(full)
				}
				mu.Unlock()
				if tc.want > 1 {
					select {
					case <-full:
					case <-ctx.Done():
					}
				} else {
					// Give a second group time to start if the limit let it.
					testwait.Within(ctx, 20*time.Millisecond, time.Millisecond, func(context.Context) bool {
						mu.Lock()
						defer mu.Unlock()
						return running > 1
					})
				}
				mu.Lock()
				running--
				mu.Unlock()
				return ctx.Err()
			}
		}
		if err := runKindGroups(ctx, tc.atOnce, groups); err != nil || ran != len(groups) || most != tc.want {
			t.Errorf("limit %d: %d of %d groups ran, %d at once, %v", tc.atOnce, ran, len(groups), most, err)
		}
		cancel()
	}
}

func TestAFailedKindGroupStopsTheOthers(t *testing.T) {
	t.Parallel()
	bad := errors.New("exit status 1")
	started := false
	err := runKindGroups(t.Context(), 2, []func(context.Context) error{
		func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
		func(context.Context) error { return bad },
		func(context.Context) error { started = true; return nil },
	})
	if !errors.Is(err, bad) || started {
		t.Errorf("the groups returned %v and a later one started: %t", err, started)
	}
}

func TestAStoppedKindRunKeepsOnlyPartsThatPassedForThisSource(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(recordDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recordDirectory, kindRecordName), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	proof, receipt := t.TempDir(), kindTestReceipt()
	parts := kindParts(kindTestCLIs[:1])
	write := func(part releaseStep, change func(*kindPartReceipt)) {
		t.Helper()
		got := receipt.kindPart(part)
		change(&got)
		directory := kindPartDirectory(proof, part)
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeKindPart(directory, got); err != nil {
			t.Fatal(err)
		}
	}
	write(parts[0], func(*kindPartReceipt) {})
	write(parts[1], func(r *kindPartReceipt) { r.Tree = "older" })
	kept, left := splitPassedKindParts(proof, &receipt, parts)
	if len(kept) != 1 || kept[0].releaseStep != parts[0] || !slices.Equal(left, parts[1:]) {
		t.Errorf("kept %v and left %v, want only %v kept", kept, left, parts[0])
	}
}
