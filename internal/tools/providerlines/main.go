// Command providerlines measures CRUD lines and their managed-resource share.
// Pass an extracted repository tree as the only argument. The JSON report
// includes the source files and their ownership shares for parity checks. Use
// -ratchet to compare product size against a checked-in baseline.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
)

type report struct {
	Managed                 int          `json:"managedResources"`
	Code                    int          `json:"code"`
	Comments                int          `json:"comments"`
	ProviderLines           int          `json:"providerLines"`
	SDKClientLines          int          `json:"sdkClientLines"`
	SDKFakeLines            int          `json:"sdkFakeLines"`
	TestedAttributes        int          `json:"testedAttributes"`
	RawCRUD                 int          `json:"rawCRUD"`
	WeightedCRUD            float64      `json:"weightedCRUD"`
	WeightedCRUDPerResource float64      `json:"weightedCRUDPerResource"`
	UnitsPerLine            float64      `json:"unitsPerLine,omitempty"`
	Files                   []sourceFile `json:"files"`
	ScopeWarning            string       `json:"scopeWarning,omitempty"`
	uncoveredImports        []string
	legacyFiles             []sourceFile
	reached                 map[string][]reachableBody
}

type sourceFile struct {
	Path             string  `json:"path"`
	Code             int     `json:"code"`
	Comments         int     `json:"comments"`
	RawCRUD          int     `json:"rawCRUD"`
	Share            shares  `json:"share"`
	WeightedCRUD     float64 `json:"weightedCRUD"`
	dir, text        string
	support          bool
	generated        bool
	seed             int
	majority         byte
	crudDeclarations []int
	crudIdentities   map[string]bool
	symbols          map[string]providerSymbol
	names, receivers []string
}

func main() {
	check := flag.Bool("check", false, "report weighted CRUD against both ceilings")
	compare := flag.String("compare-from", "", "audit exact moves out of the legacy CRUD buckets")
	ratchet := flag.String("ratchet", "", "report code-size measurements and findings against this baseline")
	base := flag.String("base", "", "revision whose merge base with HEAD starts the comparison")
	write := flag.String("write", "", "write current measurements to this baseline")
	flag.Parse()
	if flag.NArg() != 1 || !validMode(*check, *compare, *ratchet, *base, *write) {
		fmt.Fprintln(os.Stderr, "usage: providerlines [-check | -compare-from tree | -ratchet baseline [-base revision] | -write baseline] repository-directory")
		os.Exit(2)
	}
	var err error
	if *check {
		var result report
		result, err = frozenCensus(os.DirFS(flag.Arg(0)))
		if err == nil {
			err = checkCRUD(os.Stdout, result)
		}
	} else {
		err = runMeasurement(flag.Arg(0), *compare, *ratchet, *base, *write)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "providerlines:", err)
		os.Exit(1)
	}
}

func validMode(check bool, compare, ratchet, base, write string) bool {
	if base != "" && ratchet == "" {
		return false
	}
	modes := slices.DeleteFunc([]string{compare, ratchet, write}, func(s string) bool { return s == "" })
	return len(modes) == 0 || (!check && len(modes) == 1)
}

func runMeasurement(dir, compare, ratchet, base, write string) error {
	if compare != "" {
		return checkRewrite(os.Stdout, os.Stderr, os.DirFS(compare), os.DirFS(dir))
	}
	ctx := context.Background()
	result, err := measureRepository(ctx, dir)
	if err != nil {
		return err
	}
	switch {
	case ratchet != "":
		return checkCodeSize(ctx, os.Stdout, dir, ratchet, base, result)
	case write != "":
		return writeCodeSize(dir, write, result)
	default:
		return json.NewEncoder(os.Stdout).Encode(result)
	}
}

func measure(tree fs.FS) (report, error) {
	files, err := collectFiles(tree)
	if err != nil {
		return report{}, err
	}
	managed, err := managedResources(tree)
	if err != nil {
		return report{}, err
	}
	result := totals(files, managed)
	if len(result.Files) == 0 {
		return report{}, fmt.Errorf("no handwritten Go source found")
	}
	result.TestedAttributes, err = testedAttributes(tree)
	return result, err
}

func sourcePaths(tree fs.FS) ([]string, error) {
	return goPaths(tree, censusDirectory, true)
}

