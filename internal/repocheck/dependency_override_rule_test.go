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
)

func TestExplicitDependencyOverride(t *testing.T) {
	t.Parallel()
	const sponsor = "example.com/fix"
	const required = "example.com/required"
	for _, c := range []struct {
		name, version, old, requiredVersion, want string
		listed, entry, absent                     bool
		expiryDays                                int
	}{
		{"named pin passes", "v1.2.0", "v1.1.0", "", "", false, true, false, 7},
		{"listed requirement passes", "v1.2.0", "v1.1.0", "v1.1.0", "", true, true, false, 7},
		{"unlisted requirement fails", "v1.2.0", "v1.1.0", "v1.1.0", required, false, true, false, 7},
		{"unlisted pin fails", "v1.2.0", "v1.1.0", "", sponsor, false, false, false, 7},
		{"expired entry fails", "v1.2.0", "v1.1.0", "", "has expired", false, true, false, 3},
		{"late expiry fails", "v1.2.0", "v1.1.0", "", "after normal eligibility", false, true, false, 8},
		{"other version fails", "v1.3.0", "v1.1.0", "", "v1.2.0 is not pinned", false, true, false, 7},
		{"downgrade fails", "v1.2.0", "v1.3.0", "", "would permit a downgrade", false, true, false, 7},
		{"missing pin fails", "v1.2.0", "v1.1.0", "", "v1.2.0 is not pinned", false, true, true, 7},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			release := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			now := release.Add(4 * 24 * time.Hour)
			const file = "ci/check/go.mod"
			manifest := "module example.com/check\n"
			if !c.absent {
				manifest += "require " + sponsor + " " + c.version + "\n"
			}
			if c.requiredVersion != "" {
				manifest += "require " + required + " " + c.requiredVersion + "\n"
			}
			pins, problems := dependencyPins(map[string]string{file: manifest})
			var releases []releaseRecord
			for _, p := range pins {
				releases = append(releases, releaseRecord{kind: p.kind, name: p.name, version: p.version, tag: p.tag, released: release})
			}
			committed := func(string, int) (lineCommit, error) { return lineCommit{at: now, commit: "pin"}, nil }
			legacy := func(string) ([]securityException, error) { return nil, nil }
			var raw string
			if c.entry {
				deps := "-"
				if c.listed {
					deps = required + "@v1.1.0@2026-12-08T00:00:00Z"
				}
				expires := release.Add(time.Duration(c.expiryDays) * 24 * time.Hour).Format(time.RFC3339)
				raw = fmt.Sprintf("%s %s v1.2.0 %s GO-2026-1234 %s Explicit override for this test.", file, sponsor, expires, deps)
			}
			rule := overrideRule{now: now, released: fetchedReleaseTime(releases), committed: committed, logf: t.Logf,
				read: func(rev, name string) (string, error) {
					if rev == "pin" && name == overrideFile {
						return raw, nil
					}
					if rev == "pin" && name == file {
						return manifest, nil
					}
					if rev == "pin^" && name == file {
						return "module example.com/check\nrequire " + sponsor + " " + c.old + "\n", nil
					}
					return "", fmt.Errorf("unexpected read of %s at %s", name, rev)
				},
				requires: func(v module.Version) ([]*modfile.Require, error) {
					if v.Path != sponsor || v.Version != "v1.2.0" {
						return nil, fmt.Errorf("unexpected module %s", v)
					}
					return []*modfile.Require{{Mod: module.Version{Path: required, Version: "v1.1.0"}}}, nil
				},
			}
			apply, more := rule.check(raw, pins)
			problems = append(problems, more...)
			problems = append(problems, dependencyAgeProblems(pins, releases, committed, now, nil, legacy, apply)...)
			if c.want == "" && len(problems) != 0 || c.want != "" && !strings.Contains(strings.Join(problems, "\n"), c.want) {
				t.Fatalf("want %q, got %v", c.want, problems)
			}
		})
	}
}

