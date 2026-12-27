// Package walkthrough is what a reader fills into examples/walkthrough, shared
// by the acceptance tests that run it against the fake and by the real-API
// check, which runs it against a landscape: the values a reader picks from
// look/'s output, and each directory's terraform.tfvars filled in with them.
package walkthrough

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Tfvars is what a reader fills into a walkthrough directory's
// terraform.tfvars: each value where the file names it, the switches in its
// build block, all on for Everything and then as Build says, and each
// optional setting uncommented. OnlyBuild turns every switch Build doesn't
// name off.
type Tfvars struct {
	Values, Settings      map[string]any
	Everything, OnlyBuild bool
	Build                 map[string]bool
}

var (
	tfvarsLine   = regexp.MustCompile(`^([a-z_]+)\s*=\s*(.*?)\s*(#.*)?$`)
	tfvarsSwitch = regexp.MustCompile(`^(\s+)([a-z_]+)(\s*=\s*)(true|false)\b *`)
)

// Into fills in shipped, the terraform.tfvars of directory name. A value it
// leaves empty that f doesn't fill fails, naming it, so a new variable can't
// go unfilled, and so does a switch Build names that the file doesn't have.
func (f Tfvars) Into(name, shipped string) (string, error) {
	var out, missing, empty []string
	build, inBuild := maps.Clone(f.Build), false
	for _, line := range strings.Split(strings.TrimSuffix(shipped, "\n"), "\n") {
		m := tfvarsLine.FindStringSubmatch(line)
		switch v, ok := f.Values[m1(m)]; {
		case ok && v == "":
			empty = append(empty, m[1])
		case ok:
			raw, err := json.Marshal(v)
			if err != nil {
				return "", err
			}
			line = m[1] + " = " + string(raw)
		case m != nil && slices.Contains([]string{`""`, "[]", "{}"}, m[2]):
			missing = append(missing, m[1])
		}
		switch s := tfvarsSwitch.FindStringSubmatch(line); {
		case strings.HasPrefix(line, "build = {"):
			inBuild = true
		case strings.HasPrefix(line, "}"):
			inBuild = false
		case inBuild && s != nil:
			on, named := build[s[2]]
			delete(build, s[2])
			if named || f.Everything || f.OnlyBuild {
				line = fmt.Sprintf("%s%s%s%-5t %s", s[1], s[2], s[3], on || (!named && !f.OnlyBuild), line[len(s[0]):])
			}
		}
		out = append(out, line)
	}
	for _, k := range slices.Sorted(maps.Keys(f.Settings)) {
		raw, err := json.Marshal(f.Settings[k])
		if err != nil {
			return "", err
		}
		out = append(out, k+" = "+string(raw))
	}
	switch {
	case len(empty) > 0:
		return "", fmt.Errorf("look gave no value for %s in %s/terraform.tfvars", strings.Join(empty, ", "), name)
	case len(missing) > 0:
		return "", fmt.Errorf("%s/terraform.tfvars needs %s, which the test doesn't fill in", name, strings.Join(missing, ", "))
	case len(build) > 0:
		return "", fmt.Errorf("%s/terraform.tfvars has no build switch %s", name, strings.Join(slices.Sorted(maps.Keys(build)), ", "))
	}
	return strings.Join(out, "\n") + "\n", nil
}

// Fill writes dir's terraform.tfvars as the reader fills it in. A directory
// without one takes nothing.
func (f Tfvars) Fill(name, dir string) error {
	path := filepath.Join(dir, "terraform.tfvars")
	shipped, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	filled, err := f.Into(name, string(shipped))
	if err != nil {
		return err
	}
	return os.WriteFile(path, []byte(filled), 0o600)
}

func m1(m []string) string {
	if m == nil {
		return ""
	}
	return m[1]
}

// Picks is what a reader picks from look/'s output.
type Picks struct{ Region, ClusterType, Filtered, Organization, Project string }

// Pick picks from look/'s `output -json` as a reader would: the first region
// with a cluster type, a project in it, and the first organization.
func Pick(raw []byte) (Picks, error) {
	var out struct {
		ClusterTypes  struct{ Value map[string][]string } `json:"cluster_types"`
		Organizations struct{ Value []string }            `json:"organizations"`
		Projects      struct{ Value []string }            `json:"projects"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return Picks{}, err
	}
	var p Picks
	for _, r := range slices.Sorted(maps.Keys(out.ClusterTypes.Value)) {
		if len(out.ClusterTypes.Value[r]) > 0 {
			p.Region = r
			break
		}
	}
	if p.Region == "" || len(out.Organizations.Value) == 0 || len(out.Projects.Value) == 0 {
		return p, fmt.Errorf("look/ listed no region with a cluster type, organization or project: %+v", out)
	}
	types := out.ClusterTypes.Value[p.Region]
	// full/ puts a security group on its cluster, and cpu-general's nodes have no interface for one.
	p.ClusterType, p.Filtered = types[0], types[0]
	if i := slices.IndexFunc(types, func(s string) bool { return s != "cpu-general" }); i >= 0 {
		p.Filtered = types[i]
	}
	p.Organization, _, _ = strings.Cut(out.Organizations.Value[0], " ")
	project := out.Projects.Value[0]
	if i := slices.IndexFunc(out.Projects.Value, func(s string) bool { return strings.Contains(s, ", region "+p.Region+" ") }); i >= 0 {
		project = out.Projects.Value[i]
	}
	p.Project, _, _ = strings.Cut(project, " ")
	return p, nil
}

// Reader is what a reader fills into directory name, with every switch on in
// full-everything.
func Reader(name, prefix, sshKey string, p Picks) Tfvars {
	typ := p.ClusterType
	if strings.HasPrefix(name, "full") {
		typ = p.Filtered
	}
	return Tfvars{Everything: name == "full-everything", Settings: map[string]any{}, Values: map[string]any{
		"prefix": prefix, "region": p.Region, "project": p.Project, "organization": p.Organization,
		"cluster_type": typ, "ssh_public_key_file": sshKey, "allowed_cidr": "203.0.113.0/24",
		"allowed_cidrs": []string{"203.0.113.0/24", "198.51.100.0/25"},
		"webhook_url":   "https://hooks.example.com/k0rdent",
	}}
}

// Dirs is every directory under root with a main.tf that runs without a
// cluster's own API server, look first, then the rest in order, with
// full-everything, full/ with every switch on, after full. nodes/ needs that
// API server.
func Dirs(root string) ([]string, error) {
	mains, err := filepath.Glob(filepath.Join(root, "*", "main.tf"))
	if err != nil {
		return nil, err
	}
	dirs := []string{"look"}
	for _, m := range mains {
		switch name := filepath.Base(filepath.Dir(m)); name {
		case "look", "nodes":
		case "full":
			dirs = append(dirs, name, "full-everything")
		default:
			dirs = append(dirs, name)
		}
	}
	return dirs, nil
}
