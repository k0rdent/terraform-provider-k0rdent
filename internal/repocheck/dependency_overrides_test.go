package repocheck

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

const overrideFile = "ci/dependency-age-overrides.txt"

// staleOverride is an expired target whose version is past its normal 7-day
// date. A row whose targets are all stale warns and grants nothing. Any other
// row with it fails with its "has expired" error, as before.
type staleOverride struct{ error }

type overrideTarget struct {
	module.Version
	expires time.Time
}

type overrideEntry struct {
	file, advisory, reason string
	line                   int
	targets                []overrideTarget
}

func readOverrides(raw string) ([]overrideEntry, []string) {
	var entries []overrideEntry
	var problems []string
	for i, rawLine := range strings.Split(raw, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		e, err := parseOverride(line, i+1)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s:%d: %v", overrideFile, i+1, err))
			continue
		}
		entries = append(entries, e)
	}
	return entries, problems
}

func parseOverride(line string, number int) (overrideEntry, error) {
	f := strings.Fields(line)
	if len(f) < 7 {
		return overrideEntry{}, fmt.Errorf("expected file module version expiry advisory requirements reason")
	}
	if f[4] != "-" {
		for id := range strings.SplitSeq(f[4], ",") {
			if !advisoryID.MatchString(id) {
				return overrideEntry{}, fmt.Errorf("invalid advisory %q", id)
			}
		}
	}
	primary, err := parseOverrideTarget(f[1], f[2], f[3])
	if err != nil {
		return overrideEntry{}, err
	}
	e := overrideEntry{file: f[0], advisory: f[4], reason: strings.Join(f[6:], " "), line: number, targets: []overrideTarget{primary}}
	if f[5] != "-" {
		for spec := range strings.SplitSeq(f[5], ",") {
			parts := strings.Split(spec, "@")
			if len(parts) != 3 || parts[0] == "go" || f[1] == "go" {
				return overrideEntry{}, fmt.Errorf("invalid required module %q", spec)
			}
			required, err := parseOverrideTarget(parts[0], parts[1], parts[2])
			if err != nil {
				return overrideEntry{}, err
			}
			e.targets = append(e.targets, required)
		}
	}
	return e, nil
}

func parseOverrideTarget(name, version, date string) (overrideTarget, error) {
	if name == "go" && goPatchVersion.MatchString(version) {
		p := goToolchainPin("", 0, version, "")
		name, version = p.name, p.version
	} else if name == toolchainModule || module.Check(name, version) != nil {
		return overrideTarget{}, fmt.Errorf("invalid Go pin %s %s", name, version)
	}
	expires, err := time.Parse(time.RFC3339, date)
	if err != nil || expires.UTC().Format(time.RFC3339) != date {
		return overrideTarget{}, fmt.Errorf("expiry %q must be UTC in YYYY-MM-DDTHH:MM:SSZ format", date)
	}
	return overrideTarget{module.Version{Path: name, Version: version}, expires}, nil
}

type overrideKey struct {
	file string
	module.Version
}

func (p dependencyPin) overrideKey() overrideKey {
	return overrideKey{p.file, module.Version{Path: p.name, Version: p.version}}
}

type approvedOverride struct {
	entry   overrideEntry
	expires time.Time
}

type overrideRule struct {
	now       time.Time
	released  func(string, string) (time.Time, error)
	committed func(string, int) (lineCommit, error)
	read      func(rev, name string) (string, error)
	mergeBase func() (string, error)
	requires  func(module.Version) ([]*modfile.Require, error)
	logf      func(string, ...any)
}

func newOverrideRule(root string, now time.Time, released func(string, string) (time.Time, error), committed func(string, int) (lineCommit, error), logf func(string, ...any)) overrideRule {
	target := os.Getenv("GITHUB_BASE_REF")
	if target == "" {
		target = "main"
	}
	return overrideRule{
		now: now, released: released, committed: committed, read: gitOverrideReader(root),
		mergeBase: sync.OnceValues(func() (string, error) {
			ref := "refs/remotes/origin/" + target
			cmd := exec.Command("git", "-C", root, "merge-base", "HEAD", ref)
			cmd.Env = testutil.GitEnv()
			raw, err := cmd.Output()
			if err != nil {
				return "", fmt.Errorf("find merge-base with origin/%s for dependency overrides: %w", target, err)
			}
			return strings.TrimSpace(string(raw)), nil
		}),
		requires: overrideRequirements(getURL), logf: logf,
	}
}

