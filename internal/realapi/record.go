package realapi

import (
	"bytes"
	"cmp"
	"crypto/sha1" //nolint:gosec // git object ids
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/scanner"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

// The record holds two hashes, because it vouches for two things.
//
// The fake hash covers what decides whether the fake answers like the real
// API: the fake, the API client and its spec, fakedrift, the accepted
// differences, the lifecycle and this check. Every pull request is held to
// it, with the API version, so a change to the fake or a new API version needs
// a new run, and a change to the provider alone doesn't: its tests run
// against a fake that's known to match.
//
// The code hash covers everything the real API runs against: the fake hash's
// files, the provider, make live and the walkthroughs. Only a release is held
// to it, so each release has run end to end against the real API without
// every merge asking for a run.
//
// ci/real-api/paths lists what each hash covers, and the check reads it from
// the tree it hashes, so a release branch's tag is hashed by that branch's own
// lists.

// Hashing is how TreeHash and ListHash make a hash. A record names the one it
// was made with, and is checked by that one, since a release branch's tag is
// checked by main's code. Version 2 hashes a Go file by its tokens, so a
// comment change, which can't change what the code does, doesn't need a new
// run. Directives such as //go:build still count.
const Hashing = 2

// knownHashing is every version a committed record can name.
func knownHashing(v string) (int, bool) {
	switch v {
	case "1":
		return 1, true
	case "2":
		return 2, true
	}
	return 0, false
}

const (
	pathsFile      = "ci/real-api/paths"
	inventoryFile  = "internal/realapi/inventory.go"
	apiVersionFile = "ci/real-api/api-version"
	recordFile     = "ci/real-api/record.json"
	hwRecordFile   = "ci/real-api/hardware-record.json"
)

// gapResources are the resources each landscape gap leaves without a run on
// the real API, which a release names unless a hardware run covers them.
var gapResources = map[string][]string{
	"subnet-cidr":   {"subnet"},
	"no-file-store": {"file_store"},
	"no-hosts":      {"instance_group", "vpc_peering"},
}

// gaps are what a stack can't do that a walkthrough asks for, in the order
// the check names them.
var gaps = []string{"subnet-cidr", "no-file-store", "no-hosts"}

type pathLists struct{ fake, code, skip []string }

// readPathLists reads tree's ci/real-api/paths. An entry has to be one path
// that matches a file in tree: a typo or a comment after it would otherwise
// shrink what a hash covers, silently.
func readPathLists(tree string) (pathLists, error) {
	file := filepath.Join(tree, pathsFile)
	raw, err := os.ReadFile(file) //nolint:gosec // the tree being checked
	if err != nil || len(raw) == 0 {
		return pathLists{}, fmt.Errorf("%s has no %s, which says what the real-API record's hashes cover. A tree from before it can't be checked: add the file and run make real-api-check on it", tree, pathsFile)
	}
	var l pathLists
	var entries [][2]string
	for _, line := range strings.Split(string(raw), "\n") {
		kind, path := strings.TrimSpace(line), ""
		if i := strings.IndexFunc(kind, unicode.IsSpace); i >= 0 {
			kind, path = kind[:i], strings.TrimSpace(kind[i:])
		}
		switch {
		case kind == "" || strings.HasPrefix(kind, "#"):
			continue
		case path == "":
			return l, fmt.Errorf("%s: the %s line names no path", file, kind)
		case strings.ContainsFunc(path, func(r rune) bool { return r == '#' || unicode.IsSpace(r) }):
			return l, fmt.Errorf("%s: %q has a # or a space in its path. Put one path a line, and comments on lines of their own", file, kind+" "+path)
		}
		entries = append(entries, [2]string{kind, path})
	}
	// Each entry is matched on its own, all at once.
	matched := make([]bool, len(entries))
	var wg sync.WaitGroup
	for i, e := range entries {
		wg.Go(func() {
			out, err := git(tree, "", "ls-files", "--cached", "--others", "--exclude-standard", "--", e[1])
			matched[i] = err == nil && out != ""
		})
	}
	wg.Wait()
	for i, e := range entries {
		kind, path := e[0], e[1]
		if !matched[i] {
			return l, fmt.Errorf("%s: %q matches no file in %s. Fix the path, or drop the line", file, kind+" "+path, tree)
		}
		switch kind {
		case "fake":
			l.fake = append(l.fake, path)
		case "code":
			l.code = append(l.code, path)
		case "skip":
			l.skip = append(l.skip, path)
		default:
			return l, fmt.Errorf("%s: a line starts with %s, want fake, code or skip", file, kind)
		}
	}
	if len(l.fake) == 0 {
		return l, fmt.Errorf("%s lists nothing for the fake hash", file)
	}
	return l, nil
}

// entries are the lines of the list a hash covers: its own and the fake's
// paths, and the skipped ones.
func (l pathLists) entries(kind string) []string {
	var out []string
	add := func(k string, ps []string) {
		for _, p := range ps {
			out = append(out, k+" "+p)
		}
	}
	add("fake", l.fake)
	if kind == "code" {
		add("code", l.code)
	}
	add("skip", l.skip)
	return out
}

func checkKind(kind string) error {
	if kind != "fake" && kind != "code" {
		return fmt.Errorf("no hash named %s, want fake or code", kind)
	}
	return nil
}

// TreeHash is one hash over every file the fake or code hash covers, as
// tree's working tree holds them, so a run before the commit and CI after it
// agree: each file's blob hash and path, a line each in byte order, hashed as
// a blob.
func TreeHash(kind, tree string) (string, error) {
	l, err := readPathLists(tree)
	if err != nil {
		return "", err
	}
	return l.treeHash(kind, tree, Hashing)
}

func (l pathLists) treeHash(kind, tree string, version int) (string, error) {
	if err := checkKind(kind); err != nil {
		return "", err
	}
	var specs []string
	for _, e := range l.entries(kind) {
		k, p, _ := strings.Cut(e, " ")
		if k == "skip" {
			p = ":!:" + p
		}
		specs = append(specs, p)
	}
	out, err := git(tree, "", append([]string{"ls-files", "--cached", "--others", "--exclude-standard", "--"}, specs...)...)
	if err != nil {
		return "", err
	}
	var files []string
	for _, f := range slices.Compact(slices.Sorted(slices.Values(strings.Split(strings.TrimSuffix(out, "\n"), "\n")))) {
		if st, err := os.Stat(filepath.Join(tree, f)); f != "" && err == nil && st.Mode().IsRegular() {
			files = append(files, f)
		}
	}
	var listing strings.Builder
	if len(files) > 0 {
		hashes, err := git(tree, strings.Join(files, "\n")+"\n", "hash-object", "--stdin-paths")
		if err != nil {
			return "", err
		}
		for i, h := range strings.Fields(hashes) {
			if version >= 2 && strings.HasSuffix(files[i], ".go") {
				src, err := os.ReadFile(filepath.Join(tree, files[i])) //nolint:gosec // the tree being checked
				if err != nil {
					return "", err
				}
				h = gitBlobHash(goTokens(files[i], src))
			}
			fmt.Fprintf(&listing, "%s %s\n", h, files[i])
		}
	}
	return hashBlob(listing.String())
}

// ListHash is a hash of the entries the fake or code hash covers, as tree's
// ci/real-api/paths lists them, in any order.
func ListHash(kind, tree string) (string, error) {
	l, err := readPathLists(tree)
	if err != nil {
		return "", err
	}
	return l.listHash(kind)
}

func (l pathLists) listHash(kind string) (string, error) {
	if err := checkKind(kind); err != nil {
		return "", err
	}
	return hashBlob(strings.Join(slices.Compact(slices.Sorted(slices.Values(l.entries(kind)))), "\n") + "\n")
}

// hashes are a tree's four: the fake and code hashes, and the digests of
// their lists.
type hashes struct {
	fake, code, fakeList, codeList string
	destroyInventory               bool
}

// treeHashes reads tree's lists once and makes its hashes, the code hash and
// its list only with code.
func treeHashes(tree string, code bool, version int) (hashes, error) {
	var h hashes
	l, err := readPathLists(tree)
	if err != nil {
		return h, err
	}
	h.destroyInventory = slices.Contains(l.fake, inventoryFile)
	if h.fake, err = l.treeHash("fake", tree, version); err != nil {
		return h, err
	}
	if h.fakeList, err = l.listHash("fake"); err != nil || !code {
		return h, err
	}
	if h.code, err = l.treeHash("code", tree, version); err != nil {
		return h, err
	}
	h.codeList, err = l.listHash("code")
	return h, err
}

// goTokens is a Go file as its tokens, one a line, without its comments
// but with its directives. A file that doesn't scan is taken as it is.
func goTokens(name string, src []byte) []byte {
	fset := token.NewFileSet()
	var s scanner.Scanner
	bad := false
	s.Init(fset.AddFile(name, -1, len(src)), src, func(token.Position, string) { bad = true }, scanner.ScanComments)
	var b bytes.Buffer
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		switch {
		case tok == token.COMMENT && !isDirective(lit):
			continue
		case tok == token.SEMICOLON:
			lit = ""
		}
		b.WriteString(tok.String())
		if lit != "" {
			b.WriteByte(' ')
			b.WriteString(lit)
		}
		b.WriteByte('\n')
	}
	if bad {
		return src
	}
	return b.Bytes()
}