func TestExplicitOverrideChecksRequirementsAndHistory(t *testing.T) {
	t.Parallel()
	const (
		file     = "go.mod"
		manifest = "module example.com/app\nrequire example.com/fix v1.2.0\nrequire example.com/required v1.1.0\n"
		expiry   = "2026-12-08T00:00:00Z"
		entry    = "go.mod example.com/fix v1.2.0 " + expiry + " GO-2026-1234 example.com/required@v1.1.0@" + expiry + " Explicit override fixture."
	)
	for _, c := range []struct {
		name, current, atPin, requiredVersion, refusal string
		pastEligibility                                bool
	}{
		{"requirement differs upstream", entry, entry, "v1.2.0", "does not require example.com/required@v1.1.0", false},
		{"entry added after pin", entry, "", "v1.1.0", "in the same commit", false},
		{"removed entry before eligibility", "", entry, "v1.1.0", "A version has to be 7 days old", false},
		{"historical entry after eligibility", "", entry, "v1.1.0", "", true},
		{"historical entry missing after eligibility", "", "", "v1.1.0", "A version has to be 7 days old", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			release := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			pinned := release.Add(4 * 24 * time.Hour)
			now := pinned
			if c.pastEligibility {
				now = release.Add(minReleaseAge)
			}
			pins, problems := dependencyPins(map[string]string{file: manifest})
			var dates []releaseRecord
			for _, pin := range pins {
				dates = append(dates, releaseRecord{kind: pin.kind, name: pin.name, version: pin.version, tag: pin.tag, released: release})
			}
			committed := func(string, int) (lineCommit, error) { return lineCommit{at: pinned, commit: "pin"}, nil }
			rule := overrideRule{now: now, released: fetchedReleaseTime(dates), committed: committed, logf: t.Logf,
				read: func(rev, name string) (string, error) {
					switch {
					case rev == "pin" && name == overrideFile:
						return c.atPin, nil
					case rev == "pin" && name == file:
						return manifest, nil
					case rev == "pin^" && name == file:
						return "module example.com/app\nrequire example.com/fix v1.1.0\n", nil
					default:
						return "", fmt.Errorf("unexpected read of %s at %s", name, rev)
					}
				},
				requires: func(module.Version) ([]*modfile.Require, error) {
					return []*modfile.Require{{Mod: module.Version{Path: "example.com/required", Version: c.requiredVersion}}}, nil
				},
			}
			allow, more := rule.check(c.current, pins)
			problems = append(problems, more...)
			none := func(string) ([]securityException, error) { return nil, nil }
			problems = append(problems, dependencyAgeProblems(pins, dates, committed, now, nil, none, allow)...)
			if c.refusal == "" && len(problems) != 0 || c.refusal != "" && !strings.Contains(strings.Join(problems, "\n"), c.refusal) {
				t.Fatalf("want %q, got %v", c.refusal, problems)
			}
		})
	}
}

// An expired row stops causing a failure and warns only once every target it
// names is past its normal 7-day date. Otherwise it fails as before. The
// pinning-commit checks still apply, so a pin made after the expiry fails even
// when the row warns. The clock sits one second either side of the expiry and
// of each target's 7-day date.
func TestExpiredOverrideWarnsOncePastNormalDate(t *testing.T) {
	t.Parallel()
	const (
		fix     = "go.mod example.com/fix v1.2.0 2026-12-06T00:00:00Z GO-2026-1234 "
		pair    = fix + "example.com/required@v1.1.0@2026-12-11T00:00:00Z Explicit override fixture."
		single  = fix + "- Explicit override fixture."
		expired = "the override for example.com/fix@v1.2.0 has expired"
		warning = "warning: " + overrideFile + ":1: every target in this override is past its expiry and its normal 7-day date. The row is expired, safe to delete."
	)
	release := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	day := func(d int, offset time.Duration) time.Time {
		return release.Add(time.Duration(d)*24*time.Hour + offset)
	}
	for _, c := range []struct {
		name, current string
		pinned, now   time.Time
		refusal       string
		warns         bool
	}{
		{"before expiry the override applies", single, day(4, 0), day(5, -time.Second), "", false},
		{"expired and still young fails", single, day(4, 0), day(5, time.Second), expired, false},
		{"expired and young until the normal date fails", single, day(4, 0), day(7, -time.Second), expired, false},
		{"expired and past the normal date warns and passes", single, day(4, 0), day(7, time.Second), "", true},
		{"new pin after expiry fails while young", single, day(5, time.Second), day(7, -time.Second), expired, false},
		{"new pin after expiry fails past the normal date", single, day(5, time.Second), day(7, time.Second), expired, true},
		// Review r1 MEDIUM: a live requirement keeps the row failing, so the
		// stale primary is never called safe to delete on its own.
		{"a live requirement keeps the row failing", pair, day(4, 0), day(7, time.Second), expired, false},
		{"the row fails until the requirement's normal date", pair, day(4, 0), day(10, -time.Second), expired, false},
		{"the row warns and passes once every target is past its date", pair, day(4, 0), day(10, time.Second), "", true},
		// Review r1 LOW: a second row repeating the stale primary gets no
		// way around the live requirement.
		{"rows repeating a stale primary fail", pair + "\n" + single, day(4, 0), day(7, time.Second), expired, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			manifest, previous, atPin := "module example.com/app\nrequire example.com/fix v1.2.0\n", "module example.com/app\nrequire example.com/fix v1.1.0\n", single
			if strings.Contains(c.current, "required") {
				manifest, previous, atPin = manifest+"require example.com/required v1.1.0\n", previous+"require example.com/required v1.0.0\n", pair
			}
			pins, problems := dependencyPins(map[string]string{"go.mod": manifest})
			dates := []releaseRecord{{kind: "module", name: "example.com/fix", version: "v1.2.0", released: release}, {kind: "module", name: "example.com/required", version: "v1.1.0", released: day(3, 0)}}
			committed := func(string, int) (lineCommit, error) { return lineCommit{at: c.pinned, commit: "pin"}, nil }
			var logged []string
			rule := overrideRule{now: c.now, released: fetchedReleaseTime(dates), committed: committed,
				logf: func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) },
				read: func(rev, name string) (string, error) {
					files := map[string]string{"pin " + overrideFile: atPin, "pin go.mod": manifest, "pin^ go.mod": previous}
					if text, ok := files[rev+" "+name]; ok {
						return text, nil
					}
					return "", fmt.Errorf("unexpected read of %s at %s", name, rev)
				},
				requires: func(module.Version) ([]*modfile.Require, error) {
					return []*modfile.Require{{Mod: module.Version{Path: "example.com/required", Version: "v1.1.0"}}}, nil
				},
			}
			allow, more := rule.check(c.current, pins)
			problems = append(problems, more...)
			none := func(string) ([]securityException, error) { return nil, nil }
			problems = append(problems, dependencyAgeProblems(pins, dates, committed, c.now, nil, none, allow)...)
			if c.refusal == "" && len(problems) != 0 || c.refusal != "" && !strings.Contains(strings.Join(problems, "\n"), c.refusal) {
				t.Fatalf("want %q, got %v", c.refusal, problems)
			}
			if warned := strings.Contains(strings.Join(logged, "\n"), warning); warned != c.warns {
				t.Fatalf("warned %t, want %t: %q", warned, c.warns, logged)
			}
		})
	}
}