func (r overrideRule) check(raw string, pins []dependencyPin) (func(dependencyPin, lineCommit, time.Time) (bool, error), []string) {
	entries, problems := readOverrides(raw)
	index, more := r.index(entries, pins)
	problems = append(problems, more...)
	return func(p dependencyPin, first lineCommit, eligible time.Time) (bool, error) {
		approved, active := index[p.overrideKey()]
		if !active && (first.commit == "" || r.now.Before(eligible)) {
			return false, nil
		}
		if first.commit != "" {
			saved, err := r.read(first.commit, overrideFile)
			if err != nil {
				return false, err
			}
			oldEntries, _ := readOverrides(saved)
			if active {
				if !slices.ContainsFunc(oldEntries, func(e overrideEntry) bool { return approved.matches(e, p.overrideKey().Version) }) {
					return false, fmt.Errorf("%s:%d: commit the explicit override in the same commit as %s", p.file, p.line, p.what)
				}
			} else {
				historical, err := r.historical(p, first, oldEntries)
				if err != nil {
					return false, err
				}
				approved = historical
			}
		}
		if approved.expires.IsZero() || !first.at.Before(approved.expires) {
			return false, nil
		}
		r.logf("%s:%d explicit override for %s (advisory %s, expires %s): %s", p.file, p.line, p.what, approved.entry.advisory, approved.expires.Format(time.RFC3339), approved.entry.reason)
		return true, nil
	}, problems
}

// Removing an expired required pin must not revoke the other approvals in
// its row. Each pin still needs its original reason and expiry in history.
func (a approvedOverride) matches(saved overrideEntry, pin module.Version) bool {
	return a.entry.file == saved.file && a.entry.advisory == saved.advisory && a.entry.reason == saved.reason &&
		a.entry.targets[0] == saved.targets[0] && slices.Contains(saved.targets, overrideTarget{pin, a.expires})
}

func (r overrideRule) historical(p dependencyPin, first lineCommit, entries []overrideEntry) (approvedOverride, error) {
	var matching []overrideEntry
	for _, e := range entries {
		if e.file == p.file && slices.ContainsFunc(e.targets, func(target overrideTarget) bool { return target.Version == p.overrideKey().Version }) {
			matching = append(matching, e)
		}
	}
	if len(matching) == 0 {
		return approvedOverride{}, nil
	}
	if err := r.validateAgainstBase(p); err != nil {
		return approvedOverride{}, err
	}
	manifest, err := r.read(first.commit, p.file)
	if err != nil {
		return approvedOverride{}, err
	}
	pins, problems := dependencyPins(map[string]string{p.file: manifest})
	if len(problems) != 0 {
		return approvedOverride{}, fmt.Errorf("read %s at %s: %s", p.file, first.commit, strings.Join(problems, "; "))
	}
	r.now = first.at
	r.committed = func(string, int) (lineCommit, error) { return first, nil }
	// The current pin was compared to the target above. The other pins in
	// the recorded row may have moved on since that historical approval.
	r.mergeBase = nil
	// Stale-row warnings name lines in the current file, not this old copy.
	r.logf = func(string, ...any) {}
	index, problems := r.index(matching, pins)
	if len(problems) != 0 {
		return approvedOverride{}, fmt.Errorf("override in %s: %s", first.commit, strings.Join(problems, "; "))
	}
	return index[p.overrideKey()], nil
}

func (r overrideRule) index(entries []overrideEntry, pins []dependencyPin) (map[overrideKey]approvedOverride, []string) {
	index := map[overrideKey]approvedOverride{}
	var problems []string
	for _, e := range entries {
		var entryProblems []string
		stale := 0
		pending := map[overrideKey]approvedOverride{}
		for _, target := range e.targets {
			key := overrideKey{e.file, target.Version}
			if _, seen := index[key]; seen {
				entryProblems = append(entryProblems, fmt.Sprintf("duplicate override for %s", target.Version))
			}
			if _, seen := pending[key]; seen {
				entryProblems = append(entryProblems, fmt.Sprintf("duplicate override for %s", target.Version))
			}
			if err := r.validateTarget(key, target.expires, pins); err != nil {
				if errors.As(err, &staleOverride{}) {
					stale++
				}
				entryProblems = append(entryProblems, err.Error())
			}
			pending[key] = approvedOverride{entry: e, expires: target.expires}
		}
		if stale == len(e.targets) && len(entryProblems) == stale {
			r.logf("warning: %s:%d: every target in this override is past its expiry and its normal 7-day date. The row is expired, safe to delete.", overrideFile, e.line)
			continue
		}
		if len(entryProblems) == 0 && len(e.targets) > 1 {
			entryProblems = append(entryProblems, r.validateRequirements(e)...)
		}
		for _, problem := range entryProblems {
			problems = append(problems, fmt.Sprintf("%s:%d: %s", overrideFile, e.line, problem))
		}
		if len(entryProblems) == 0 {
			for key, approval := range pending {
				index[key] = approval
			}
		}
	}
	return index, problems
}

func (r overrideRule) validateTarget(key overrideKey, expires time.Time, pins []dependencyPin) error {
	var matches []dependencyPin
	for _, p := range pins {
		if p.overrideKey() == key && p.slot != "" {
			matches = append(matches, p)
		}
	}
	if len(matches) == 0 {
		return fmt.Errorf("%s is not pinned in %s as a Go version or unreplaced requirement", key.Version, key.file)
	}
	if _, held := heldModule(key.Path, holds); held {
		return fmt.Errorf("%s is held and cannot take an override", key.Version)
	}
	if !r.now.Before(expires) {
		expired := fmt.Errorf("the override for %s has expired at %s", key.Version, expires.Format(time.RFC3339))
		released, err := r.released(key.Path, key.Version.Version)
		if eligible := released.Add(minReleaseAge); err == nil && !expires.After(eligible) && !r.now.Before(eligible) {
			return staleOverride{expired}
		}
		return expired
	}
	released, err := r.released(key.Path, key.Version.Version)
	if err != nil {
		return err
	}
	if eligible := released.Add(minReleaseAge); expires.After(eligible) {
		return fmt.Errorf("expiry for %s is after normal eligibility at %s", key.Version, eligible.UTC().Format(time.RFC3339))
	}
	for _, p := range matches {
		if err := r.validateUpgrade(p, released, expires); err != nil {
			return err
		}
	}
	return nil
}

