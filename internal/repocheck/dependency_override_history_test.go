package repocheck

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

// The AGE-WARN scope probes, one subtest per review finding, keep their
// names. The six that approved or refused wrongly before this change are
// fixed. The two settled findings pin today's outcome as intended. The rest
// guard against reopening what earlier rounds found.

var probeRelease = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func probeDay(d float64) time.Time {
	return probeRelease.Add(time.Duration(d * float64(24*time.Hour)))
}

func probeTS(at time.Time) string { return at.UTC().Format(time.RFC3339) }

type probeWorld struct {
	now        time.Time
	files      map[string]string
	current    string
	revs       map[string]map[string]string
	parents    func(string) ([]string, error)
	commitOf   func(file string, line int) lineCommit
	released   map[string]time.Time
	requires   map[string][]string
	exceptions []securityException
	atPin      []securityException
}

func (w probeWorld) run(t *testing.T) (problems, logs []string) {
	t.Helper()
	pins, problems := dependencyPins(w.files)
	var records []releaseRecord
	for _, p := range pins {
		at, ok := w.released[p.name+" "+p.version]
		if !ok {
			t.Fatalf("no release date for %s %s", p.name, p.version)
		}
		records = append(records, releaseRecord{kind: p.kind, name: p.name, version: p.version, tag: p.tag, released: at})
	}
	committed := func(file string, line int) (lineCommit, error) { return w.commitOf(file, line), nil }
	// Like the real lookup, release times reach past today's pins.
	released := func(path, version string) (time.Time, error) {
		if at, ok := w.released[path+" "+version]; ok {
			return at, nil
		}
		return time.Time{}, fmt.Errorf("no release time for %s %s", path, version)
	}
	rule := overrideRule{now: w.now, released: released, committed: committed, parents: w.parents,
		logf: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
		read: func(rev, name string) (string, error) {
			files, ok := w.revs[rev]
			if !ok {
				return "", fmt.Errorf("unexpected read of %s at %s", name, rev)
			}
			return files[name], nil
		},
		requires: func(v module.Version) ([]*modfile.Require, error) {
			var out []*modfile.Require
			for _, spec := range w.requires[v.Path+" "+v.Version] {
				f := strings.Fields(spec)
				out = append(out, &modfile.Require{Mod: module.Version{Path: f[0], Version: f[1]}})
			}
			return out, nil
		},
	}
	allow, more := rule.check(w.current, pins)
	problems = append(problems, more...)
	atPin := func(string) ([]securityException, error) { return w.atPin, nil }
	problems = append(problems, dependencyAgeProblems(pins, records, committed, w.now, w.exceptions, atPin, allow)...)
	return problems, logs
}

const (
	probeFix      = "example.com/fix"
	probeRequired = "example.com/required"
	probeOther    = "example.com/other"
	probeReason   = "Explicit override fixture."
)

// probeTwoTargets is fix v1.2.0 (released day 0) requiring required v1.1.0
// (released day 3), both pinned on day 4 in commit "pin".
func probeTwoTargets(now time.Time, current, atPin string) probeWorld {
	manifest := "module example.com/app\nrequire " + probeFix + " v1.2.0\nrequire " + probeRequired + " v1.1.0\n"
	return probeWorld{
		now: now, files: map[string]string{"go.mod": manifest}, current: current,
		revs: map[string]map[string]string{
			"pin":  {overrideFile: atPin, "go.mod": manifest},
			"pin^": {"go.mod": "module example.com/app\nrequire " + probeFix + " v1.1.0\nrequire " + probeRequired + " v1.0.0\n"},
		},
		commitOf: func(string, int) lineCommit { return lineCommit{at: probeDay(4), commit: "pin"} },
		released: map[string]time.Time{probeFix + " v1.2.0": probeDay(0), probeRequired + " v1.1.0": probeDay(3), probeOther + " v1.0.0": probeDay(3)},
		requires: map[string][]string{probeFix + " v1.2.0": {probeRequired + " v1.1.0", probeOther + " v1.0.0"}},
	}
}

