package main

import (
	"bytes"
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	productsPath = "ci/measure/products"
	resultDir    = "measure-out"
	resultPath   = resultDir + "/results.tsv"
)

type options struct {
	tree, products, sonar string
	complexityBase        string
	fileSize              bool
}

func main() {
	var opts options
	flag.StringVar(&opts.tree, "tree", ".", "checkout to measure")
	flag.StringVar(&opts.products, "products", "", "override the checkout's products file")
	flag.StringVar(&opts.complexityBase, "complexity-base", "", "compare named functions with an unpacked base revision")
	flag.BoolVar(&opts.fileSize, "provider-file-size", false, "check handwritten provider Go files")
	flag.Parse()
	if flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "measure takes no positional arguments")
		os.Exit(2)
	}
	opts.sonar = os.Getenv("SONAR_RESULT")
	if err := run(opts, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(opts options, stdout io.Writer) error {
	dir, err := filepath.Abs(opts.tree)
	if err != nil {
		return err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	tree := root.FS()
	if opts.complexityBase != "" {
		files, listErr := trackedGoFiles(dir)
		if listErr != nil {
			return listErr
		}
		return checkComplexity(tree, files, opts.complexityBase)
	}
	if opts.fileSize {
		packages, listErr := linkedPackages(dir, runtime.Version())
		if listErr != nil {
			return fmt.Errorf("list provider dependencies: %w", listErr)
		}
		return checkProviderFiles(tree, packages)
	}
	products, err := loadProducts(tree, opts.products)
	if err != nil {
		return err
	}
	owners, err := ownership(dir, products)
	if err != nil {
		return err
	}
	m, err := readMethod(tree, products)
	if err != nil {
		return err
	}
	buildErr := checkBuild(dir, m.goVersion, owners)
	rows, err := m.measure(dir, tree, owners, opts.sonar)
	if err != nil {
		return err
	}
	if err := saveResults(root, rows); err != nil {
		return err
	}
	if err := printResults(stdout, rows); err != nil {
		return err
	}
	return buildErr
}

func loadProducts(tree fs.FS, override string) ([]byte, error) {
	if override != "" {
		return readFile(override)
	}
	return fs.ReadFile(tree, productsPath)
}

type measurements struct {
	dir    string
	owners map[string]string
	lines  map[string]int
	rows   []row
}

const scannerVersionSuffix = ":version"

func (m method) measure(dir string, tree fs.FS, owners map[string]string, sonar string) ([]row, error) {
	commit, err := gitOutput(dir, exec.Command("git", "rev-parse", "--verify", "HEAD"))
	if err != nil {
		return nil, err
	}
	temp, err := os.MkdirTemp("", "measure-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(temp)
	source := parseSources(tree, owners, m.qlty)
	r := measurements{dir: dir, owners: owners, lines: source.lines}
	r.sourceLines(source.readErr)
	for _, scanner := range m.sourceScanners() {
		files, version, scanErr := scanner.scan(dir, temp, m.goVersion)
		m.inputs[scanner.name+scannerVersionSuffix] = []byte(version)
		r.findings(scanner.name, files, scanErr)
	}
	sourceErr := errors.Join(source.readErr, source.parseErr)
	r.findings("nolint-lines", source.directives, sourceErr)
	r.findings("cognitive-complexity", source.cognitive, sourceErr)
	r.findings(cyclomaticMeasure, source.cyclomatic, sourceErr)
	for i, name := range qltyMeasures {
		r.findings(name, source.qlty[i], sourceErr)
	}
	total, version, err := m.scanBinary(dir, temp)
	m.inputs[vulnName+scannerVersionSuffix] = []byte(version)
	r.binaryFinding(total, err)

	files, version, err := sonarFindings(sonar)
	if version != "" {
		m.inputs[sonarMeasure+scannerVersionSuffix] = []byte(version)
	}
	if err != nil {
		r.rows = append(r.rows, unavailable("all", sonarMeasure, err))
	} else {
		r.findings(sonarMeasure, files, nil)
	}
	digest := m.digest()
	for i := range r.rows {
		r.rows[i].commit, r.rows[i].digest = strings.TrimSpace(string(commit)), digest
	}
	return r.rows, nil
}

func (r *measurements) sourceLines(err error) {
	for _, bucket := range buckets {
		if err == nil {
			r.rows = append(r.rows, formatRow(bucket, linesMeasure, r.lines[bucket], 0))
		} else {
			r.rows = append(r.rows, unavailable(bucket, linesMeasure, err))
		}
	}
	if err == nil {
		r.rows = append(r.rows, formatRow(sdkWithGenerated, linesMeasure, r.lines[sdk]+r.lines[generated], 0))
	} else {
		r.rows = append(r.rows, unavailable(sdkWithGenerated, linesMeasure, err))
	}
	if err != nil {
		r.lines = nil // All findings lose their density denominator.
	}
}

func (r *measurements) binaryFinding(total int, err error) {
	if err != nil {
		r.rows = append(r.rows, unavailable(binaryBucket, vulnName, err))
		return
	}
	lines := r.lines[provider] + r.lines[sdk] + r.lines[generated]
	r.rows = append(r.rows, formatRow(binaryBucket, vulnName, total, lines))
}

func (r *measurements) findings(name string, paths []string, err error) {
	totals, attributionErr := attribute(r.dir, r.owners, paths)
	err = cmp.Or(err, attributionErr)
	for _, bucket := range buckets {
		if err == nil {
			r.rows = append(r.rows, formatRow(bucket, name, totals[bucket], r.lines[bucket]))
		} else {
			r.rows = append(r.rows, unavailable(bucket, name, err))
		}
	}
	if err == nil {
		r.rows = append(r.rows, formatRow(sdkWithGenerated, name, totals[sdk]+totals[generated], r.lines[sdk]+r.lines[generated]))
	} else {
		r.rows = append(r.rows, unavailable(sdkWithGenerated, name, err))
	}
}

func saveResults(root *os.Root, rows []row) error {
	var data bytes.Buffer
	if err := writeResults(&data, rows); err != nil {
		return err
	}
	if err := root.MkdirAll(resultDir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Join(root.Name(), resultDir), ".results-*.tsv")
	if err != nil {
		return err
	}
	name := filepath.Join(resultDir, filepath.Base(tmp.Name()))
	_, writeErr := tmp.Write(data.Bytes())
	if err := cmp.Or(writeErr, tmp.Close()); err != nil {
		return errors.Join(err, root.Remove(name))
	}
	if err := root.Rename(name, resultPath); err != nil {
		return errors.Join(err, root.Remove(name))
	}
	return nil
}
