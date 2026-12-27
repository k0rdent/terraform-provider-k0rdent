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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

type Tfvars struct {
	Values, Settings      map[string]any
	Everything, OnlyBuild bool
	Build                 map[string]bool
}

var (
	tfvarsLine   = regexp.MustCompile(`^([a-z_]+)\s*=\s*(.*?)\s*(#.*)?$`)
	tfvarsSwitch = regexp.MustCompile(`^(\s+)([a-z_]+)(\s*=\s*)(true|false)\b *`)
)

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
		line, inBuild = f.buildLine(line, build, inBuild)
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
		{exportPrefix + provider.EnvVar("ENDPOINT") + "=https://<the gateway's host>", exportPrefix + provider.EnvVar("ENDPOINT") + "=" + url},
		{exportPrefix + provider.EnvVar("CLIENT_ID") + "=<the service account's client id>", exportPrefix + provider.EnvVar("CLIENT_ID") + `="$FAKE_CLIENT_ID"`},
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
