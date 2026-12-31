package realapi

import (
	"bytes"
	"cmp"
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

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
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
	raw, err := readTreeFile(tree, pathsFile)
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
			out, err := listRecordFiles(tree, false, []string{e[1]})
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
	out, err := listRecordFiles(tree, true, specs)
	if err != nil {
		return "", err
	}
	var files []string
	for _, f := range slices.Compact(slices.Sorted(slices.Values(strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")))) {
		if f == "" {
			continue
		}
		st, statErr := os.Stat(filepath.Join(tree, f))
		if statErr != nil {
			return "", fmt.Errorf("stat %s: %w", f, statErr)
		}
		if st.Mode().IsRegular() {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return hashBlob("")
	}
	hashes, err := hashFileBatches(tree, files)
	if err != nil {
		return "", err
	}
	var listing strings.Builder
	for i, blob := range hashes {
		digest, digestErr := blobForVersion(tree, files[i], blob, version)
		if digestErr != nil {
			return "", digestErr
		}
		fmt.Fprintf(&listing, "%s %s\n", digest, files[i])
	}
	return hashBlob(listing.String())
}

func hashFileBatches(tree string, files []string) ([]string, error) {
	const maxArgumentBytes = 128 << 10
	var hashes []string
	for start := 0; start < len(files); {
		size, end := 0, start
		for end < len(files) && (end == start || size+len(files[end])+1 <= maxArgumentBytes) {
			size += len(files[end]) + 1
			end++
		}
		out, err := hashRecordFiles(tree, files[start:end])
		if err != nil {
			return nil, err
		}
		batch := strings.Fields(out)
		if len(batch) != end-start {
			return nil, errors.New("git hash-object returned the wrong number of hashes")
		}
		for _, id := range batch {
			if _, err := execpath.GitObjectID(id); err != nil {
				return nil, err
			}
		}
		hashes = append(hashes, batch...)
		start = end
	}
	return hashes, nil
}

func blobForVersion(tree, path, gitBlob string, version int) (string, error) {
	if version < 2 || !strings.HasSuffix(path, ".go") {
		return gitBlob, nil
	}
	src, err := readTreeFile(tree, path)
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
	return plumbing.ComputeHash(plumbing.BlobObject, b).String()
}

func hashBlob(s string) (string, error) {
	return gitBlobHash([]byte(s)), nil
}

func withoutGitRepoEnv(env []string) []string {
	return slices.DeleteFunc(env, func(v string) bool {
		key, _, _ := strings.Cut(v, "=")
		return key == "GIT_DIR" || key == "GIT_WORK_TREE" || key == "GIT_INDEX_FILE"
	})
}

func listRecordFiles(dir string, nul bool, specs []string) (string, error) {
	if nul {
		// #nosec G204 -- recordGitOutput checks the Git operation, pins the absolute Git path, and disables fsmonitor. Pathspecs follow --.
		return recordGitOutput(dir, exec.Command("git", append([]string{"ls-files", "--cached", "--others", "--exclude-standard", "-z", "--"}, specs...)...))
	}
	// #nosec G204 -- recordGitOutput checks the Git operation, pins the absolute Git path, and disables fsmonitor. Pathspecs follow --.
	return recordGitOutput(dir, exec.Command("git", append([]string{"ls-files", "--cached", "--others", "--exclude-standard", "--"}, specs...)...))
}

func hashRecordFiles(dir string, files []string) (string, error) {
	// Git honors checkouts' clean filters and line-ending attributes for file operands.
	// #nosec G204 -- recordGitOutput checks the Git operation, pins the absolute Git path, and disables fsmonitor. Filenames follow -- and Git honors the checkout's clean filters.
	return recordGitOutput(dir, exec.Command("git", append([]string{"hash-object", "--"}, files...)...))
}

func recordGitOutput(dir string, cmd *exec.Cmd) (string, error) {
	args := cmd.Args[1:]
	if err := execpath.CheckGitOperation(args); err != nil {
		return "", err
	}
	if err := execpath.Pin(cmd); err != nil {
		return "", err
	}
	cmd.Args = append([]string{cmd.Args[0], "-c", "core.fsmonitor=false"}, args...)
	cmd.Dir = dir
	cmd.Env = withoutGitRepoEnv(os.Environ())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, stderr.String())
	}
	return string(out), nil
}

func WantAPIVersion(tree string) (string, error) {
	file := filepath.Join(tree, apiVersionFile)
	raw, err := readTreeFile(tree, apiVersionFile)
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
	*s = orderedSteps{}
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
	// FakeDrift is the run's own comparison. The record's step sums them up.
	FakeDrift string `json:"fake_drift,omitempty"`
}

func readJSON(tree, path string, v any) error {
	raw, err := readTreeFile(tree, path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

func writeJSON(tree, path string, v any) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	file, err := openRunFile(tree, path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY)
	if err != nil {
		return err
	}
	_, writeErr := b.WriteTo(file)
	return errors.Join(writeErr, file.Close())
}

func str(v any) string {
	if v == nil {
		return "None"
	}
	return fmt.Sprint(v)
}

type recordCheck string

const (
	verifyFake        recordCheck = "verify"
	verifyKindRelease recordCheck = "verify-kind-release"
	verifyRelease     recordCheck = "verify-release"
)

func CheckRecord(tree string, release bool, stdout io.Writer) error {
	if release {
		return checkRecord(tree, verifyRelease, stdout)
	}
	return checkRecord(tree, verifyFake, stdout)
}

func checkRecord(tree string, check recordCheck, stdout io.Writer) (err error) {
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
	if rerr := readJSON(tree, recordFile, &r); errors.Is(rerr, os.ErrNotExist) {
		return fmt.Errorf("no %s. Run make real-api-check against a kind stack running API %s, then commit the record", recordFile, want)
	} else if rerr != nil {
		return fmt.Errorf("%s: %w", recordFile, rerr)
	}
	release := check != verifyFake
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
	return reportRemainingCoverage(tree, r.LandscapeGaps, h.code, want, check == verifyRelease, out)
}

func recordProblems(tree string, r Record, h hashes, want string, release, sameHashing bool) ([]string, error) {
	problems := hashProblems(r, h, release, sameHashing)
	if r.APIVersion != want {
		problems = append(problems, fmt.Sprintf("the last run was against API %s, and %s says %s", r.APIVersion, apiVersionFile, want))
	}
	problems = append(problems, recordStepProblems(r, release)...)
	if h.destroyInventory {
		inventoryProblems, err := recordDestroyProblems(tree, r, h)
		if err != nil {
			return nil, err
		}
		problems = append(problems, inventoryProblems...)
	}
	if err := h.requireManagedResources(tree, r.Managed); err != nil {
		problems = append(problems, err.Error())
	}
	return problems, nil
}

func recordStepProblems(r Record, release bool) []string {
	var problems, failed []string
	for _, s := range r.Steps {
		if s[1] != "PASS" {
			failed = append(failed, s[0])
		}
	}
	if len(failed) > 0 || len(r.Steps) == 0 {
		problems = append(problems, "the record has steps that did not pass: "+cmpOr(strings.Join(failed, ", "), "none recorded"))
	}
	if !release {
		return problems
	}
	var missing []string
	for _, required := range []string{"live", "fake drift"} {
		if !slices.ContainsFunc(r.Steps, func(step [2]string) bool { return step[0] == required && step[1] == "PASS" }) {
			missing = append(missing, required)
		}
	}
	if len(missing) > 0 {
		problems = append(problems, "the record is missing required passing steps: "+strings.Join(missing, ", "))
	}
	return problems
}

func recordDestroyProblems(tree string, r Record, h hashes) ([]string, error) {
	standalonePeering := h.peeringInventory && slices.Contains(r.LandscapeGaps, gapNoHosts)
	missing, err := missingDestroyChecks(tree, r.Steps, standalonePeering)
	if err != nil {
		return nil, err
	}
	if len(missing) == 0 {
		return nil, nil
	}
	return []string{"the record is missing destroy inventories: " + strings.Join(missing, ", ")}, nil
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

func reportRemainingCoverage(tree string, landscapeGaps []string, code, want string, requireHardware bool, out *cliout.Writer) error {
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
		message := "kind only, no hardware for: " + strings.Join(missing, ", ")
		if requireHardware {
			return errors.New(message)
		}
		out.Println(message)
	}
	return nil
}

func reportHardwareRecord(tree, code, want string, out *cliout.Writer) ([]string, error) {
	var hw HardwareRecord
	if err := readJSON(tree, hwRecordFile, &hw); errors.Is(err, os.ErrNotExist) {
		out.Println("hardware record: none")
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("%s: %w", hwRecordFile, err)
	}
	if hw.Code != code {
		since, err := recordCarriedFrom(tree)
		if err != nil {
			out.Printf("hardware record: could not verify coverage from an earlier release: %v\n", err)
			return nil, nil
		}
		if since == "" {
			out.Printf("hardware record: API %s on %s, run %s, ran other code than this release\n", hw.APIVersion, hw.Landscape, hw.Ran)
			return nil, nil
		}
		out.Printf("hardware record: carried forward from %s. Nothing it covers changed since then\n", since)
	}
	if hw.APIVersion == "" || hw.APIVersion != want {
		out.Printf("hardware record: ran API %s, and %s says %s\n", hw.APIVersion, apiVersionFile, want)
		return nil, nil
	}
	if !hw.passedSteps() {
		out.Println("hardware record: missing or unsuccessful steps")
		return nil, nil
	}
	hw.Runs = latestHardwareRuns(hw.Runs)
	covered := hw.resources()
	if len(covered) == 0 {
		out.Println("hardware record: no resources covered")
		return nil, nil
	}
	var ids []string
	for _, run := range hw.Runs {
		if run.ID != "" {
			ids = append(ids, run.ID)
		} else {
			ids = append(ids, "unnamed run")
		}
	}
	ran := "run " + hw.Ran
	if len(ids) > 0 {
		ran = "runs " + strings.Join(ids, ", ")
	}
	out.Printf("hardware record: API %s (%s) on %s, %s, covers this release: %s\n", hw.APIVersion, hw.APIVersionSource, hw.Landscape, ran, strings.Join(covered, ", "))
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
	return writeJSON(tree, recordFile, r)
}

func (hw HardwareRecord) passedSteps() bool {
	// Early records did not list individual steps.
	if hw.Steps == nil {
		return true
	}
	return len(hw.Steps) == 2 && slices.Contains(hw.Steps, [2]string{stepWalkthroughs, "PASS"}) &&
		slices.Contains(hw.Steps, [2]string{stepFakeDrift, "PASS"})
}

// A later run with the same ID replaces the earlier result. Older records
// without IDs cannot be matched to a particular run.
func latestHardwareRuns(runs []HardwareRun) []HardwareRun {
	last := make(map[string]int)
	for i, run := range runs {
		last[run.ID] = i
	}
	var kept []HardwareRun
	for i, run := range runs {
		if run.ID == "" || last[run.ID] == i {
			kept = append(kept, run)
		}
	}
	return kept
}

func (hw HardwareRecord) resources() []string {
	covered := hw.Covered
	if len(hw.Runs) > 0 {
		covered = nil
		for _, run := range hw.Runs {
			covered = append(covered, run.Covered...)
		}
	}
	return slices.Compact(slices.Sorted(slices.Values(covered)))
}

func (hw HardwareRecord) canMerge(old HardwareRecord) bool {
	return hw.Code != "" && hw.Code == old.Code && hw.APIVersion != "" && hw.APIVersion == old.APIVersion &&
		hw.Landscape != "" && hw.Landscape != "hardware" && hw.Landscape == old.Landscape && old.mergeable() && hw.mergeable()
}

// mergeable reports whether all steps passed or the walkthroughs passed and at
// least one run recorded a nonpassing comparison.
func (hw HardwareRecord) mergeable() bool {
	return hw.passedSteps() || slices.Contains(hw.Steps, [2]string{stepWalkthroughs, "PASS"}) &&
		slices.ContainsFunc(hw.Runs, HardwareRun.unproven)
}

func (run HardwareRun) unproven() bool { return run.FakeDrift != "" && run.FakeDrift != "PASS" }

// sumComparisons marks the overall comparison as failed if any run has a
// nonempty comparison result other than PASS.
func (hw *HardwareRecord) sumComparisons() {
	verdict := "PASS"
	if slices.ContainsFunc(hw.Runs, HardwareRun.unproven) {
		verdict = "FAIL"
	}
	for i := range hw.Steps {
		if hw.Steps[i][0] == stepFakeDrift {
			hw.Steps[i][1] = verdict
		}
	}
}

func mergeHardwareRecord(tree, path string, r HardwareRecord, run HardwareRun) error {
	var old HardwareRecord
	r.Runs = []HardwareRun{run}
	if err := readJSON(tree, path, &old); err == nil && r.canMerge(old) {
		if len(old.Runs) == 0 && len(old.Covered) > 0 {
			old.Runs = []HardwareRun{{Ran: old.Ran, Build: old.Build, Covered: old.Covered}}
		}
		r.Runs = latestHardwareRuns(append(old.Runs, run))
	}
	r.sumComparisons()
	r.Covered = r.resources()
	if r.Covered == nil {
		r.Covered = []string{}
	}
	r.Build, r.Ran = run.Build, run.Ran
	return writeJSON(tree, path, r)
}