func (r overrideRule) validateUpgrade(p dependencyPin, released, expires time.Time) error {
	first, err := r.committed(p.file, p.line)
	if err != nil {
		return err
	}
	if first.at.Before(released) || !first.at.Before(expires) || first.at.After(r.now.Add(clockSkew)) {
		return fmt.Errorf("%s was pinned outside its override period", p.what)
	}
	if err := r.validateAgainstBase(p); err != nil {
		return err
	}
	parent := "HEAD"
	if first.commit != "" {
		parent = first.commit + "^"
	}
	return r.validateAgainstRevision(p, parent)
}

func (r overrideRule) validateAgainstBase(p dependencyPin) error {
	if r.mergeBase == nil {
		return nil
	}
	base, err := r.mergeBase()
	if err != nil {
		return err
	}
	return r.validateAgainstRevision(p, base)
}

func (r overrideRule) validateAgainstRevision(p dependencyPin, rev string) error {
	manifest, err := r.read(rev, p.file)
	if err != nil || manifest == "" {
		return err
	}
	previous, problems := dependencyPins(map[string]string{p.file: manifest})
	if len(problems) != 0 {
		return fmt.Errorf("read prior pins in %s: %s", p.file, strings.Join(problems, "; "))
	}
	for _, old := range previous {
		if old.name != p.name {
			continue
		}
		if p.slot == "require" && old.slot == "" {
			return fmt.Errorf("%s replaced a Go replacement in %s", p.what, p.file)
		}
		if old.slot == p.slot {
			convert := securityException{module: p.name}.vulnerabilityVersion
			if semver.Compare(convert(p.version), convert(old.version)) < 0 {
				return fmt.Errorf("%s would permit a downgrade from %s in %s", p.what, convert(old.version), p.file)
			}
		}
	}
	return nil
}

func (r overrideRule) validateRequirements(e overrideEntry) []string {
	primary := e.targets[0].Version
	requires, err := r.requires(primary)
	if err != nil {
		return []string{err.Error()}
	}
	var problems []string
	for _, target := range e.targets[1:] {
		if !slices.ContainsFunc(requires, func(req *modfile.Require) bool { return req.Mod == target.Version }) {
			problems = append(problems, fmt.Sprintf("%s does not require %s in its go.mod", primary, target.Version))
		}
	}
	return problems
}

func gitOverrideReader(root string) func(string, string) (string, error) {
	cache := map[[2]string]string{}
	return func(rev, file string) (string, error) {
		if path.Clean(file) != file || strings.HasPrefix(file, "../") || strings.HasPrefix(file, "/") {
			return "", fmt.Errorf("invalid override pin file %q", file)
		}
		key := [2]string{rev, file}
		if data, ok := cache[key]; ok {
			return data, nil
		}
		list := exec.Command("git", "--literal-pathspecs", "-C", root, "ls-tree", rev, "--", file)
		list.Env = testutil.GitEnv()
		found, err := list.Output()
		if err != nil {
			return "", fmt.Errorf("read Git tree %s: %w", rev, err)
		}
		if len(found) == 0 {
			cache[key] = ""
			return "", nil
		}
		show := exec.Command("git", "-C", root, "show", rev+":"+file)
		show.Env = testutil.GitEnv()
		raw, err := show.Output()
		if err != nil {
			return "", fmt.Errorf("read %s at %s: %w", file, rev, err)
		}
		cache[key] = string(raw)
		return string(raw), nil
	}
}

func overrideRequirements(get fetcher) func(module.Version) ([]*modfile.Require, error) {
	cache := map[module.Version][]*modfile.Require{}
	return func(m module.Version) ([]*modfile.Require, error) {
		if reqs, ok := cache[m]; ok {
			return reqs, nil
		}
		name, err := module.EscapePath(m.Path)
		if err != nil {
			return nil, err
		}
		version, err := module.EscapeVersion(m.Version)
		if err != nil {
			return nil, err
		}
		raw, err := get("https://proxy.golang.org/" + name + "/@v/" + version + ".mod")
		if err != nil {
			return nil, fmt.Errorf("read go.mod for %s: %w", m, err)
		}
		f, err := modfile.ParseLax(m.Path+"/go.mod", raw, nil)
		if err != nil {
			return nil, err
		}
		if f.Module == nil || f.Module.Mod.Path != m.Path {
			return nil, fmt.Errorf("go.mod for %s declares a different module", m)
		}
		cache[m] = f.Require
		return f.Require, nil
	}
}
