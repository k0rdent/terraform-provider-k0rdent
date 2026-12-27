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

const Hashing = 2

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

var gapResources = map[string][]string{
	"subnet-cidr":   {"subnet"},
	"no-file-store": {"file_store"},
	gapNoHosts:      {"instance_group", "vpc_peering"},
}

const gapNoHosts = "no-hosts"

var gaps = []string{"subnet-cidr", "no-file-store", gapNoHosts}

type pathLists struct{ fake, code, skip []string }

func readPathLists(tree string) (pathLists, error) {
	file := filepath.Join(tree, pathsFile)
	raw, err := os.ReadFile(file) //nolint:gosec // the tree being checked
	if err != nil || len(raw) == 0 {
		return pathLists{}, fmt.Errorf("%s has no %s, which says what the real-API record's hashes cover. A tree from before it can't be checked: add the file and run make real-api-check on it", tree, pathsFile)
	}
	var l pathLists
	entries, err := parseRecordPaths(file, raw)
	if err != nil {
		return l, err
	}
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

func parseRecordPaths(file string, raw []byte) ([][2]string, error) {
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
			return nil, fmt.Errorf("%s: the %s line names no path", file, kind)
		case strings.ContainsFunc(path, func(r rune) bool { return r == '#' || unicode.IsSpace(r) }):
			return nil, fmt.Errorf("%s: %q has a # or a space in its path. Put one path a line, and comments on lines of their own", file, kind+" "+path)
		}
		entries = append(entries, [2]string{kind, path})
	}
	return entries, nil
}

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
	specs := append([]string{}, l.fake...)
	if kind == "code" {
		specs = append(specs, l.code...)
	}
	for _, path := range l.skip {
		specs = append(specs, ":!:"+path)
	}
	out, err := git(tree, "", append([]string{"ls-files", "--cached", "--others", "--exclude-standard", "--"}, specs...)...)
	if err != nil {
		return "", err
	}
	var files []string
	for _, f := range slices.Compact(slices.Sorted(slices.Values(strings.Split(strings.TrimSuffix(out, "\n"), "\n")))) {
		if st, statErr := os.Stat(filepath.Join(tree, f)); f != "" && statErr == nil && st.Mode().IsRegular() {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return hashBlob("")
	}
	hashes, err := git(tree, strings.Join(files, "\n")+"\n", "hash-object", "--stdin-paths")
	if err != nil {
		return "", err
	}
	var listing strings.Builder
	for i, blob := range strings.Fields(hashes) {
		digest, digestErr := blobForVersion(tree, files[i], blob, version)
		if digestErr != nil {
			return "", digestErr
		}
		fmt.Fprintf(&listing, "%s %s\n", digest, files[i])
	}
	return hashBlob(listing.String())
}

func blobForVersion(tree, path, gitBlob string, version int) (string, error) {
	if version < 2 || !strings.HasSuffix(path, ".go") {
		return gitBlob, nil
	}
	src, err := os.ReadFile(filepath.Join(tree, path)) //nolint:gosec // the tree being checked
	if err != nil {
		return "", err
	}
	return gitBlobHash(goTokens(path, src)), nil
}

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

type hashes struct {
	fake, code, fakeList, codeList string
	destroyInventory               bool
	peeringInventory               bool
	managedCoverage                bool
}

func treeHashes(tree string, code bool, version int) (hashes, error) {
	var h hashes
	l, err := readPathLists(tree)
	if err != nil {
		return h, err
	}
	h.destroyInventory = slices.Contains(l.fake, inventoryFile)
	h.peeringInventory = slices.Contains(l.fake, peeringFixture)
	h.managedCoverage = slices.Contains(l.fake, managedResourceFloor)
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

func isDirective(c string) bool {
	for _, p := range []string{"//go:", "//line ", "// +build", "//export ", "/*line "} {
		if strings.HasPrefix(c, p) {
			return true
		}
	}
	return false
}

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

func withoutGitRepoEnv(env []string) []string {
	return slices.DeleteFunc(env, func(v string) bool {
		key, _, _ := strings.Cut(v, "=")
		return key == "GIT_DIR" || key == "GIT_WORK_TREE" || key == "GIT_INDEX_FILE"
	})
}

func git(dir, stdin string, args ...string) (string, error) {
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.Command("git", args...)
	cmd.Env = withoutGitRepoEnv(os.Environ())
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, stderr.String())
	}
	return string(out), nil
}

