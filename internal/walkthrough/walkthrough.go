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

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

type Tfvars struct {
	Values, Settings      map[string]any
	Everything, OnlyBuild bool
	Build                 map[string]bool
}

const tfvarsFilename = "terraform.tfvars"

var tfvarsSwitch = regexp.MustCompile(`^(\s+)([a-z_]+)(\s*=\s*)(true|false)\b *`)

type tfvarsEdit struct {
	name, value      string
	endLine          int
	setting, missing bool
}

func tfvarsAttributeEdits(shipped string, settings, values map[string]any) (map[int]tfvarsEdit, error) {
	source := []byte(shipped)
	file, diags := hclsyntax.ParseConfig(source, tfvarsFilename, hcl.Pos{Line: 1, Column: 1})
	if diags.HasErrors() {
		return nil, diags
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return nil, fmt.Errorf("terraform.tfvars is not native HCL syntax")
	}
	edits := map[int]tfvarsEdit{}
	for name, attr := range body.Attributes {
		line := attr.NameRange.Start.Line
		expr := attr.Expr.Range()
		value, setting := settings[name]
		if !setting {
			var ok bool
			value, ok = values[name]
			if !ok {
				if slices.Contains([]string{`""`, "[]", "{}"}, string(expr.SliceBytes(source))) {
					edits[line] = tfvarsEdit{name: name, missing: true}
				}
				continue
			}
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		edits[line] = tfvarsEdit{name: name, value: string(raw), endLine: expr.End.Line, setting: setting}
	}
	return edits, nil
}

type tfvarsExpansion struct {
	f                   Tfvars
	settings            map[string]any
	build               map[string]bool
	edits               map[int]tfvarsEdit
	out, missing, empty []string
}

func (f Tfvars) Into(name, shipped string) (string, error) {
	settings := maps.Clone(f.Settings)
	edits, err := tfvarsAttributeEdits(shipped, settings, f.Values)
	if err != nil {
		return "", err
	}
	expansion := tfvarsExpansion{f: f, settings: settings, build: maps.Clone(f.Build), edits: edits}
	expansion.readLines(shipped)
	if err := expansion.appendSettings(); err != nil {
		return "", err
	}
	if err := expansion.validate(name); err != nil {
		return "", err
	}
	return strings.Join(expansion.out, "\n") + "\n", nil
}

func (e *tfvarsExpansion) readLines(shipped string) {
	skipThrough, inBuild := 0, false
	for lineNumber, line := range strings.Split(strings.TrimSuffix(shipped, "\n"), "\n") {
		lineNumber++
		if lineNumber <= skipThrough {
			continue
		}
		if edit, ok := e.edits[lineNumber]; ok {
			if edit.missing {
				e.missing = append(e.missing, edit.name)
			} else {
				line = edit.name + " = " + edit.value
				skipThrough = edit.endLine
				if edit.setting {
					delete(e.settings, edit.name)
				} else if edit.value == `""` {
					e.empty = append(e.empty, edit.name)
				}
			}
		}
		line, inBuild = e.f.buildLine(line, e.build, inBuild)
		e.out = append(e.out, line)
	}
}

func (e *tfvarsExpansion) appendSettings() error {
	for _, k := range slices.Sorted(maps.Keys(e.settings)) {
		raw, err := json.Marshal(e.settings[k])
		if err != nil {
			return err
		}
		e.out = append(e.out, k+" = "+string(raw))
	}
	return nil
}

func (e *tfvarsExpansion) validate(name string) error {
	switch {
	case len(e.empty) > 0:
		return fmt.Errorf("look gave no value for %s in %s/terraform.tfvars", strings.Join(e.empty, ", "), name)
	case len(e.missing) > 0:
		return fmt.Errorf("%s/terraform.tfvars needs %s, which the test doesn't fill in", name, strings.Join(e.missing, ", "))
	case len(e.build) > 0:
		return fmt.Errorf("%s/terraform.tfvars has no build switch %s", name, strings.Join(slices.Sorted(maps.Keys(e.build)), ", "))
	}
	return nil
}

func (f Tfvars) buildLine(line string, build map[string]bool, inBuild bool) (string, bool) {
	switch {
	case strings.HasPrefix(line, "build = {"):
		return line, true
	case strings.HasPrefix(line, "}"):
		return line, false
	case !inBuild:
		return line, false
	}
	match := tfvarsSwitch.FindStringSubmatch(line)
	if match == nil {
		return line, true
	}
	on, named := build[match[2]]
	delete(build, match[2])
	if named || f.Everything || f.OnlyBuild {
		line = fmt.Sprintf("%s%s%s%-5t %s", match[1], match[2], match[3], on || (!named && !f.OnlyBuild), line[len(match[0]):])
	}
	return line, true
}

func (f Tfvars) Fill(name, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	shipped, err := root.ReadFile(tfvarsFilename)
	if os.IsNotExist(err) {
		if len(f.Build) > 0 || f.Everything || f.OnlyBuild {
			return err
		}
		return nil
	}
	if err != nil {
		return err
	}
	filled, err := f.Into(name, string(shipped))
	if err != nil {
		return err
	}
	return root.WriteFile(tfvarsFilename, []byte(filled), 0o600)
}

type Picks struct{ Region, ClusterType, Filtered, Organization, Project string }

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

func Dirs(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	dirs := []string{"look"}
	for _, entry := range entries {
		dir := filepath.Join(root, entry.Name())
		if entry.Type()&os.ModeSymlink != 0 {
			target, err := os.Stat(dir)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if !target.IsDir() {
				continue
			}
		} else if !entry.IsDir() {
			continue
		}
		info, err := os.Stat(filepath.Join(dir, "main.tf"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		switch name := entry.Name(); name {
		case "look", "nodes":
		case "full":
			dirs = append(dirs, name, "full-everything")
		default:
			dirs = append(dirs, name)
		}
	}
	return dirs, nil
}

// APIPaths turns the walkthrough into lifecycle and cancellation scripts for the local fake.
func APIPaths(page, url string) (map[string]string, error) {
	var blocks []string
	for _, m := range regexp.MustCompile("(?ms)^```sh\n(.*?)^```").FindAllStringSubmatch(page, -1) {
		blocks = append(blocks, m[1])
	}
	if len(blocks) != 9 {
		return nil, fmt.Errorf("the page's sh blocks changed shape: %d of them. Update this test with it", len(blocks))
	}
	const exportPrefix = "export "
	setup := blocks[0]
	for _, r := range [][2]string{
		{exportPrefix + provider.EnvVar("ENDPOINT") + `="https://<the gateway's host>"`, exportPrefix + provider.EnvVar("ENDPOINT") + "=" + url},
		{exportPrefix + provider.EnvVar("CLIENT_ID") + `="<the service account's client id>"`, exportPrefix + provider.EnvVar("CLIENT_ID") + `="$FAKE_CLIENT_ID"`},
		{"<region id>", "us-texas-1"}, {"<a project id>", "demo"}, {"<a cluster type id>", "gpu-training"},
	} {
		if !strings.Contains(setup, r[0]) {
			return nil, fmt.Errorf("step 1 no longer says %q. Update this test with it", r[0])
		}
		setup = strings.ReplaceAll(setup, r[0], r[1])
	}
	read := regexp.MustCompile(`printf 'client secret: ' >&2\nread -rs ` + provider.EnvVar("CLIENT_SECRET") + `[^\n]*\n`)
	if !read.MatchString(setup) {
		return nil, fmt.Errorf("step 1 no longer reads the secret in with read -rs")
	}
	setup = read.ReplaceAllLiteralString(setup, exportPrefix+provider.EnvVar("CLIENT_SECRET")+`="$FAKE_CLIENT_SECRET"`+"\n")
	b := blocks
	const callNodes = "[ \"$code\" = 200 ] && kubectl --kubeconfig \"$KC\" get nodes -o wide\nrm -f \"$KC\""
	kubeconfig := b[4]
	if !strings.Contains(kubeconfig, callNodes) {
		return nil, fmt.Errorf("step 5 no longer calls the node client on HTTP 200")
	}
	kubeconfig = strings.Replace(kubeconfig, callNodes, `if [ "$code" = 200 ]; then
  kubectl --kubeconfig "$KC" get nodes -o wide
  rm -f "$KC"
  break
fi
rm -f "$KC"
sleep 30`, 1)
	kubeconfig = "for attempt in 1 2 3 4 5; do\n" + kubeconfig + "\ndone"
	paths := map[string][]string{"lifecycle": append([]string{setup, b[1], b[2], b[3], kubeconfig}, b[5:8]...), "cancel": {setup, b[1], b[2], b[8], b[3], b[5], b[6], b[7]}}
	out := map[string]string{}
	for name, parts := range paths {
		out[name] = strings.ReplaceAll(strings.Join(parts, "\n"), "sleep 30", "sleep 1")
	}
	return out, nil
}