// isDirective says whether a comment is one the toolchain reads.
func isDirective(c string) bool {
	for _, p := range []string{"//go:", "//line ", "// +build", "//export ", "/*line "} {
		if strings.HasPrefix(c, p) {
			return true
		}
	}
	return false
}

// gitBlobHash is the hash git gives a file holding b.
func gitBlobHash(b []byte) string {
	h := sha1.New() //nolint:gosec // git's object id, not a security hash
	h.Write(fmt.Appendf(nil, "blob %d\x00", len(b)))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

func hashBlob(s string) (string, error) {
	out, err := git("", s, "hash-object", "--stdin")
	return strings.TrimSpace(out), err
}

// git runs git in dir with stdin, and returns its stdout.
func git(dir, stdin string, args ...string) (string, error) {
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.Command("git", args...)
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, stderr.String())
	}
	return string(out), nil
}

// WantAPIVersion is the API version tree is tested against.
func WantAPIVersion(tree string) (string, error) {
	file := filepath.Join(tree, apiVersionFile)
	raw, err := os.ReadFile(file) //nolint:gosec // the tree being checked
	if err != nil || len(raw) == 0 {
		return "", fmt.Errorf("%s is missing. It names the API version the provider is tested against, such as v1.3.0-rc.5", file)
	}
	return strings.Join(strings.Fields(string(raw)), ""), nil
}

