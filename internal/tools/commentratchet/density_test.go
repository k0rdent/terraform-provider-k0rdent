package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func TestInvalidAggregateBaselines(t *testing.T) {
	t.Parallel()
	const (
		path     = "ci/comment-density.tsv"
		provider = "provider\t10\t2\n"
		sdk      = "sdk\t3\n"
		valid    = provider + sdk
	)
	for _, test := range []struct {
		name, path, body, want string
	}{
		{"duplicate", path, valid + "sdk\t4\n", "sdk is listed twice"},
		{"unknown", path, valid + "other\t3\n", `unknown aggregate baseline "other"`},
		{"missing", path, provider, "must list provider and sdk rows"},
		{"no_fields", path, sdk + "provider\n", "want a key and tab-separated counts"},
		{"provider_extra_field", path, sdk + "provider\t10\t2\t1\n", "provider must list Go code lines and comment lines"},
		{"sdk_extra_field", path, provider + "sdk\t3\t1\n", "sdk must list one nonnegative comment-line count"},
		{"absolute", "/" + path, valid, "must be a relative path inside the measured tree"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := fstest.MapFS{path: {Data: []byte(test.body)}}
			got, err := readAggregateBaselines(root, test.path)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got %+v with error %v, want an error containing %q", got, err, test.want)
			}
		})
	}
}

func TestSourceLinesMatchThePeerClassifier(t *testing.T) {
	t.Parallel()
	source := []byte("// package notes\r\npackage a\r\n" +
		"const example = `// this is text\r\n/* text, too */\r\n`\r\n" +
		"/* one comment\r\n\r\nsecond line */\r\n" +
		"var value = /* inline comment */ 1 // trailing comment\r\n")
	got, err := countSourceLines("a.go", source)
	if err != nil {
		t.Fatal(err)
	}
	if want := (sourceLines{code: 5, comments: 3}); got != want {
		t.Fatalf("source lines = %+v, want %+v", got, want)
	}
}

func TestCommentDensityAcceptsAnAbsoluteBaseline(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	put(t, dir, "a.go", "package a\n\n// A documents the function.\nfunc A() {}\nvar value = 1\n")
	put(t, dir, "ci/comment-density.tsv", "provider\t3\t1\nsdk\t0\n")
	git(t, dir, "add", ".")

	var stdout, stderr bytes.Buffer
	args := []string{"-density-baseline", filepath.Join(dir, "ci", "comment-density.tsv")}
	if got := run(args, dir, &stdout, &stderr); got != 0 {
		t.Fatalf("absolute density baseline exit = %d, want 0\nstdout: %s\nstderr: %s", got, stdout.String(), stderr.String())
	}
}

func TestSDKDocsDoNotChangeProviderDensity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	put(t, dir, "a.go", "package a\n\n// A documents the function.\nfunc A() {}\nvar value = 1\n")
	put(t, dir, "ci/comment-density.tsv", "provider\t3\t1\nsdk\t0\n")
	put(t, dir, "internal/k0rdent/api.go", "package k0rdent\n\nfunc B() {}\n")
	git(t, dir, "add", ".")

	var stdout, stderr bytes.Buffer
	if got := run([]string{"-density-baseline", "ci/comment-density.tsv"}, dir, &stdout, &stderr); got != 0 {
		t.Fatalf("provider density before SDK docs: exit %d\n%s%s", got, &stdout, &stderr)
	}
	put(t, dir, "internal/k0rdent/api.go", "package k0rdent\n\n// B documents an exported SDK function.\n// This extra Godoc line stays outside the provider measure.\nfunc B() {}\n")
	stdout.Reset()
	stderr.Reset()
	if got := run([]string{"-density-baseline", "ci/comment-density.tsv"}, dir, &stdout, &stderr); got != 0 {
		t.Fatalf("provider density after SDK docs: exit %d\n%s%s", got, &stdout, &stderr)
	}
	if got, want := stdout.String(), "Go comments: 1 over 3 code lines, 33.333333 per 100\nProvider comment reference: 1 over 3 code lines\n"; got != want {
		t.Fatalf("provider density output %q, want %q", got, want)
	}
}

func TestCommentDensityReportsGrowthInThePeerMeasure(t *testing.T) {
	t.Parallel()
	const source = "package a\n\n// A documents the function.\nfunc A() {}\nvar value = 1\n"
	const reference = "provider\t3\t1\nsdk\t0\n"
	for _, tc := range []struct {
		name, source, warning, wantOutput string
	}{
		{"the recorded ratio passes", source, "", ""},
		{
			"another exported doc line warns", strings.Replace(source, "func A", "// Another line.\nfunc A", 1),
			"warning: provider comment count or density: measured 2 over 3 code lines, recorded 1 over 3 code lines (info only)", "",
		},
		{
			"fewer code lines warn at the same count", strings.TrimSuffix(source, "var value = 1\n"),
			"warning: provider comment count or density: measured 1 over 2 code lines, recorded 1 over 3 code lines (info only)", "",
		},
		{
			"adding code cannot hide more comments",
			source + "// More explanation.\nvar first = 1\nvar second = 2\nvar third = 3\n",
			"warning: provider comment count or density: measured 2 over 6 code lines, recorded 1 over 3 code lines (info only)", "",
		},
		{
			"a higher count warns at a lower ratio",
			source + "// More explanation.\nvar first = 1\nvar second = 2\nvar third = 3\nvar fourth = 4\n",
			"warning: provider comment count or density: measured 2 over 7 code lines, recorded 1 over 3 code lines (info only)", "",
		},
		{
			"a generated marker in a string stays handwritten",
			"package a\n\nvar template = `\n// Code generated by a template. DO NOT EDIT.\n`\n\n// A documents the function.\nfunc A() {}\nvar value = 1\nvar other = 2\n",
			"", "Go comments: 1 over 7 code lines",
		},
		{"a lower count leaves the reference", strings.Replace(source, "// A documents the function.\n", "", 1), "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			git(t, dir, "init", "-q")
			put(t, dir, "a.go", tc.source)
			put(t, dir, "ci/comment-density.tsv", reference)
			put(t, dir, "a_test.go", "excluded from the peer comparison")
			put(t, dir, ".scratch/old.go", "excluded scratch work")
			put(t, dir, "testdata/in.go", "excluded test data")
			put(t, dir, "client.go", "// Code generated by a tool. DO NOT EDIT.\npackage client\n")
			git(t, dir, "add", ".")

			var stdout, stderr bytes.Buffer
			if got := run([]string{"-density-baseline", "ci/comment-density.tsv"}, dir, &stdout, &stderr); got != 0 {
				t.Fatalf("comment density report exit = %d, want 0\n%s%s", got, &stdout, &stderr)
			}
			want := tc.warning
			if want != "" {
				want += "\n"
			}
			if got := stderr.String(); got != want {
				t.Errorf("stderr %q, want %q", got, want)
			}
			if got := readSDKBaselineForTest(t, dir); got != reference {
				t.Errorf("baseline %q, want %q", got, reference)
			}
			if tc.wantOutput != "" && !strings.Contains(stdout.String(), tc.wantOutput) {
				t.Errorf("stdout %q, want it to hold %q", stdout.String(), tc.wantOutput)
			}
		})
	}
}
