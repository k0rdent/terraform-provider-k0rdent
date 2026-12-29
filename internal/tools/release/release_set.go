package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareset"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/releasenotes"
)

const (
	// releaseTypeOption asks for a stricter set than the changed paths need.
	releaseTypeOption = "RELEASE_TYPE"

	stepCarried = "carried forward"
	stepLeftOut = "skipped"

	// upgradeFromPrefix starts the name of a major release's extra upgrade. The
	// rest is the release it starts from.
	upgradeFromPrefix = "upgrade-from-"
)

// otherSupportedReleases are the last releases of the minor versions that still
// get fixes besides the newest one. SECURITY.md promises none.
var otherSupportedReleases []string

// hardwareSet is the part of the required set that a release runs, and what
// happened to the rest.
type hardwareSet struct {
	Type           hardwareset.Type `json:"type"`
	PreviousCommit string           `json:"previous_commit,omitempty"`
	Since          string           `json:"since,omitempty"`
	Reason         string           `json:"reason"`
	NotRun         []stepNotRun     `json:"not_run,omitempty"`
}

type stepNotRun struct {
	Step   string `json:"step"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// planHardwareSet selects steps from the changes between the previous release
// and revision. chosen can require additional steps but can't remove required
// ones.
func planHardwareSet(dir, revision, version string, chosen hardwareset.Type) (hardwareSet, error) {
	tags, err := releaseTags(dir)
	if err != nil {
		return hardwareSet{}, fmt.Errorf("list the earlier releases: %w", err)
	}
	since := hardwareset.Previous(tags, version)
	if version == "" {
		since = hardwareset.Latest(tags)
	}
	plan, err := planSince(dir, revision, version, since)
	if err != nil {
		return hardwareSet{}, err
	}
	set := hardwareSet{Type: plan.Type, Since: since, Reason: plan.Why}
	if since != "" {
		set.PreviousCommit, err = (tagValidation{dir: dir}).tagCommit(since)
		if err != nil {
			return hardwareSet{}, err
		}
	}
	switch {
	case chosen == "" || chosen == plan.Type:
	case !chosen.AtLeast(plan.Type):
		return hardwareSet{}, fmt.Errorf("a %s release isn't enough. This one is %s, because %s", chosen, plan.Type, plan.Why)
	default:
		set.Type, set.Reason = chosen, fmt.Sprintf("it was asked for. The changes need %s, because %s", plan.Type, plan.Why)
	}
	full := hardwareset.LastFull(tags, version)
	history, err := planSince(dir, revision, version, full)
	if err != nil {
		return hardwareSet{}, err
	}
	for _, step := range slices.Concat(tierOneHardwareStages, []string{stepStorage, stepRest}) {
		if !plan.Runs(set.Type, step) {
			set.NotRun = append(set.NotRun, leftOutStep(step, full, history))
		}
	}
	return set, nil
}

func planSince(dir, revision, version, since string) (hardwareset.Plan, error) {
	if since == "" {
		return hardwareset.New(version, "", nil), nil
	}
	changed, err := changedPaths(dir, "refs/tags/"+since, revision)
	if err != nil {
		return hardwareset.Plan{}, fmt.Errorf("compare with %s: %w", since, err)
	}
	return hardwareset.New(version, since, changed), nil
}

// leftOutStep says whether an earlier result still stands. It does when nothing
// the step tests has changed since the last release that needed it.
func leftOutStep(step, full string, history hardwareset.Plan) stepNotRun {
	changed := history.Changed(step)
	switch {
	case full == "":
		return stepNotRun{step, stepLeftOut, "there's no earlier release that needed every step"}
	case changed != "":
		return stepNotRun{step, stepLeftOut, changed + " changed after " + full + ". The release that changed it needed this step"}
	case history.Dependency != "":
		return stepNotRun{step, stepLeftOut, history.Dependency + " changed since " + full + ", and this step doesn't run with it"}
	default:
		return stepNotRun{step, stepCarried, "nothing it tests changed since " + full + ", the last release that needed it"}
	}
}

// steps picks the set's steps out of all of them. A major release adds an
// upgrade from each of the other supported releases.
func (s hardwareSet) steps(all []releaseStep, supported []string) []releaseStep {
	var steps []releaseStep
	for _, step := range all {
		if slices.ContainsFunc(s.NotRun, func(left stepNotRun) bool { return left.Step == step.Step }) {
			continue
		}
		steps = append(steps, step)
		if step.Step != stepUpgradeWalkthroughs || s.Type != hardwareset.Major {
			continue
		}
		for _, release := range supported {
			steps = append(steps, releaseStep{hardwareTerraform, upgradeFromPrefix + release})
		}
	}
	return steps
}

// leftOut is what the set doesn't run. A receipt without a set runs everything.
func (s *hardwareSet) leftOut() []stepNotRun {
	if s == nil {
		return nil
	}
	return s.NotRun
}

func (s *hardwareSet) report() string {
	if s == nil {
		return ""
	}
	var report strings.Builder
	fmt.Fprintf(&report, "\nRelease type: %s, because %s.\n", s.Type, s.Reason)
	if len(s.NotRun) == 0 {
		report.WriteString("It runs every required hardware step.\n")
		return report.String()
	}
	report.WriteString("Required hardware steps that this release doesn't run:\n\n")
	for _, step := range s.NotRun {
		fmt.Fprintf(&report, "  %-16s %-21s %s\n", step.Status, step.Step, step.Reason)
	}
	return report.String()
}

// verifySet returns the steps the receipt has to hold. It works out the set
// again from the tagged commit, so the receipt can't claim a smaller one.
func (r releaseReceipt) verifySet(dir, commit, tag string, all []releaseStep) ([]releaseStep, error) {
	claimed := hardwareSet{Type: hardwareset.Minor}
	if r.Set != nil {
		claimed = *r.Set
	}
	if _, err := hardwareset.Parse(string(claimed.Type)); err != nil {
		return nil, fmt.Errorf("hardware receipt: %w", err)
	}
	want, err := planHardwareSet(dir, commit, releasedVersion(dir, commit, tag), claimed.Type)
	if err != nil {
		return nil, fmt.Errorf("hardware receipt: %w", err)
	}
	if !slices.Equal(claimed.NotRun, want.NotRun) {
		return nil, errors.New("hardware receipt leaves out other steps than the tagged commit allows. " +
			"Check that every earlier release's tag was there for the run")
	}
	steps := want.steps(all, otherSupportedReleases)
	if !samePrevious(r.Set, &want) {
		return nil, errors.Join(errors.New("hardware receipt does not match the previous release tag and commit"), verifyHardwareReceipt(r, steps, tag, dir, true))
	}
	return steps, nil
}

// releasedVersion uses the tag or, before tagging, the newest dated changelog
// version. If that version already belongs to a different commit, it returns ""
// and the runner uses the full set.
func releasedVersion(dir, revision, tag string) string {
	if tag != "" {
		return tag
	}
	changelog, err := proofBlob(dir, revision, "CHANGELOG.md")
	if err != nil {
		return ""
	}
	releases := releasenotes.Releases(changelog)
	if len(releases) == 0 {
		return ""
	}
	version := "v" + releases[0]
	tagged, err := releaseTree(dir, "refs/tags/"+version)
	if err != nil {
		return version
	}
	if tree, err := releaseTree(dir, revision); err != nil || tree != tagged {
		return ""
	}
	return version
}

// changedPaths lists the files that differ between two revisions.
func changedPaths(dir, before, after string) ([]string, error) {
	left, err := releaseTree(dir, before)
	if err != nil {
		return nil, err
	}
	right, err := releaseTree(dir, after)
	if err != nil {
		return nil, err
	}
	changed, err := treeChanges(dir, "", left, right)
	slices.Sort(changed)
	return changed, err
}

// treeChanges compares two trees, either of which can be "" for a directory
// that only the other one has.
func treeChanges(dir, prefix, left, right string) ([]string, error) {
	before, err := treeEntries(dir, left)
	if err != nil {
		return nil, err
	}
	after, err := treeEntries(dir, right)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, entries := range []map[string]treeEntry{before, after} {
		for name := range entries {
			names[name] = true
		}
	}
	var changed []string
	for name := range names {
		was, is := before[name], after[name]
		if was == is {
			continue
		}
		if was.isDirectory() || is.isDirectory() {
			inside, err := treeChanges(dir, prefix+name+"/", was.directory(), is.directory())
			if err != nil {
				return nil, err
			}
			changed = append(changed, inside...)
		}
		if was.name != "" && !was.isDirectory() || is.name != "" && !is.isDirectory() {
			changed = append(changed, prefix+name)
		}
	}
	return changed, nil
}

func treeEntries(dir, tree string) (map[string]treeEntry, error) {
	if tree == "" {
		return map[string]treeEntry{}, nil
	}
	entries, err := readTree(dir, tree)
	byName := make(map[string]treeEntry, len(entries))
	for _, entry := range entries {
		byName[entry.name] = entry
	}
	return byName, err
}

func (e treeEntry) isDirectory() bool { return e.mode == gitDirectoryMode }

func (e treeEntry) directory() string {
	if e.isDirectory() {
		return e.object
	}
	return ""
}