// probeOneTarget is fix v1.2.0 (released day 0) pinned at pinned in commit "pin".
func probeOneTarget(now, pinned time.Time, current, atPin string) probeWorld {
	manifest := "module example.com/app\nrequire " + probeFix + " v1.2.0\n"
	return probeWorld{
		now: now, files: map[string]string{"go.mod": manifest}, current: current,
		revs: map[string]map[string]string{
			"pin":  {overrideFile: atPin, "go.mod": manifest},
			"pin^": {"go.mod": "module example.com/app\nrequire " + probeFix + " v1.1.0\n"},
		},
		commitOf: func(string, int) lineCommit { return lineCommit{at: pinned, commit: "pin"} },
		released: map[string]time.Time{probeFix + " v1.2.0": probeDay(0)},
		requires: map[string][]string{},
	}
}

func probeRow(file, mod, version string, expiry time.Time, required string) string {
	if required == "" {
		required = "-"
	}
	return fmt.Sprintf("%s %s %s %s GO-2026-1234 %s %s", file, mod, version, probeTS(expiry), required, probeReason)
}

func probeHas(lines []string, parts ...string) bool {
	for _, l := range lines {
		all := true
		for _, p := range parts {
			all = all && strings.Contains(l, p)
		}
		if all {
			return true
		}
	}
	return false
}

var (
	probeStale  = probeDay(7).Add(time.Second)
	probeTwoRow = probeFixRow(probeDay(7), probeReqSpec(probeRequired, "v1.1.0", probeDay(10)))
)

func probeFixRow(expiry time.Time, required string) string {
	return probeRow("go.mod", probeFix, "v1.2.0", expiry, required)
}

func probeReqSpec(mod, version string, expiry time.Time) string {
	return mod + "@" + version + "@" + probeTS(expiry)
}

func probeRefused(t *testing.T, w probeWorld, why string) {
	t.Helper()
	problems, logs := w.run(t)
	if len(problems) == 0 {
		t.Fatalf("%s: %q", why, logs)
	}
	t.Logf("problems=%q", problems)
}

func probePasses(t *testing.T, w probeWorld, why string) {
	t.Helper()
	problems, logs := w.run(t)
	if len(problems) != 0 {
		t.Fatalf("%s: %q", why, problems)
	}
	t.Logf("logs=%q", logs)
}

// r1 M1, second half: after the stale primary is deleted, the requirement
// moved to a row of its own keeps its approval. Before, every file state
// between the primary's expiry and the requirement's failed.
func TestOverrideHistoryPromotedRequirement(t *testing.T) {
	t.Parallel()
	promoted := probeRow("go.mod", probeRequired, "v1.1.0", probeDay(10), "")
	t.Run("r1M1b_promoted_requirement_after_primary_deleted_passes", func(t *testing.T) {
		t.Parallel()
		probePasses(t, probeTwoTargets(probeStale, promoted, probeTwoRow), "legitimate cleanup refused")
	})
	// Counter-checks: the promoted row keeps the expiry and reason it had.
	t.Run("promotion_with_a_later_expiry_refused", func(t *testing.T) {
		t.Parallel()
		w := probeTwoTargets(probeStale, promoted, probeTwoRow)
		w.revs["pin"][overrideFile] = probeFixRow(probeDay(7), probeReqSpec(probeRequired, "v1.1.0", probeDay(9)))
		probeRefused(t, w, "promotion changed its expiry")
	})
	t.Run("promotion_with_another_reason_refused", func(t *testing.T) {
		t.Parallel()
		probeRefused(t, probeTwoTargets(probeStale, strings.TrimSuffix(promoted, probeReason)+"Another reason.", probeTwoRow), "promotion changed its reason")
	})
	t.Run("promotion_with_a_requirement_of_its_own_refused", func(t *testing.T) {
		t.Parallel()
		w := probeTwoTargets(probeStale, probeRow("go.mod", probeRequired, "v1.1.0", probeDay(10), probeReqSpec(probeOther, "v1.0.0", probeDay(10))), probeTwoRow)
		manifest := w.files["go.mod"] + "require " + probeOther + " v1.0.0\n"
		w.files["go.mod"], w.revs["pin"]["go.mod"] = manifest, manifest
		w.requires[probeRequired+" v1.1.0"] = []string{probeOther + " v1.0.0"}
		probeRefused(t, w, "promotion took a new requirement")
	})
	// r2 M: no promotion from a row with another primary, or a primary that
	// lacks the requirement. The copy at pin time fails as a whole.
	for _, c := range []struct{ name, atPin string }{
		{"r2M_promotion_from_row_with_other_primary_refused", probeRow("go.mod", probeOther, "v1.0.0", probeDay(10), probeReqSpec(probeRequired, "v1.1.0", probeDay(10)))},
		{"r2M_promotion_from_primary_lacking_requirement_refused", probeTwoRow},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := probeTwoTargets(probeStale, promoted, c.atPin)
			if strings.Contains(c.name, "lacking") {
				w.requires = map[string][]string{}
			}
			probeRefused(t, w, "promotion approved without its original approval")
		})
	}
	// r1 M1, first half, and r1 L: a stale primary with a live requirement
	// still fails, in one row or repeated.
	t.Run("r1M1a_stale_primary_with_live_requirement_not_called_safe_to_delete", func(t *testing.T) {
		t.Parallel()
		probeRefused(t, probeTwoTargets(probeStale, probeTwoRow, probeTwoRow), "a stale primary passed beside a live requirement")
	})
	split := probeFixRow(probeDay(7), probeReqSpec(probeRequired, "v1.1.0", probeDay(10))) + "\n" + probeFixRow(probeDay(7), probeReqSpec(probeOther, "v1.0.0", probeDay(10)))
	combined := probeFixRow(probeDay(7), probeReqSpec(probeRequired, "v1.1.0", probeDay(10))+","+probeReqSpec(probeOther, "v1.0.0", probeDay(10)))
	for _, c := range []struct{ name, atPin string }{
		{"r1L_two_rows_repeat_stale_primary_refused_history_split", split},
		{"r1L_two_rows_repeat_stale_primary_refused_history_combined", combined},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := probeTwoTargets(probeStale, split, c.atPin)
			manifest := w.files["go.mod"] + "require " + probeOther + " v1.0.0\n"
			w.files["go.mod"], w.revs["pin"]["go.mod"] = manifest, manifest
			probeRefused(t, w, "two rows repeating a stale primary approved both requirements")
		})
	}
}

