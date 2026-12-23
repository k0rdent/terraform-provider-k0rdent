package testmatrix

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

type fact struct {
	Instance  string            `json:"instance"`
	Started   int64             `json:"started"`
	Dir       string            `json:"dir"`
	Test      string            `json:"test"`
	Resource  string            `json:"resource"`
	Object    string            `json:"object"`
	Import    bool              `json:"import,omitempty"`
	Read      bool              `json:"read,omitempty"`
	Applied   bool              `json:"applied,omitempty"`
	Config    map[string]string `json:"config,omitempty"`
	Prior     bool              `json:"prior,omitempty"`
	Imported  []string          `json:"imported,omitempty"`
	Moved     []string          `json:"moved,omitempty"`
	Replaces  []string          `json:"replaces,omitempty"`
	Replacing bool              `json:"replacing,omitempty"`
}

func factsDir(file string) string { return file + ".facts" }

type touch struct {
	started                 int64
	dir                     string
	imported, read, applied bool
	configs                 []map[string]string
	plans                   []fact
	afterImport             bool
}

func Finish(file string, complete bool) error {
	facts, err := readFacts(file)
	if err != nil {
		return err
	}
	keptMu.Lock()
	skipped := skips[file]
	delete(skips, file)
	keptMu.Unlock()

	lines := map[Line]bool{}
	for k, byInstance := range touchesByObject(facts) {
		for _, c := range credits(byInstance) {
			lines[Line{Test: k.test, Resource: k.resource, Path: c.path, Cell: c.cell}] = true
		}
	}
	sorted := slices.SortedFunc(maps.Keys(lines), func(a, b Line) int {
		return strings.Compare(a.Test+"\x00"+a.Resource+"\x00"+a.Path+"\x00"+a.Cell, b.Test+"\x00"+b.Resource+"\x00"+b.Path+"\x00"+b.Cell)
	})
	values := make([]any, 0, len(sorted)+len(skipped)+1)
	for _, l := range sorted {
		values = append(values, l)
	}
	slices.SortFunc(skipped, func(a, b Line) int { return cmp.Or(cmp.Compare(a.Test, b.Test), cmp.Compare(a.Why, b.Why)) })
	for _, l := range slices.Compact(skipped) {
		values = append(values, l)
	}
	if complete && len(skipped) == 0 {
		values = append(values, Line{Cell: CellFinished})
	}
	return appendJSON(filepath.Dir(file), filepath.Base(file), values)
}

type objectKey struct{ test, resource, object string }

func touchesByObject(facts []fact) map[objectKey]map[string]*touch {
	objects := map[objectKey]map[string]*touch{}
	for _, f := range facts {
		k := objectKey{f.Test, f.Resource, f.Object}
		if objects[k] == nil {
			objects[k] = map[string]*touch{}
		}
		t := objects[k][f.Instance]
		if t == nil {
			t = &touch{started: f.Started, dir: f.Dir}
			objects[k][f.Instance] = t
		}
		t.add(f)
	}
	return objects
}

func (t *touch) add(f fact) {
	switch {
	case f.Import:
		t.imported = true
	case f.Read:
		t.read = true
	default:
		if !slices.ContainsFunc(t.configs, func(c map[string]string) bool { return maps.Equal(c, f.Config) }) {
			t.configs = append(t.configs, f.Config)
		}
		if f.Prior {
			t.plans = append(t.plans, f)
		}
		if f.Applied {
			t.applied = true
		}
	}
}

type credit struct{ cell, path string }

func credits(byInstance map[string]*touch) []credit {
	var out []credit
	history := map[string]directoryHistory{}
	touches := slices.SortedFunc(maps.Values(byInstance), func(a, b *touch) int { return cmp.Compare(a.started, b.started) })
	for _, t := range touches {
		earlier := history[t.dir]
		t.afterImport = !t.applied && (t.imported || earlier.lastAfterImport && !t.read)
		out = append(out, t.credits(earlier.configs)...)
		history[t.dir] = earlier.followedBy(t)
	}
	return out
}

type directoryHistory struct {
	lastAfterImport bool
	configs         []map[string]string
}

func (h directoryHistory) followedBy(t *touch) directoryHistory {
	h.lastAfterImport = t.afterImport
	switch {
	case len(t.configs) == 0:
		return h
	case !t.afterImport || len(h.configs) == 0:
		h.configs = slices.Clip(t.configs)
	default:
		h.configs = append(h.configs, t.configs...)
	}
	return h
}

func (t *touch) credits(history []map[string]string) []credit {
	if !t.afterImport {
		return t.planCredits(history)
	}
	paths := keptByAll(t.plans)
	out := make([]credit, 0, len(paths))
	for _, path := range paths {
		out = append(out, credit{CellImport, path})
	}
	return out
}

func (t *touch) planCredits(history []map[string]string) []credit {
	if len(history) == 0 {
		return nil
	}
	var out []credit
	for _, f := range t.plans {
		for _, path := range f.Moved {
			if slices.ContainsFunc(history, func(c map[string]string) bool { return c[path] == f.Config[path] }) {
				continue
			}
			switch {
			case !f.Replacing:
				out = append(out, credit{CellUpdate, path})
			case coveredBy(path, f.Replaces):
				out = append(out, credit{CellReplace, path})
			}
		}
	}
	return out
}

func readFacts(file string) ([]fact, error) {
	keptMu.Lock()
	facts := kept[file]
	delete(kept, file)
	keptMu.Unlock()
	sidecar, err := openFacts(file)
	if errors.Is(err, fs.ErrNotExist) {
		return facts, nil
	}
	if err != nil {
		return nil, err
	}
	defer sidecar.Close()
	entries, err := fs.ReadDir(sidecar.FS(), ".")
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		name := filepath.Join(factsDir(file), e.Name())
		b, err := sidecar.ReadFile(e.Name())
		if err != nil {
			return nil, err
		}
		dec := json.NewDecoder(bytes.NewReader(b))
		for dec.More() {
			var f fact
			if err := dec.Decode(&f); err != nil {
				return nil, fmt.Errorf("reading %s: %w", name, err)
			}
			facts = append(facts, f)
		}
	}
	return facts, nil
}

func keptByAll(plans []fact) []string {
	if len(plans) == 0 {
		return nil
	}
	kept := slices.Clone(plans[0].Imported)
	for _, f := range plans[1:] {
		kept = slices.DeleteFunc(kept, func(p string) bool { return !slices.Contains(f.Imported, p) })
	}
	return kept
}