func WantAPIVersion(tree string) (string, error) {
	file := filepath.Join(tree, apiVersionFile)
	raw, err := os.ReadFile(file) //nolint:gosec // the tree being checked
	if err != nil || len(raw) == 0 {
		return "", fmt.Errorf("%s is missing. It names the API version the provider is tested against, such as v1.3.0-rc.5", file)
	}
	return strings.Join(strings.Fields(string(raw)), ""), nil
}

type Record struct {
	Fake          string            `json:"fake"`
	Code          string            `json:"code"`
	Hashing       any               `json:"hashing"`
	Lists         map[string]string `json:"lists"`
	APIVersion    string            `json:"api_version"`
	Terraform     string            `json:"terraform,omitempty"`
	Steps         orderedSteps      `json:"steps"`
	Managed       []string          `json:"managed_resources,omitempty"`
	LandscapeGaps []string          `json:"landscape_gaps"`
	Ran           string            `json:"ran"`
}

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
	problems, err := recordProblems(tree, r, h, want, release, sameHashing)
	if err != nil {
		return err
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
	if h.managedCoverage {
		out.Printf("Kind exercised %d managed resource types: %s\n", len(r.Managed), strings.Join(r.Managed, ", "))
	}
	if !release {
		return nil
	}
	return reportRemainingCoverage(tree, r.LandscapeGaps, h.code, want, out)
}

func recordProblems(tree string, r Record, h hashes, want string, release, sameHashing bool) ([]string, error) {
	problems := hashProblems(r, h, release, sameHashing)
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
		standalonePeering := h.peeringInventory && slices.Contains(r.LandscapeGaps, gapNoHosts)
		missing, err := missingDestroyChecks(tree, r.Steps, standalonePeering)
		if err != nil {
			return nil, err
		}
		if len(missing) > 0 {
			problems = append(problems, "the record is missing destroy inventories: "+strings.Join(missing, ", "))
		}
	}
	if err := h.requireManagedResources(tree, r.Managed); err != nil {
		problems = append(problems, err.Error())
	}
	return problems, nil
}

func hashProblems(r Record, h hashes, release, sameHashing bool) []string {
	if !sameHashing {
		return []string{fmt.Sprintf("the record was hashed by version %s of the hashing, which this check doesn't know (it knows 1 and 2), so the hashes cannot match", str(r.Hashing))}
	}
	var problems []string
	problems = appendHashProblem(problems, "fake", r.Lists["fake"], h.fakeList, r.Fake, h.fake,
		"the fake, the API client or the real-API check changed since the last run")
	if release {
		problems = appendHashProblem(problems, "code", r.Lists["code"], h.codeList, r.Code, h.code,
			"this release has code the last run did not")
	}
	return problems
}

func appendHashProblem(problems []string, kind, recordList, treeList, recordDigest, treeDigest, changed string) []string {
	switch {
	case recordList != treeList:
		return append(problems, fmt.Sprintf("the paths the %s hash covers, in %s, changed since the last run (record %s, tree %s)", kind, pathsFile, recordList, treeList))
	case recordDigest != treeDigest:
		return append(problems, fmt.Sprintf("%s (record %s, tree %s)", changed, recordDigest, treeDigest))
	}
	return problems
}