// r1 M2: a pin committed after its row expired is admitted by the security
// exception in its pinning commit. The override's own refusal no longer
// overrules that exception. Without the exception it still fails.
func TestOverrideHistoryLatePinWithException(t *testing.T) {
	t.Parallel()
	row := probeFixRow(probeDay(5), "")
	for _, c := range []struct {
		name, current string
		excepted      bool
	}{
		{"r1M2_late_pin_historical_exception_row_deleted", "", true},
		{"r1M2info_late_pin_historical_exception_row_retained", row, true},
		{"late_pin_without_exception_refused", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := probeOneTarget(probeStale, probeDay(5).Add(time.Second), c.current, row)
			if !c.excepted {
				probeRefused(t, w, "a late pin passed without an exception")
				return
			}
			w.atPin = []securityException{{module: probeFix, version: "v1.2.0", advisory: "GO-2026-1234"}}
			probePasses(t, w, "the historical exception should admit the pin")
		})
	}
}

// r3 M, r4 M2 and r5 M1: the copy of the override file in the pinning commit
// has to pass as a whole, as of that commit. A second row naming the pin, an
// unrelated repeated target, a broken requirement or a ../ path voids it.
func TestOverrideHistoryWholeCopy(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"expired_first", "live_first"} {
		t.Run("r3M_live_survivor_of_historical_duplicate_refused_"+order, func(t *testing.T) {
			t.Parallel()
			a, b := probeFixRow(probeDay(3), ""), probeFixRow(probeDay(6), "")
			live := b
			if order == "live_first" {
				a, b = b, a
			}
			probeRefused(t, probeOneTarget(probeDay(5), probeDay(4), live, a+"\n"+b), "approved the young pin through the live survivor")
		})
		t.Run("r2L_historical_duplicate_rows_both_deleted_refused_"+order, func(t *testing.T) {
			t.Parallel()
			a, b := probeFixRow(probeDay(3), ""), probeFixRow(probeDay(7), "")
			if order == "live_first" {
				a, b = b, a
			}
			probeRefused(t, probeOneTarget(probeStale, probeDay(4), "", a+"\n"+b), "approved through a duplicated history")
		})
	}
	for _, c := range []struct{ name, extra string }{
		{"duplicate_target", probeRow("go.mod", probeOther, "v1.0.0", probeDay(10), "") + "\n" + probeRow("go.mod", probeOther, "v1.0.0", probeDay(10), "")},
		{"broken_requirement", probeRow("go.mod", probeOther, "v1.0.0", probeDay(10), probeReqSpec(probeRequired, "v1.1.0", probeDay(10)))},
	} {
		for _, when := range []string{"young_live_row", "aged_row_deleted"} {
			t.Run("r4M2_unrelated_invalid_history_refused_"+c.name+"_"+when, func(t *testing.T) {
				t.Parallel()
				row := probeFixRow(probeDay(6), "")
				now, current := probeDay(5), row
				if when == "aged_row_deleted" {
					now, current = probeStale, ""
				}
				w := probeOneTarget(now, probeDay(4), current, row+"\n"+c.extra)
				// Every target is pinned at that commit, so the repeated target or
				// the broken requirement is the copy's only problem.
				w.revs["pin"]["go.mod"] += "require " + probeOther + " v1.0.0\nrequire " + probeRequired + " v1.1.0\n"
				w.released[probeOther+" v1.0.0"], w.released[probeRequired+" v1.1.0"] = probeDay(3), probeDay(3)
				probeRefused(t, w, "approved though the pinning commit's file was invalid")
			})
		}
	}
	t.Run("r5M1_unrelated_dotdot_path_in_history_refused", func(t *testing.T) {
		t.Parallel()
		row := probeFixRow(probeDay(6), "")
		extra := probeRow("../go.mod", probeOther, "v1.0.0", probeDay(10), "")
		probeRefused(t, probeOneTarget(probeDay(5), probeDay(4), row, row+"\n"+extra), "approved though the pinning commit's file had a ../go.mod row")
	})
	t.Run("unrelated_row_valid_at_pin_time_passes", func(t *testing.T) {
		t.Parallel()
		row := probeFixRow(probeDay(6), "")
		w := probeOneTarget(probeDay(5), probeDay(4), row, row+"\n"+probeRow("ci/tool/go.mod", probeOther, "v1.0.0", probeDay(10), ""))
		w.revs["pin"]["ci/tool/go.mod"] = "module example.com/tool\nrequire " + probeOther + " v1.0.0\n"
		w.revs["pin^"]["ci/tool/go.mod"] = "module example.com/tool\nrequire " + probeOther + " v0.9.0\n"
		w.released[probeOther+" v1.0.0"] = probeDay(3)
		probePasses(t, w, "a valid unrelated row voided the copy")
	})
}

