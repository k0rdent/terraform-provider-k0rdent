// Package hardwareset selects hardware steps from the release version and
// changed paths. An override can only add steps. With smallerSets off, every
// release runs every step.
package hardwareset

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"golang.org/x/mod/semver"
)

// smallerSets lets a security or patch release leave out steps. It's off because
// the rules in paths.go still leave out steps that test some shared code. Only a
// test turns it on.
var smallerSets = false

// AllowSmallerSets turns smallerSets on until t ends. Only a test has a
// testing.TB to pass. A parallel test can't call it, since every test shares it.
func AllowSmallerSets(t testing.TB) {
	was := smallerSets
	smallerSets = true
	t.Cleanup(func() { smallerSets = was })
}

// Type classifies releases in order of increasing test requirements. Each type
// includes all the steps required by the preceding type.
type Type string

const (
	// Security changes only Go, a dependency, a workflow, or the changelog.
	Security Type = "security"
	// Patch changes the provider without changing a schema or saved state.
	Patch Type = "patch"
	// Minor changes a schema or saved state. It runs every step.
	Minor Type = "minor"
	// Major raises the major version. It also upgrades from each other minor
	// version that still gets fixes.
	Major Type = "major"
)

var order = []Type{Security, Patch, Minor, Major}

// Parse reads the name of a type.
func Parse(name string) (Type, error) {
	if t := Type(name); slices.Contains(order, t) {
		return t, nil
	}
	return "", fmt.Errorf("release type %q isn't security, patch, minor or major", name)
}

// AtLeast is whether t needs everything that other needs.
func (t Type) AtLeast(other Type) bool {
	return slices.Index(order, t) >= slices.Index(order, other)
}

// Plan is what a release changed since an earlier one, and what that asks of
// the hardware run.
type Plan struct {
	Type Type
	// Why records the reason for selecting Type.
	Why string
	// Dependency is a changed file that picks the Go version or a dependency.
	Dependency string
	steps      map[string]string
	every      string
}

// New compares version with the release named since. changed lists the paths
// that differ between them. Without an earlier release nothing can be left out.
func New(version, since string, changed []string) Plan {
	switch {
	case version == "":
		return Plan{Type: Minor, Why: "its version isn't known. Date it in CHANGELOG.md or set RELEASE_TAG"}
	case since == "":
		return Plan{Type: Minor, Why: "there's no earlier release to compare with"}
	}
	p := Plan{Type: Security, Why: "nothing but Go, dependencies, workflows and the changelog changed since " + since,
		steps: map[string]string{}}
	switch {
	case semver.Major(version) != semver.Major(since):
		p.raise(Major, version+" raises the major version of "+since)
	case semver.MajorMinor(version) != semver.MajorMinor(since):
		p.raise(Minor, version+" raises the minor version of "+since)
	}
	for _, path := range changed {
		p.add(path, since)
	}
	return p
}

func (p *Plan) raise(t Type, why string) {
	if !p.Type.AtLeast(t) {
		p.Type, p.Why = t, why
	}
}

func (p *Plan) add(path, since string) {
	need := needs(path)
	p.raise(need.kind, path+" changed since "+since)
	if need.dependency && p.Dependency == "" {
		p.Dependency = path
	}
	if need.every && p.every == "" {
		p.every = path
	}
	for _, step := range need.steps {
		if p.steps[step] == "" {
			p.steps[step] = path
		}
	}
}

// Changed returns the first changed path covered by step, or "" if none
// matches.
func (p Plan) Changed(step string) string {
	if path := p.steps[step]; path != "" {
		return path
	}
	return p.every
}

// Runs is whether a release of type t runs step. t is the plan's own type or a
// stricter one. Every release runs every step while smallerSets is off.
func (p Plan) Runs(t Type, step string) bool {
	return !smallerSets || t.AtLeast(Minor) || slices.Contains(always, step) || p.Changed(step) != ""
}

// Previous is the newest final release before version, or "".
func Previous(tags []string, version string) string {
	if !semver.IsValid(version) {
		return ""
	}
	return latest(tags, version)
}

// Latest is the newest final tag when the candidate has no version yet.
func Latest(tags []string) string { return latest(tags, "") }

func latest(tags []string, version string) string {
	previous := ""
	for _, tag := range tags {
		if !final(tag) || version != "" && semver.Compare(tag, version) >= 0 {
			continue
		}
		if previous == "" || semver.Compare(tag, previous) > 0 {
			previous = tag
		}
	}
	return previous
}

// LastFull is the last release before version that needed every step: the first
// one of its minor version. It's "" when tags has no such release.
func LastFull(tags []string, version string) string {
	if first := semver.MajorMinor(version) + ".0"; slices.Contains(tags, first) && semver.Compare(first, version) < 0 {
		return first
	}
	return ""
}

func final(tag string) bool {
	return semver.Canonical(tag) == tag && !strings.ContainsAny(tag, "-+")
}