// Record is ci/real-api/record.json, in the order the check writes it.
type Record struct {
	Fake          string            `json:"fake"`
	Code          string            `json:"code"`
	Hashing       any               `json:"hashing"`
	Lists         map[string]string `json:"lists"`
	APIVersion    string            `json:"api_version"`
	Terraform     string            `json:"terraform,omitempty"`
	Steps         orderedSteps      `json:"steps"`
	LandscapeGaps []string          `json:"landscape_gaps"`
	Ran           string            `json:"ran"`
}

// orderedSteps keeps the steps in the order the record lists them, so a
// failure names them in that order.
type orderedSteps [][2]string

func (s *orderedSteps) UnmarshalJSON(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return fmt.Errorf("steps is not an object: %w", err)
	}
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return err
		}
		var v any
		if err := d.Decode(&v); err != nil {
			return err
		}
		*s = append(*s, [2]string{fmt.Sprint(k), fmt.Sprint(v)})
	}
	return nil
}

func (s orderedSteps) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, kv := range s {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(kv[0])
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(kv[1])
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// HardwareRecord is ci/real-api/hardware-record.json.
type HardwareRecord struct {
	Landscape        string            `json:"landscape"`
	APIVersion       string            `json:"api_version"`
	APIVersionSource string            `json:"api_version_source"`
	ProviderTracks   string            `json:"provider_tracks,omitempty"`
	Fake             string            `json:"fake,omitempty"`
	Code             string            `json:"code"`
	Terraform        string            `json:"terraform,omitempty"`
	Steps            orderedSteps      `json:"steps,omitempty"`
	Build            map[string]string `json:"build,omitempty"`
	Covered          []string          `json:"covered"`
	Runs             []HardwareRun     `json:"runs,omitempty"`
	Ran              string            `json:"ran"`
	Took             string            `json:"took,omitempty"`
}

// HardwareRun is one run a hardware record names.
type HardwareRun struct {
	ID      string            `json:"id"`
	Ran     string            `json:"ran"`
	Build   map[string]string `json:"build,omitempty"`
	Covered []string          `json:"covered"`
}

func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path) //nolint:gosec // a record in the tree being checked
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