// Settled, not changed. A gate stops automation, not human judgment. The
// override file is automation input, and a security exception is a human
// approval with its own check. A pin's own override error never cancels an
// exception: r4 M1 and an invalid copy with a current exception both pass.
// A problem in today's override file still fails on its own.
// r4 gap B fails closed, because each finer identity for workflow Go pins
// tried so far let a downgrade through.
func TestOverrideHistorySettled(t *testing.T) {
	t.Parallel()
	current := []securityException{{module: probeFix, version: "v1.2.0", advisory: "GO-2026-1234"}}
	t.Run("r4M1_both_rows_dropped_current_exception_admitted", func(t *testing.T) {
		t.Parallel()
		w := probeOneTarget(probeDay(5), probeDay(4), "", probeFixRow(probeDay(3), "")+"\n"+probeFixRow(probeDay(6), ""))
		w.exceptions = current
		probePasses(t, w, "a current security exception was cancelled by an invalid override history")
	})
	t.Run("r3M_live_survivor_with_current_exception_admitted", func(t *testing.T) {
		t.Parallel()
		w := probeOneTarget(probeDay(5), probeDay(4), probeFixRow(probeDay(6), ""), probeFixRow(probeDay(3), "")+"\n"+probeFixRow(probeDay(6), ""))
		w.exceptions = current
		probePasses(t, w, "a current security exception was cancelled by an invalid override history")
	})
	t.Run("invalid_current_file_with_current_exception_refused", func(t *testing.T) {
		t.Parallel()
		row := probeFixRow(probeDay(6), "")
		// The pinning commit's copy has a row for the pin that had already
		// expired, so the copy approves nothing and only the exception can
		// admit the pin.
		w := probeOneTarget(probeDay(5), probeDay(4), row+"\n"+row, probeFixRow(probeDay(3), "")+"\n"+row)
		if problems, _ := w.run(t); !probeHas(problems, "go.mod:2", "approves nothing") {
			t.Fatalf("the pinning commit's copy approved the pin, so the exception is never needed: %q", problems)
		}
		w.exceptions = current
		problems, _ := w.run(t)
		if len(problems) != 1 || !probeHas(problems, overrideFile+":2", "duplicate override") {
			t.Fatalf("want only today's duplicate row, with the pin admitted by its exception: %q", problems)
		}
	})
	goVer := func(v string) string { return toolchainModule + " v0.0.1-go" + v + ".linux-amd64" }
	const wf = ".github/workflows/ci.yml"
	row := fmt.Sprintf("%s go 1.26.12 %s GO-2026-1234 - %s", wf, probeTS(probeDay(6)), probeReason)
	t.Run("r4gapB_upgrade_beside_newer_job_refused", func(t *testing.T) {
		t.Parallel()
		doc := func(v string) string {
			return "name: ci\non: push\nenv:\n  GO_VERSION: \"" + v + "\"\njobs:\n  legacy:\n    runs-on: ubuntu-latest\n    env:\n      GO_VERSION: \"1.27.0\"\n    steps:\n      - run: go version\n"
		}
		w := probeWorld{
			now: probeDay(5), files: map[string]string{wf: doc("1.26.12")}, current: row,
			revs: map[string]map[string]string{"pin": {overrideFile: row, wf: doc("1.26.12")}, "pin^": {wf: doc("1.26.11")}},
			commitOf: func(_ string, line int) lineCommit {
				if line == 4 {
					return lineCommit{at: probeDay(4), commit: "pin"}
				}
				return lineCommit{at: probeDay(-30), commit: "old"}
			},
			released: map[string]time.Time{goVer("1.26.12"): probeDay(0), goVer("1.27.0"): probeDay(-60)},
		}
		problems, _ := w.run(t)
		if !probeHas(problems, "would permit a downgrade", "1.27.0") {
			t.Fatalf("the workflow's newer job no longer stops the override: %q", problems)
		}
	})
	// r5 M2: a step inserted before a same-ID step can't carry a downgrade.
	t.Run("r5M2_inserted_step_downgrade_refused", func(t *testing.T) {
		t.Parallel()
		workflow := func(steps string) string {
			return "name: ci\non: push\njobs:\n  build:\n    runs-on: ubuntu-latest\n    steps:\n" + steps
		}
		before := workflow("      - id: setup\n        env:\n          GO_VERSION: \"1.27.0\"\n        run: go version\n")
		after := workflow("      - id: first\n        run: echo\n      - id: setup\n        env:\n          GO_VERSION: \"1.26.12\"\n        run: go version\n")
		w := probeWorld{
			now: probeDay(5), files: map[string]string{wf: after}, current: row,
			revs:     map[string]map[string]string{"pin": {overrideFile: row, wf: after}, "pin^": {wf: before}},
			commitOf: func(string, int) lineCommit { return lineCommit{at: probeDay(4), commit: "pin"} },
			released: map[string]time.Time{goVer("1.26.12"): probeDay(0)},
		}
		problems, logs := w.run(t)
		if !probeHas(problems, "downgrade") {
			t.Fatalf("a Go downgrade in an inserted-before step took an override: problems=%q logs=%q", problems, logs)
		}
	})
}

