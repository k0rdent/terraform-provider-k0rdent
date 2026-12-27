package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/packages"
)

func censusDirectory(tree fs.FS, name string) error {
	if name == "." {
		return nil
	}
	if !keepDir(path.Base(name)) {
		return fs.SkipDir
	}
	_, err := fs.Stat(tree, path.Join(name, "go.mod"))
	if err == nil {
		return fs.SkipDir
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func uncoveredProviderImports(dir string, provider []*packages.Package) ([]string, error) {
	paths, err := sourcePaths(os.DirFS(dir))
	if err != nil {
		return nil, err
	}
	inventoried := make(map[string]bool, len(paths))
	for _, name := range paths {
		inventoried[name] = true
	}
	var skipped []string
	packages.Visit(provider, func(pkg *packages.Package) bool {
		for _, name := range uncoveredImportFiles(dir, pkg, inventoried) {
			skipped = append(skipped, fmt.Sprintf("%s (%s)", pkg.PkgPath, name))
		}
		return true
	}, nil)
	return skipped, nil
}

func uncoveredImportFiles(dir string, pkg *packages.Package, inventoried map[string]bool) []string {
	module := pkg.Module
	localModule := module != nil && (module.Main || module.Replace != nil && module.Replace.Version == "")
	var uncovered []string
	for _, file := range pkg.GoFiles {
		if relative, err := filepath.Rel(dir, file); err == nil && filepath.IsLocal(relative) {
			if name := filepath.ToSlash(relative); !inventoried[name] {
				uncovered = append(uncovered, name)
			}
		} else if localModule {
			uncovered = append(uncovered, file)
		}
	}
	return uncovered
}

func scopeWarning(uncoveredImports []string) string {
	if len(uncoveredImports) == 0 {
		return ""
	}
	return "provider imports Go source outside the code-size census: " + strings.Join(uncoveredImports, ", ")
}