// writeJSON writes v indented, with a newline, as the records have always
// been written.
func writeJSON(path string, v any) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	return os.WriteFile(path, b.Bytes(), 0o644) //nolint:gosec // a record committed to the tree
}

func str(v any) string {
	if v == nil {
		return "None"
	}
	return fmt.Sprint(v)
}

// CheckRecord fails unless tree's record passed, names tree's API version
// and its fake hash, and with release its code hash too. What it vouches for
// goes to stdout, and a failed write fails the check. A release also says which resources only kind ran, and which a
// hardware record for its code covers, and doesn't fail on it: the release
// decides.
func CheckRecord(tree string, release bool, stdout io.Writer) (err error) {
	out := cliout.New(stdout)
	defer func() {
		if err == nil {
			err = out.Err()
		}
	}()
	want, err := WantAPIVersion(tree)
	if err != nil {
		return err
	}
	var r Record
	if rerr := readJSON(filepath.Join(tree, recordFile), &r); errors.Is(rerr, os.ErrNotExist) {
		return fmt.Errorf("no %s. Run make real-api-check against a kind stack running API %s, then commit the record", recordFile, want)
	} else if rerr != nil {
		return fmt.Errorf("%s: %w", recordFile, rerr)
	}
	version, sameHashing := knownHashing(str(r.Hashing))
	h, err := treeHashes(tree, release, cmp.Or(version, Hashing))
	if err != nil {
		return err
	}
	fake, code, fakeList, codeList := h.fake, h.code, h.fakeList, h.codeList
	var problems []string
	// What a hash covers, and how it is made, are checked before the hash,
	// so a change to either is named as that and not as a change to the code.
	switch {
	case !sameHashing:
		problems = append(problems, fmt.Sprintf("the record was hashed by version %s of the hashing, which this check doesn't know (it knows 1 and 2), so the hashes cannot match", str(r.Hashing)))
	case r.Lists["fake"] != fakeList:
		problems = append(problems, fmt.Sprintf("the paths the fake hash covers, in %s, changed since the last run (record %s, tree %s)", pathsFile, r.Lists["fake"], fakeList))
	case r.Fake != fake:
		problems = append(problems, fmt.Sprintf("the fake, the API client or the real-API check changed since the last run (record %s, tree %s)", r.Fake, fake))
	}
	if release && sameHashing {
		switch {
		case r.Lists["code"] != codeList:
			problems = append(problems, fmt.Sprintf("the paths the code hash covers, in %s, changed since the last run (record %s, tree %s)", pathsFile, r.Lists["code"], codeList))
		case r.Code != code:
			problems = append(problems, fmt.Sprintf("this release has code the last run did not (record %s, tree %s)", r.Code, code))
		}
	}
	if r.APIVersion != want {
		problems = append(problems, fmt.Sprintf("the last run was against API %s, and %s says %s", r.APIVersion, apiVersionFile, want))
	}
	var failed []string
	for _, s := range r.Steps {
		if s[1] != "PASS" {
			failed = append(failed, s[0])
		}
	}
	if len(failed) > 0 || len(r.Steps) == 0 {
		problems = append(problems, "the record has steps that did not pass: "+cmpOr(strings.Join(failed, ", "), "none recorded"))
	}
	if h.destroyInventory {
		missing, err := missingDestroyChecks(tree, r.Steps)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			problems = append(problems, "the record is missing destroy inventories: "+strings.Join(missing, ", "))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("real-api record: %s\nRun make real-api-check against a kind stack running API %s, then commit %s",
			strings.Join(problems, "\nreal-api record: "), want, recordFile)
	}
	scope, without := "fake", ""
	if release {
		scope = "release"
	}
	if len(r.LandscapeGaps) > 0 {
		without = ", without: " + strings.Join(r.LandscapeGaps, ", ")
	}
	out.Printf("real-api record: API %s, run %s, covers this %s%s\n", want, r.Ran, scope, without)
	if !release {
		return nil
	}
	var kindOnly []string
	for _, g := range r.LandscapeGaps {
		res, known := gapResources[g]
		if !known {
			kindOnly = append(kindOnly, g)
		}
		for _, x := range res {
			kindOnly = append(kindOnly, provider.ResourceName(x))
		}
	}
	kindOnly = slices.Compact(slices.Sorted(slices.Values(kindOnly)))
	var hw HardwareRecord
	var covered []string
	switch err := readJSON(filepath.Join(tree, hwRecordFile), &hw); {
	case errors.Is(err, os.ErrNotExist):
		out.Println("hardware record: none")
	case err != nil:
		return fmt.Errorf("%s: %w", hwRecordFile, err)
	case hw.Code != code:
		out.Printf("hardware record: API %s on %s, run %s, ran other code than this release\n", hw.APIVersion, hw.Landscape, hw.Ran)
	default:
		// covered is the union of every run the record names, so a landscape
		// whose quota fits the walkthrough only in pieces still covers it all.
		covered = hw.Covered
		var ids []string
		for _, run := range hw.Runs {
			if len(hw.Covered) == 0 {
				covered = append(covered, run.Covered...)
			}
			if run.ID != "" {
				ids = append(ids, run.ID)
			}
		}
		covered = slices.Compact(slices.Sorted(slices.Values(covered)))
		ran := "run " + hw.Ran
		if len(ids) > 0 {
			ran = "runs " + strings.Join(ids, ", ")
		}
		out.Printf("hardware record: API %s (%s) on %s, %s, covers this release: %s\n",
			hw.APIVersion, hw.APIVersionSource, hw.Landscape, ran, strings.Join(covered, ", "))
		if hw.APIVersion != want {
			out.Printf("hardware record: ran API %s, and %s says %s\n", hw.APIVersion, apiVersionFile, want)
		}
	}
	var missing []string
	for _, res := range kindOnly {
		if !slices.Contains(covered, res) {
			missing = append(missing, res)
		}
	}
	if len(missing) > 0 {
		out.Println("kind only, no hardware for: " + strings.Join(missing, ", "))
	}
	return nil
}