// r4 gap A: the downgrade check reads every parent of the pinning commit. A
// commit whose parents can't be listed, as at a shallow clone's edge, fails.
func TestOverrideHistoryMergeParents(t *testing.T) {
	t.Parallel()
	t.Run("r4gapA_merge_second_parent_downgrade_refused", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		write := func(file, text string) {
			t.Helper()
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		manifest := func(v string) string { return "module example.com/app\nrequire " + probeFix + " " + v + "\n" }
		git := func(args ...string) string {
			t.Helper()
			return strings.TrimSpace(gitInScratch(t, dir, append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)...))
		}
		git("init", "-q", "-b", "main")
		write("go.mod", manifest("v1.1.0"))
		git("add", ".")
		git("commit", "--no-gpg-sign", "-qm", "base")
		git("update-ref", "refs/remotes/origin/main", "HEAD")
		if target := os.Getenv("GITHUB_BASE_REF"); target != "" {
			git("update-ref", "refs/remotes/origin/"+target, "HEAD")
		}
		git("checkout", "-q", "-b", "side")
		write("go.mod", manifest("v1.3.0"))
		git("commit", "--no-gpg-sign", "-qam", "side newer")
		git("checkout", "-q", "main")
		write("other.txt", "x\n")
		git("add", ".")
		git("commit", "--no-gpg-sign", "-qm", "main other")
		git("merge", "--no-ff", "--no-commit", "-q", "side")
		row := probeFixRow(probeDay(6), "") + "\n"
		write("go.mod", manifest("v1.2.0"))
		write(overrideFile, row)
		git("add", ".")
		git("commit", "--no-gpg-sign", "-qm", "merge pins v1.2.0")
		head := git("rev-parse", "HEAD")
		pins, problems := dependencyPins(map[string]string{"go.mod": manifest("v1.2.0")})
		now := probeDay(5)
		dates := []releaseRecord{{kind: "module", name: probeFix, version: "v1.2.0", released: probeDay(0)}}
		committed := func(string, int) (lineCommit, error) { return lineCommit{at: probeDay(4), commit: head}, nil }
		rule := newOverrideRule(dir, now, fetchedReleaseTime(dates), committed, t.Logf)
		allow, more := rule.check(row, pins)
		problems = append(problems, more...)
		none := func(string) ([]securityException, error) { return nil, nil }
		problems = append(problems, dependencyAgeProblems(pins, dates, committed, now, nil, none, allow)...)
		if !probeHas(problems, "downgrade from v1.3.0") {
			t.Fatalf("the merge's second parent at v1.3.0 didn't stop the downgrade: %q", problems)
		}
	})
	// Valid merges still pass: parents that both hold older versions, or a
	// parent without the manifest.
	for _, c := range []struct{ name, base string }{
		{"merge_upgrade_over_two_older_parents_passes", "module example.com/app\nrequire " + probeFix + " v1.0.0\n"},
		{"merge_upgrade_beside_parent_without_manifest_passes", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newProbeRepo(t)
			r.write("README", "x\n")
			if c.base != "" {
				r.write("go.mod", c.base)
			}
			r.commit(probeDay(-10), "base")
			r.base()
			r.git(probeDay(-9), "checkout", "-q", "-b", "side")
			r.write("side.txt", "x\n")
			r.commit(probeDay(-9), "side")
			r.git(probeDay(-8), "checkout", "-q", "main")
			r.write("go.mod", "module example.com/app\nrequire "+probeFix+" v1.1.0\n")
			r.commit(probeDay(-8), "main")
			r.git(probeDay(4), "merge", "--no-ff", "--no-commit", "-q", "side")
			r.write("go.mod", "module example.com/app\nrequire "+probeFix+" v1.2.0\n")
			r.write(overrideFile, probeFixRow(probeDay(7), "")+"\n")
			r.commit(probeDay(4), "merge pins v1.2.0")
			if problems := r.check(probeDay(5), map[string]time.Time{probeFix + " v1.2.0": probeDay(0)}, "go.mod"); len(problems) != 0 {
				t.Fatalf("a valid merge upgrade was refused: %q", problems)
			}
		})
	}
	t.Run("pinning_commit_without_parents_refused", func(t *testing.T) {
		t.Parallel()
		row := probeFixRow(probeDay(6), "")
		w := probeOneTarget(probeDay(5), probeDay(4), row, row)
		w.parents = func(string) ([]string, error) { return nil, nil }
		problems, _ := w.run(t)
		if !probeHas(problems, "no parent") {
			t.Fatalf("a pin with no parent to compare took an override: %q", problems)
		}
	})
}