func reportRemainingCoverage(tree string, landscapeGaps []string, code, want string, out *cliout.Writer) error {
	var kindOnly []string
	for _, gap := range landscapeGaps {
		resources, known := gapResources[gap]
		if !known {
			kindOnly = append(kindOnly, gap)
		}
		for _, resource := range resources {
			kindOnly = append(kindOnly, provider.ResourceName(resource))
		}
	}
	kindOnly = slices.Compact(slices.Sorted(slices.Values(kindOnly)))
	covered, err := reportHardwareRecord(tree, code, want, out)
	if err != nil {
		return err
	}
	missing := slices.DeleteFunc(kindOnly, func(resource string) bool {
		return slices.Contains(covered, resource)
	})
	if len(missing) > 0 {
		out.Println("kind only, no hardware for: " + strings.Join(missing, ", "))
	}
	return nil
}

func reportHardwareRecord(tree, code, want string, out *cliout.Writer) ([]string, error) {
	var hw HardwareRecord
	if err := readJSON(filepath.Join(tree, hwRecordFile), &hw); errors.Is(err, os.ErrNotExist) {
		out.Println("hardware record: none")
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("%s: %w", hwRecordFile, err)
	}
	if hw.Code != code {
		out.Printf("hardware record: API %s on %s, run %s, ran other code than this release\n", hw.APIVersion, hw.Landscape, hw.Ran)
		return nil, nil
	}
	covered := hw.Covered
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
	out.Printf("hardware record: API %s (%s) on %s, %s, covers this release: %s\n", hw.APIVersion, hw.APIVersionSource, hw.Landscape, ran, strings.Join(covered, ", "))
	if hw.APIVersion != want {
		out.Printf("hardware record: ran API %s, and %s says %s\n", hw.APIVersion, apiVersionFile, want)
	}
	return covered, nil
}

func missingDestroyChecks(tree string, steps orderedSteps, standalonePeering bool) ([]string, error) {
	dirs, err := walkthrough.Dirs(filepath.Join(tree, "examples", "walkthrough"))
	if err != nil {
		return nil, err
	}
	want := []string{"real/destroy inventory"}
	if standalonePeering {
		want = append(want, "real/"+peeringDestroyStep+" inventory")
	}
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

func now() string { return time.Now().UTC().Format("2006-01-02T15:04:05Z") }

func WriteRecord(tree, api, cli string, landscapeGaps []string, inventories orderedSteps, managedResources []string) error {
	r := Record{Hashing: Hashing, Lists: map[string]string{}, APIVersion: api, Terraform: cli,
		Steps: orderedSteps{{"fake drift", "PASS"}, {"live", "PASS"}}, LandscapeGaps: append([]string{}, landscapeGaps...),
		Managed: managedResources, Ran: now()}
	r.Steps = append(r.Steps, inventories...)
	h, err := treeHashes(tree, true, Hashing)
	if err != nil {
		return err
	}
	if err := h.requireManagedResources(tree, r.Managed); err != nil {
		return err
	}
	r.Fake, r.Code, r.Lists["fake"], r.Lists["code"] = h.fake, h.code, h.fakeList, h.codeList
	return writeJSON(filepath.Join(tree, recordFile), r)
}

func mergeHardwareRecord(path string, r HardwareRecord, run HardwareRun) error {
	var old HardwareRecord
	r.Covered, r.Runs = run.Covered, []HardwareRun{run}
	if err := readJSON(path, &old); err == nil && old.Code == r.Code && old.APIVersion == r.APIVersion &&
		old.Landscape == r.Landscape && old.Landscape != "hardware" && r.Landscape != "hardware" {
		r.Covered = slices.Compact(slices.Sorted(slices.Values(append(append([]string{}, old.Covered...), run.Covered...))))
		r.Runs = append(slices.DeleteFunc(old.Runs, func(o HardwareRun) bool { return o.ID == run.ID }), run)
	}
	if r.Covered == nil {
		r.Covered = []string{}
	}
	r.Build, r.Ran = run.Build, run.Ran
	return writeJSON(path, r)
}