func missingDestroyChecks(tree string, steps orderedSteps) ([]string, error) {
	dirs, err := walkthrough.Dirs(filepath.Join(tree, "examples", "walkthrough"))
	if err != nil {
		return nil, err
	}
	want := []string{"real/destroy inventory"}
	for _, dir := range dirs {
		step := "real-walkthrough/" + dir + "-destroy"
		if walkthroughOwnProject(dir) {
			want = append(want, step+"-resources inventory")
		}
		want = append(want, step+" inventory")
	}
	return slices.DeleteFunc(want, func(name string) bool {
		return slices.ContainsFunc(steps, func(s [2]string) bool { return s[0] == name })
	}), nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// now is when a record says it ran.
func now() string { return time.Now().UTC().Format("2006-01-02T15:04:05Z") }

// WriteRecord writes tree's record of a run that passed, against API version
// api, with the landscape's gaps and the CLI's version line.
func WriteRecord(tree, api, cli string, landscapeGaps []string, inventories orderedSteps) error {
	r := Record{Hashing: Hashing, Lists: map[string]string{}, APIVersion: api, Terraform: cli,
		Steps: orderedSteps{{"fake drift", "PASS"}, {"live", "PASS"}}, LandscapeGaps: append([]string{}, landscapeGaps...), Ran: now()}
	r.Steps = append(r.Steps, inventories...)
	h, err := treeHashes(tree, true, Hashing)
	if err != nil {
		return err
	}
	r.Fake, r.Code, r.Lists["fake"], r.Lists["code"] = h.fake, h.code, h.fakeList, h.codeList
	return writeJSON(filepath.Join(tree, recordFile), r)
}

// mergeHardwareRecord adds run to the hardware record at path. An earlier run
// on the same code keeps what it covered: a landscape whose quota fits only
// part of the walkthrough runs it in pieces, and the record holds the union so
// a release still names every resource a run covered.
func mergeHardwareRecord(path string, r HardwareRecord, run HardwareRun) error {
	var old HardwareRecord
	r.Covered, r.Runs = run.Covered, []HardwareRun{run}
	if err := readJSON(path, &old); err == nil && old.Code == r.Code {
		r.Covered = slices.Compact(slices.Sorted(slices.Values(append(append([]string{}, old.Covered...), run.Covered...))))
		r.Runs = append(slices.DeleteFunc(old.Runs, func(o HardwareRun) bool { return o.ID == run.ID }), run)
	}
	if r.Covered == nil {
		r.Covered = []string{}
	}
	r.Build, r.Ran = run.Build, run.Ran
	return writeJSON(path, r)
}