func goPaths(tree fs.FS, directory func(fs.FS, string) error, regularOnly bool) ([]string, error) {
	var paths []string
	err := fs.WalkDir(tree, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return directory(tree, name)
		}
		if (!regularOnly || entry.Type().IsRegular()) && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			paths = append(paths, name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The reference visits the files in each directory before its subdirectories.
	slices.SortFunc(paths, func(a, b string) int {
		return cmp.Or(slices.Compare(strings.Split(path.Dir(a), "/"), strings.Split(path.Dir(b), "/")), strings.Compare(a, b))
	})
	return paths, nil
}

func collectFiles(tree fs.FS) ([]sourceFile, error) {
	paths, err := sourcePaths(tree)
	if err != nil {
		return nil, err
	}
	files := make([]sourceFile, 0, len(paths))
	for _, name := range paths {
		raw, err := fs.ReadFile(tree, name)
		if err != nil {
			return nil, err
		}
		file, err := classifyFile(name, raw)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, nil
}

func keepDir(name string) bool {
	return !strings.HasPrefix(name, ".") && name != "vendor" && name != "testdata" && name != "node_modules"
}

func classifyFile(name string, raw []byte) (sourceFile, error) {
	decls, comments, err := parseSource(name, raw)
	if err != nil {
		return sourceFile{}, err
	}
	generated := isGenerated(raw)
	file := sourceFile{dir: path.Dir(name), support: generated || isSupport(name, raw), generated: generated, seed: unseeded}
	file.Path, file.Comments = name, comments
	base := path.Base(name)
	fallback := firstBucket(fileRules, base)
	legacyProvider := providerSource(name) && !file.support
	file.symbols = make(map[string]providerSymbol)
	for _, decl := range decls {
		file.recordSymbols(decl, legacyProvider && decl.legacyCRUD(fallback))
		file.Code += decl.lines
	}
	if !file.support {
		file.seed = ownerSeed(base)
		file.crudIdentities = make(map[string]bool)
		measured, majority := crudByDeclaration(decls, fallback)
		file.majority = majority
		var text strings.Builder
		for _, decl := range measured {
			file.crudDeclarations = append(file.crudDeclarations, decl.lines)
			file.RawCRUD += decl.lines
			file.names = append(file.names, decl.names...)
			if decl.identity != "" {
				file.crudIdentities[decl.identity] = true
			}
			if decl.receiver != "" {
				file.receivers = append(file.receivers, decl.receiver)
			}
			text.WriteString(decl.text.String())
		}
		file.text = text.String()
	}
	return file, nil
}

func (d *declaration) legacyCRUD(fallback byte) bool {
	bucket := d.bucket(fallback)
	return bucket == crud || bucket == 0 && fallback == crud
}

func crudByDeclaration(decls []*declaration, fallback byte) ([]*declaration, byte) {
	buckets := make([]byte, len(decls))
	var placed [9]int
	for i, d := range decls {
		bucket := d.bucket(fallback)
		buckets[i] = bucket
		if bucket != 0 && d.kind == "func" {
			placed[bucket-'a'] += d.lines
		}
	}
	major, count := fallback, 0
	for i, lines := range placed {
		if lines > count {
			major, count = 'a'+byte(i), lines
		}
	}
	var measured []*declaration
	for i, bucket := range buckets {
		if bucket == crud || bucket == 0 && major == crud {
			measured = append(measured, decls[i])
		}
	}
	return measured, major
}

func managedResources(tree fs.FS) (int, error) {
	for _, dir := range []string{"docs/resources", "website/docs/r"} {
		info, err := fs.Stat(tree, dir)
		if err != nil && !os.IsNotExist(err) {
			return 0, err
		}
		if info != nil && info.IsDir() {
			return countPages(tree, dir)
		}
	}
	return 0, nil
}

func countPages(tree fs.FS, dir string) (int, error) {
	entries, err := fs.ReadDir(tree, dir)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".md") && !strings.HasSuffix(entry.Name(), ".markdown") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return 0, err
		}
		if info.Mode().IsRegular() {
			count++
		}
	}
	return count, nil
}

func totals(files []sourceFile, managed int) report {
	result := report{Managed: managed}
	result.legacyFiles = slices.Clone(files)
	for _, file := range files {
		if providerSource(file.Path) && !file.generated {
			result.ProviderLines += file.Code
		}
	}
	files = slices.DeleteFunc(files, func(file sourceFile) bool { return file.generated })
	result.Files = files
	allocations := allocate(files)
	for i := range files {
		file := &files[i]
		file.Share = allocations[i]
		for _, count := range file.crudDeclarations {
			weight := float64(float64(count) * file.Share[resource])
			file.WeightedCRUD += weight
			result.WeightedCRUD += weight
		}
		result.Code += file.Code
		result.Comments += file.Comments
		result.RawCRUD += file.RawCRUD
		switch sdkLineScope(file.Path) {
		case sdkClient:
			result.SDKClientLines += file.Code
		case sdkFake:
			result.SDKFakeLines += file.Code
		}
	}
	if managed > 0 {
		result.WeightedCRUDPerResource = result.WeightedCRUD / float64(managed)
	}
	return result
}