func TestExplicitOverrideRejectsDowngradeFromTarget(t *testing.T) {
	t.Parallel()
	for _, steps := range []struct {
		name         string
		intermediate bool
	}{
		{"one commit", false},
		{"two commits", true},
	} {
		t.Run(steps.name, func(t *testing.T) {
			t.Parallel()
			const entry = "go.mod example.com/fix v1.2.0 2026-12-08T00:00:00Z GO-2026-1234 - Explicit override fixture.\n"
			dir := t.TempDir()
			write := func(file, text string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			manifest := func(v string) string { return "module example.com/app\nrequire example.com/fix " + v + "\n" }
			commit := func(message string) {
				t.Helper()
				gitInScratch(t, dir, "add", ".")
				gitInScratch(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "-qm", message)
			}
			gitInScratch(t, dir, "init", "-q")
			write("go.mod", manifest("v1.3.0"))
			commit("target pin")
			base := strings.TrimSpace(gitInScratch(t, dir, "rev-parse", "HEAD"))
			gitInScratch(t, dir, "update-ref", "refs/remotes/origin/main", base)
			if target := os.Getenv("GITHUB_BASE_REF"); target != "" {
				gitInScratch(t, dir, "update-ref", "refs/remotes/origin/"+target, base)
			}
			if steps.intermediate {
				write("go.mod", manifest("v1.1.0"))
				commit("intermediate older pin")
			}
			write("go.mod", manifest("v1.2.0"))
			if err := os.Mkdir(filepath.Join(dir, "ci"), 0o700); err != nil {
				t.Fatal(err)
			}
			write(overrideFile, entry)
			commit("young pin plus override")
			head := strings.TrimSpace(gitInScratch(t, dir, "rev-parse", "HEAD"))
			pins, problems := dependencyPins(map[string]string{"go.mod": manifest("v1.2.0")})
			release := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			now := release.Add(4 * 24 * time.Hour)
			dates := []releaseRecord{{kind: "module", name: "example.com/fix", version: "v1.2.0", released: release}}
			committed := func(string, int) (lineCommit, error) { return lineCommit{at: now, commit: head}, nil }
			rule := newOverrideRule(dir, now, fetchedReleaseTime(dates), committed, t.Logf)
			allow, more := rule.check(entry, pins)
			problems = append(problems, more...)
			none := func(string) ([]securityException, error) { return nil, nil }
			problems = append(problems, dependencyAgeProblems(pins, dates, committed, now, nil, none, allow)...)
			if !strings.Contains(strings.Join(problems, "\n"), "would permit a downgrade from v1.3.0") {
				t.Fatalf("expected the target's v1.3.0 to prevent the downgrade, got %v", problems)
			}
		})
	}
}
