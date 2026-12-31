package main

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// The kind receipt names the tree the run started on, and the release proof
// takes checks from it. So every step has to run on that tree.
func TestAKindRunStaysOnItsSource(t *testing.T) {
	const (
		unanswered = pipelineTestPrefix + "UnansweredWrite"
		record     = recordDirectory + "/" + kindRecordName
		pausing    = testmatrix.PipelineTestPrefix + "DeleteWhileCreating"
		edit       = "echo changed >>source.go"
	)
	for _, tc := range []struct{ name, during, change, refusal string }{
		{"nothing changes", "", "", ""},
		{"its own record", "make", "echo changed >>" + record, ""},
		{"the hardware record", "make", "echo changed >>" + recordDirectory + "/" + hardwareRecordName, "no longer clean"},
		{"a file while Make runs", "make", edit, "no longer clean"},
		{"a file while the last fixture runs", kindFixtureScale, edit, "no longer clean"},
		{"a new file", kindFixtureScale, "echo new >new.go", "no longer clean"},
		{"another commit", kindFixtureScale, edit + " && git -c user.name=t -c user.email=t@example.invalid -c commit.gpgsign=false commit -qam Edit", "HEAD or tree changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, bin := t.TempDir(), t.TempDir()
			t.Chdir(repo)
			clearScratchGitEnvironment(t)
			testGit(t, repo, "init", "-q")
			if err := os.MkdirAll(recordDirectory, 0o700); err != nil {
				t.Fatal(err)
			}
			for name, body := range map[string]string{
				".go-release-version": strings.TrimPrefix(runtime.Version(), "go"),
				"source.go":           "package source\n",
				record:                "{}\n",
				recordDirectory + "/" + hardwareRecordName: "{}\n",
			} {
				if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			testGit(t, repo, "add", ".")
			testGit(t, repo, "commit", "-qm", "Provider source")

			change := func(during string) string {
				if tc.during == during {
					return tc.change + "\n"
				}
				return ""
			}
			pipeline := append([]string{pausing, unanswered, pipelineKilledUpdate, testmatrix.PipelineScaleFromZeroTest}, failedCreateCases...)
			var passes string
			for _, name := range pipeline {
				passes += "echo '--- PASS: " + name + " (0.1s)'\n"
			}
			fixture := "#!/bin/sh\ncase \" $* \" in *\" " + kindFixtureScale + " \"*) :\n" + change(kindFixtureScale) + ";; esac\n" + passes
			// The runner builds its fixture with Go. This one gets a script instead.
			build := "#!/bin/sh\n[ \"$1\" != run ] || exit 0\nwhile [ \"$1\" != -o ]; do shift; done\ncp \"$(dirname \"$0\")/fixture\" \"$2\"\n"
			for name, body := range map[string]string{"make": "#!/bin/sh\n" + change("make") + passes, "go": build, "fixture": fixture} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

			driver := hardwareReleaseDriver{do: env{"PATH": os.Getenv("PATH"), "HOME": t.TempDir()}, directory: t.TempDir(), cliDir: bin, report: io.Discard,
				pipeline: pipeline}
			receipt, err := driver.startKindReceipt(testGit(t, repo, "rev-parse", "HEAD^{tree}"))
			if err != nil {
				t.Fatal(err)
			}
			passed, err := runKindPartsInOrder(t.Context(), &driver, "localhost:8080", []releaseStep{{hardwareTerraform, stepPipeline}}, &receipt)
			if tc.refusal == "" {
				if err != nil || len(passed) != 1 {
					t.Fatalf("the run stopped with %v after %+v", err, passed)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.refusal) || len(passed) != 0 {
				t.Errorf("the run returned %v with %+v, want %q and no part passed", err, passed, tc.refusal)
			}
		})
	}
}
