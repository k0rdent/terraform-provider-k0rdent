package main

import (
	"fmt"
	"io/fs"
	"path"
	"strings"
)

// Keep the original gates on the frozen line census. Its ownership links
// include every declaration, even those outside the CRUD buckets.
var frozenGenerated = rx(`(?m)^// Code generated .* DO NOT EDIT\.?\s*$`)

func frozenDirectory(_ fs.FS, name string) error {
	if name != "." && !keepDir(path.Base(name)) {
		return fs.SkipDir
	}
	return nil
}

func frozenCensus(tree fs.FS) (report, error) {
	files, err := frozenFiles(tree)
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

func frozenFiles(tree fs.FS) ([]sourceFile, error) {
	paths, err := goPaths(tree, frozenDirectory, false)
	if err != nil {
		return nil, err
	}
	files := make([]sourceFile, 0, len(paths))
	for _, name := range paths {
		raw, err := fs.ReadFile(tree, name)
		if err != nil {
			return nil, err
		}
		if frozenGenerated.Match(raw[:min(len(raw), 4096)]) {
			continue
		}
		file, err := frozenFile(name, raw)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, nil
}

func frozenFile(name string, raw []byte) (sourceFile, error) {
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
		measured, _ := crudByDeclaration(decls, firstBucket(fileRules, base))
		for _, decl := range measured {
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