// Each pin in the pinning commit's copy keeps the commit that pinned it. A
// workflow row from an earlier commit is compared with that commit's parents,
// not with a later compatibility job's newer Go.
func TestOverrideHistoryOwnAttribution(t *testing.T) {
	t.Parallel()
	const wf = ".github/workflows/ci.yml"
	workflow := func(v, jobs string) string {
		return "name: ci\non: push\nenv:\n  GO_VERSION: \"" + v + "\"\njobs:\n  build:\n    runs-on: ubuntu-latest\n    steps:\n      - run: go version\n" + jobs
	}
	manifest := func(v string) string { return "module example.com/app\nrequire " + probeFix + " " + v + "\n" }
	goVer := func(v string) string { return toolchainModule + " v0.0.1-go" + v + ".linux-amd64" }
	wfRow := fmt.Sprintf("%s go 1.26.12 %s GO-2026-1234 - %s\n", wf, probeTS(probeDay(7)), probeReason)
	for _, c := range []struct{ name, compat string }{
		{"unrelated_rows_from_distinct_commits_pass", ""},
		{"intervening_compatibility_job_passes", "  compat:\n    runs-on: ubuntu-latest\n    env:\n      GO_VERSION: \"1.27.0\"\n    steps:\n      - run: go version\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newProbeRepo(t)
			r.write(wf, workflow("1.26.11", ""))
			r.write("go.mod", manifest("v1.1.0"))
			r.commit(probeDay(-10), "base")
			r.base()
			r.write(wf, workflow("1.26.12", ""))
			r.write(overrideFile, wfRow)
			r.commit(probeDay(1), "workflow Go upgrade")
			r.write(wf, workflow("1.26.12", c.compat))
			r.write("README", "compat\n")
			r.commit(probeDay(2), "compatibility job")
			r.write("go.mod", manifest("v1.2.0"))
			r.write(overrideFile, wfRow+probeFixRow(probeDay(7), "")+"\n")
			r.commit(probeDay(4), "go.mod upgrade")
			released := map[string]time.Time{goVer("1.26.12"): probeDay(0), goVer("1.27.0"): probeDay(-60), probeFix + " v1.2.0": probeDay(0)}
			if problems := r.check(probeDay(5), released, wf, "go.mod"); len(problems) != 0 {
				t.Fatalf("the go.mod upgrade was refused through the workflow row: %q", problems)
			}
		})
	}
}

