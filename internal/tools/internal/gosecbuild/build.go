// Package gosecbuild prepares the pinned gosec build with directory-based loading.
package gosecbuild

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

const module = "github.com/securego/gosec/v2"

// Source is hashed by measure so changes to the loader require a new measurement.
//
//go:embed build.go
var Source string

// Prepare adds a private module file to the configured go build command.
func Prepare(build *exec.Cmd, temp string) error {
	if build.Err != nil {
		return build.Err
	}
	download := exec.Command("go", "mod", "download", "-json", module)
	if err := execpath.Pin(download); err != nil {
		return err
	}
	download.Dir, download.Env = build.Dir, build.Env
	raw, err := download.Output()
	if err != nil {
		return fmt.Errorf("download pinned gosec: %w: %s", err, raw)
	}
	var downloaded struct{ Dir string }
	if err = json.Unmarshal(raw, &downloaded); err != nil {
		return fmt.Errorf("decode pinned gosec module: %w", err)
	}
	if !filepath.IsAbs(downloaded.Dir) {
		return errors.New("missing pinned gosec module directory")
	}
	mod, err := prepareModule(build.Dir, temp, downloaded.Dir)
	if err != nil {
		return err
	}
	build.Args = slices.Insert(build.Args, 2, "-modfile="+mod)
	return nil
}

func prepareModule(dir, temp, upstream string) (string, error) {
	pins, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer pins.Close()
	work, err := os.OpenRoot(temp)
	if err != nil {
		return "", err
	}
	defer work.Close()

	source := filepath.Join(temp, "gosec-source")
	if err = os.CopyFS(source, os.DirFS(upstream)); err != nil {
		return "", err
	}
	const analyzer = "gosec-source/analyzer.go"
	raw, err := work.ReadFile(analyzer)
	if err != nil {
		return "", err
	}
	patched, err := loadByDirectory(string(raw))
	if err != nil {
		return "", err
	}
	if err = work.WriteFile(analyzer, []byte(patched), 0o600); err != nil {
		return "", err
	}

	raw, err = pins.ReadFile("go.mod")
	if err != nil {
		return "", err
	}
	mod, err := modfile.Parse("go.mod", raw, nil)
	if err != nil {
		return "", err
	}
	if err = mod.AddReplace(module, "", filepath.ToSlash(source), ""); err != nil {
		return "", err
	}
	formatted, err := mod.Format()
	if err != nil {
		return "", err
	}
	if err = work.WriteFile("gosec.mod", formatted, 0o600); err != nil {
		return "", err
	}
	sum, err := pins.ReadFile("go.sum")
	if err != nil {
		return "", err
	}
	return filepath.Join(temp, "gosec.mod"), work.WriteFile("gosec.sum", sum, 0o600)
}

func loadByDirectory(src string) (string, error) {
	// Keep gosec's ImportDir check for packages excluded by build tags.
	// Loading "." keeps the whole package and its imports in one go list query.
	const before = `basePackage, err := buildD.ImportDir(pkgPath, build.ImportComment)`
	const files = `
	var packageFiles []string
	for _, filename := range basePackage.GoFiles {
		packageFiles = append(packageFiles, filepath.Join(abspath, filename))
	}
	for _, filename := range basePackage.CgoFiles {
		packageFiles = append(packageFiles, filepath.Join(abspath, filename))
	}

	if gosec.tests {
		testsFiles := make([]string, 0)
		testsFiles = append(testsFiles, basePackage.TestGoFiles...)
		testsFiles = append(testsFiles, basePackage.XTestGoFiles...)
		for _, filename := range testsFiles {
			packageFiles = append(packageFiles, filepath.Join(abspath, filename))
		}
	}

	// step 2/2: pass in cli encoded build flags to build correctly,
	// and set Dir to the module root of the package being loaded.
`
	const load = `if modRoot := FindModuleRoot(abspath); modRoot != "" {
		conf.Dir = modRoot
	}
	pkgs, err := packages.Load(conf, packageFiles...)`
	if strings.Count(src, before) != 1 || strings.Count(src, files) != 1 || strings.Count(src, load) != 1 {
		return "", errors.New("pinned gosec loader changed: review the directory-loading patch")
	}
	src = strings.Replace(src, before, "_, err = buildD.ImportDir(pkgPath, build.ImportComment)", 1)
	src = strings.Replace(src, files, "\n", 1)
	return strings.Replace(src, load, "conf.Dir = abspath\n\tpkgs, err := packages.Load(conf, \".\")", 1), nil
}
