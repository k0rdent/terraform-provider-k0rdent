// Command providerlines measures CRUD lines using the frozen provider census.
// Pass an extracted repository tree as the only argument. The JSON report
// includes the source files and their ownership shares for parity checks. Use
// -check to print and enforce the two weighted ceilings.
package main

import (
	"cmp"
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
	RawCRUD                 int          `json:"rawCRUD"`
	WeightedCRUD            float64      `json:"weightedCRUD"`
	WeightedCRUDPerResource float64      `json:"weightedCRUDPerResource"`
	Files                   []sourceFile `json:"files"`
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
	seed             int
	crudDeclarations []int
	crudIdentities   map[string]bool
	names, receivers []string
}

func main() {
	check := flag.Bool("check", false, "report and enforce weighted CRUD ceilings")
	compare := flag.String("compare-from", "", "report source lines and check for CRUD code moved outside the census")
	flag.Parse()
	if flag.NArg() != 1 || (*check && *compare != "") {
		fmt.Fprintln(os.Stderr, "usage: providerlines [-check | -compare-from baseline-directory] repository-directory")
		os.Exit(2)
	}
	tree := os.DirFS(flag.Arg(0))
	if *compare != "" {
		if err := checkRewrite(os.Stdout, os.DirFS(*compare), tree); err != nil {
			fmt.Fprintln(os.Stderr, "providerlines:", err)
			os.Exit(1)
		}
		return
	}
	result, err := measure(tree)
	if err == nil {
		if *check {
			err = checkCRUD(os.Stdout, result)
		} else {
			err = json.NewEncoder(os.Stdout).Encode(result)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "providerlines:", err)
		os.Exit(1)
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
	if len(files) == 0 {
		return report{}, fmt.Errorf("no handwritten Go source found")
	}
	return totals(files, managed), nil
}

func sourcePaths(tree fs.FS) ([]string, error) {
	var paths []string
	err := fs.WalkDir(tree, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name != "." && entry.IsDir() && !keepDir(entry.Name()) {
			return fs.SkipDir
		}
		if !entry.IsDir() && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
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
		if generated.Match(raw[:min(len(raw), 4096)]) {
			continue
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
	file := sourceFile{dir: path.Dir(name), support: isSupport(name, raw), seed: unseeded}
	file.Path, file.Comments = name, comments
	if !file.support {
		base := path.Base(name)
		file.seed = ownerSeed(base)
		file.crudIdentities = make(map[string]bool)
		for _, decl := range crudByDeclaration(decls, firstBucket(fileRules, base)) {
			file.crudDeclarations = append(file.crudDeclarations, decl.lines)
			file.RawCRUD += decl.lines
			if decl.identity != "" {
				file.crudIdentities[decl.identity] = true
			}
		}
	}
	var text strings.Builder
	for _, d := range decls {
		file.Code += d.lines
		file.names = append(file.names, d.names...)
		if d.receiver != "" {
			file.receivers = append(file.receivers, d.receiver)
		}
		text.WriteString(d.text.String())
	}
	file.text = text.String()
	return file, nil
}

func crudByDeclaration(decls []*declaration, fallback byte) []*declaration {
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
	return measured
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
	result := report{Managed: managed, Files: files}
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
	}
	if managed > 0 {
		result.WeightedCRUDPerResource = result.WeightedCRUD / float64(managed)
	}
	return result
}