// probeRepo is a scratch Git repository whose commits carry the dates given.
type probeRepo struct {
	t   *testing.T
	dir string
}

func newProbeRepo(t *testing.T) probeRepo {
	t.Helper()
	r := probeRepo{t, t.TempDir()}
	r.git(probeDay(-10), "init", "-q", "-b", "main")
	return r
}

func (r probeRepo) write(file, text string) {
	r.t.Helper()
	name := filepath.Join(r.dir, file)
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r probeRepo) git(at time.Time, args ...string) string {
	r.t.Helper()
	env := testutil.GitEnv("GIT_AUTHOR_DATE="+probeTS(at), "GIT_COMMITTER_DATE="+probeTS(at))
	return strings.TrimSpace(gitInEnv(r.t, r.dir, env, append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)...))
}

func (r probeRepo) commit(at time.Time, message string) {
	r.t.Helper()
	r.git(at, "add", ".")
	r.git(at, "commit", "--no-gpg-sign", "-qm", message)
}

// base makes HEAD the target branch's merge base.
func (r probeRepo) base() {
	r.t.Helper()
	r.git(probeDay(-10), "update-ref", "refs/remotes/origin/main", "HEAD")
	if target := os.Getenv("GITHUB_BASE_REF"); target != "" {
		r.git(probeDay(-10), "update-ref", "refs/remotes/origin/"+target, "HEAD")
	}
}

// check runs the age rule with the override file on the named manifests at
// HEAD, with each line's commit from git blame, as the real check does.
func (r probeRepo) check(now time.Time, released map[string]time.Time, names ...string) []string {
	r.t.Helper()
	files := map[string]string{}
	for _, name := range append(names, overrideFile) {
		raw, err := os.ReadFile(filepath.Join(r.dir, name))
		if err != nil {
			r.t.Fatal(err)
		}
		files[name] = string(raw)
	}
	overrides := files[overrideFile]
	delete(files, overrideFile)
	pins, problems := dependencyPins(files)
	var records []releaseRecord
	for _, p := range pins {
		at, ok := released[p.name+" "+p.version]
		if !ok {
			r.t.Fatalf("no release date for %s %s", p.name, p.version)
		}
		records = append(records, releaseRecord{kind: p.kind, name: p.name, version: p.version, tag: p.tag, released: at})
	}
	committed := blameCommits(r.dir, "", now)
	rule := newOverrideRule(r.dir, now, fetchedReleaseTime(records), committed, r.t.Logf)
	allow, more := rule.check(overrides, pins)
	none := func(string) ([]securityException, error) { return nil, nil }
	return append(append(problems, more...), dependencyAgeProblems(pins, records, committed, now, nil, none, allow)...)
}
