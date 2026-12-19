package main

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/quiet"
)

const (
	toolDocker  = "docker"
	toolKubectl = "kubectl"
)

func main() {
	os.Exit(run(os.Environ(), osKind(runtime.GOOS), ".", os.Stdout))
}

func osKind(goos string) string {
	switch goos {
	case "darwin", "linux":
		return goos
	}
	return "other"
}

type doctor struct {
	env                           []string
	os, repo, goMin               string
	out                           *cliout.Writer
	bold, dim, green, yellow, red string
	reset                         string
	tier1, tier2                  int
	tier2Cmds                     []string
}

func (d *doctor) step(s string) { d.out.Printf("\n%s━━ %s %s\n", d.bold, s, d.reset) }
func (d *doctor) good(s string) { d.out.Printf("%s   ok   %s%s\n", d.green, s, d.reset) }
func (d *doctor) warn(s string) { d.out.Printf("%s   warn %s%s\n", d.yellow, s, d.reset) }
func (d *doctor) bad(s string)  { d.out.Printf("%s   MISS %s%s\n", d.red, s, d.reset) }
func (d *doctor) note(s string) { d.out.Printf("%s        %s%s\n", d.dim, s, d.reset) }

func (d *doctor) getenv(k string) string {
	for i := len(d.env) - 1; i >= 0; i-- {
		if name, v, _ := strings.Cut(d.env[i], "="); name == k {
			return v
		}
	}
	return ""
}

func (d *doctor) lookPath(name string) string {
	for _, dir := range filepath.SplitList(d.getenv("PATH")) {
		if !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, name)
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return p
		}
	}
	return ""
}

func (d *doctor) output(cmd *exec.Cmd) string {
	out, _ := quiet.Run(d.env, d.repo, cmd)
	return out
}

func firstLine(s string) string { return strings.SplitN(s, "\n", 2)[0] }

var versionDigits = regexp.MustCompile(`^[0-9]*`)

func versionAtLeast(a, b string) bool {
	parts := func(v string) [3]int {
		v = strings.TrimPrefix(strings.TrimPrefix(v, "v"), "go")
		var n [3]int
		for i, p := range strings.SplitN(v, ".", 3) {
			if num, err := strconv.Atoi(versionDigits.FindString(p)); err == nil {
				n[i] = num
			}
		}
		return n
	}
	x, y := parts(a), parts(b)
	return slices.Compare(x[:], y[:]) >= 0
}

func run(env []string, osName, repo string, out io.Writer) int {
	abs, err := filepath.Abs(repo)
	if err != nil {
		abs = repo
	}
	d := &doctor{env: env, os: osName, repo: abs, out: cliout.New(out)}
	if f, ok := out.(*os.File); ok {
		if info, err := f.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			d.bold, d.dim, d.green, d.yellow, d.red, d.reset = "\033[1m", "\033[2m", "\033[32m", "\033[33m", "\033[31m", "\033[0m"
		}
	}
	d.goMin = "1.26.12"
	if root, rootErr := os.OpenRoot(abs); rootErr == nil {
		mod, readErr := root.ReadFile("go.mod")
		_ = root.Close()
		if readErr == nil {
			if m := regexp.MustCompile(`(?m)^go (\S+)`).FindSubmatch(mod); m != nil {
				d.goMin = string(m[1])
			}
		}
	}

	d.out.Printf("%sk0rdent AI Terraform provider: setup check%s\n", d.bold, d.reset)
	d.note("repository: " + abs)
	d.step("Tier 1: the local fake. Everything here is required.")
	d.tierOne()
	d.step("Tier 2: a local kind stack. Only needed for 'make live'.")
	d.note("Skip this section if you are only running tier 1.")
	d.tierTwo()

	d.step("Result")
	if d.tier1 > 0 {
		d.out.Printf("%s%sTier 1 cannot run%s: %d prerequisite(s) missing above.\n\n", d.red, d.bold, d.reset, d.tier1)
		return d.exit(1)
	}
	d.out.Printf("%s%sTier 1 is ready.%s Run, in order:\n\n", d.green, d.bold, d.reset)
	d.out.Printf("    cd %s\n    make check\n    make demo\n    make plan-fake\n\n", abs)
	if d.tier2 > 0 {
		d.out.Printf("%sTier 2 is not ready%s: %d item(s) flagged above. That is fine unless you\n", d.yellow, d.reset, d.tier2)
		d.out.Printf("are running %smake live%s. See TESTING.md.\n\n", d.bold, d.reset)
	} else {
		d.out.Printf("%sTier 2 looks ready too.%s See TESTING.md for the kind bring-up.\n\n", d.green, d.reset)
	}
	return d.exit(0)
}

func (d *doctor) exit(code int) int {
	if err := d.out.Err(); err != nil {
		fmt.Fprintln(os.Stderr, "doctor: write the report:", err)
		return 2
	}
	return code
}

var hints = map[string][3]string{
	"make":      {"install: xcode-select --install   or: brew install make", "install: sudo apt-get install -y make", "install GNU make"},
	"go":        {"install: brew install go", "install: https://go.dev/doc/install  (need GOMIN+; apt's golang-go is often too old)", "install Go GOMIN+ from https://go.dev/doc/install"},
	"terraform": {"install: brew install hashicorp/tap/terraform   or: brew install opentofu", "install: HashiCorp apt, https://developer.hashicorp.com/terraform/install  or OpenTofu", "install Terraform from https://developer.hashicorp.com/terraform/install"},
	toolDocker:  {"install Docker Desktop or OrbStack", "install Docker Engine: https://docs.docker.com/engine/install/", "install Docker"},
	"kind":      {"install: brew install kind", "install kind: https://kind.sigs.k8s.io/docs/user/quick-start/#installation", "install kind: https://kind.sigs.k8s.io/docs/user/quick-start/#installation"},
	"helm":      {"install: brew install helm", "install helm: https://helm.sh/docs/intro/install/", "install helm: https://helm.sh/docs/intro/install/"},
	toolKubectl: {"install: brew install kubectl", "install kubectl: https://kubernetes.io/docs/tasks/tools/", "install kubectl: https://kubernetes.io/docs/tasks/tools/"},
	"jq":        {"install: brew install jq", "install: sudo apt-get install -y jq", "install jq"},
	"uv":        {"install: brew install uv", "install uv: curl -LsSf https://astral.sh/uv/install.sh | sh", "install uv: https://docs.astral.sh/uv/getting-started/installation/"},
	"daemon":    {"start OrbStack or Docker Desktop, then re-run this", "start the daemon: sudo systemctl start docker   (or equivalent), then re-run this", "start the Docker daemon, then re-run this"},
	"cpus": {"OrbStack:        orb config set cpu 8 && orb config set memory_mib 16384 && orb stop && orb start\nDocker Desktop:  Settings > Resources > CPUs",
		"give the Docker Engine VM or host at least 6 CPUs", "raise the Docker CPU allocation to about 6"},
}

func (d *doctor) hint(h [3]string) {
	i := 2
	switch d.os {
	case "darwin":
		i = 0
	case "linux":
		i = 1
	}
	for _, line := range strings.Split(strings.ReplaceAll(h[i], "GOMIN", d.goMin), "\n") {
		d.note(line)
	}
}

func (d *doctor) golangciHint() {
	d.note("install: make lint-install")
	d.note("that pins golangci-lint v2 and builds it with this module's Go version")
	d.note(`then: export PATH="$(go env GOPATH)/bin:$PATH"  if the binary is not already on PATH`)
}

var (
	lintVersion = regexp.MustCompile(`.* version v*([0-9][0-9.]*)`)
	lintGo      = regexp.MustCompile(`built with go([0-9][0-9.]*)`)
)

func (d *doctor) tierOne() {
	if executable := d.lookPath("make"); executable != "" {
		// #nosec G204 -- lookPath checks the absolute path to a regular make executable on the diagnostic PATH. The --version argument is fixed.
		v := d.output(exec.Command(executable, "--version"))
		d.good(firstLine(v))
	} else {
		d.bad("make is not on PATH")
		d.note("every tier-1 command is a make target; doctor itself is usually 'make doctor'")
		d.hint(hints["make"])
		d.tier1++
	}

	executable := d.lookPath("go")
	// #nosec G204 -- lookPath checks the absolute path to a regular Go executable on the diagnostic PATH. The env GOVERSION arguments are fixed.
	v := strings.TrimPrefix(strings.TrimSpace(d.output(exec.Command(executable, "env", "GOVERSION"))), "go")
	switch {
	case executable == "":
		d.bad("go is not on PATH")
		d.hint(hints["go"])
		d.tier1++
	case !versionAtLeast(cmp.Or(v, "0"), d.goMin):
		d.bad(fmt.Sprintf("go %s is too old; need %s or newer", v, d.goMin))
		d.note("go.mod declares go " + d.goMin + ", and a lower toolchain cannot build it")
		d.hint(hints["go"])
		d.tier1++
	default:
		d.good("go " + v)
	}

	cli, suffix := "terraform", ""
	executable = d.lookPath(cli)
	if executable == "" {
		cli, suffix = "tofu", " (terraform not found; scripts fall back to this)"
		executable = d.lookPath(cli)
	}
	if executable == "" {
		d.bad("neither terraform nor tofu is on PATH")
		d.hint(hints["terraform"])
		d.tier1++
	} else {
		// #nosec G204 -- lookPath checks the absolute path to a regular Terraform or OpenTofu executable on the diagnostic PATH. The version argument is fixed.
		out := d.output(exec.Command(executable, "version"))
		var version string
		if fields := strings.Fields(firstLine(out)); len(fields) > 1 {
			version = fields[1]
		}
		d.good(cli + " " + version + suffix)
	}

	d.checkLinter()

	d.devOverride()
}

func (d *doctor) checkLinter() {
	executable := d.lookPath("golangci-lint")
	if executable == "" {
		d.bad("golangci-lint is not on PATH")
		d.note("make check runs it")
		d.golangciHint()
		d.tier1++
		return
	}
	// #nosec G204 -- lookPath checks the absolute path to a regular golangci-lint executable on the diagnostic PATH. The version argument is fixed.
	out := d.output(exec.Command(executable, "version"))
	ver, goVer := "", ""
	if m := lintVersion.FindStringSubmatch(out); m != nil {
		ver = m[1]
	}
	if m := lintGo.FindStringSubmatch(out); m != nil {
		goVer = m[1]
	}
	switch {
	case ver == "":
		d.bad("golangci-lint is on PATH but its version could not be parsed")
		d.note("output was: " + cmp.Or(strings.TrimSpace(out), "<empty>"))
		d.golangciHint()
		d.tier1++
	case !versionAtLeast(ver, "2"):
		d.bad("golangci-lint " + ver + " is too old; need v2 (this repo's .golangci.yml is version 2)")
		d.golangciHint()
		d.tier1++
	case goVer != "" && !versionAtLeast(goVer, d.goMin):
		d.bad(fmt.Sprintf("golangci-lint %s was built with go%s; need go%s+ to lint this module", ver, goVer, d.goMin))
		d.note("make check fails: the Go language version used to build golangci-lint is lower than the targeted Go version")
		d.golangciHint()
		d.tier1++
	case goVer != "":
		d.good(fmt.Sprintf("golangci-lint %s (built with go%s)", ver, goVer))
	default:
		d.good("golangci-lint " + ver)
		d.warn("could not read the Go version golangci-lint was built with")
		d.note("if make check fails on the linter, run: make lint-install")
	}
}

var devOverrideOpen = regexp.MustCompile(`dev_overrides[ \t\f\r]*\{`)

var devOverridePair = regexp.MustCompile(`"([^"]*)"\s*=\s*"([^"]*)"|\}`)

func (d *doctor) devOverride() {
	rc := d.getenv("TF_CLI_CONFIG_FILE")
	if rc == "" {
		return
	}
	raw, err := cliout.ReadSelectedFile(rc)
	if err != nil {
		d.bad("TF_CLI_CONFIG_FILE points at a file that is not there")
		d.note("    " + rc)
		d.note("")
		d.note("Terraform treats this as a warning, ignores your dev override, and fails")
		d.note("later with a lock-file error that does not mention it. Re-run step 1 of")
		d.note("docs/guides/walkthrough.md, or unset the variable.")
		d.tier1++
		return
	}
	raw, diags := withoutHCLComments(raw, rc)
	if diags.HasErrors() {
		first := diags[0]
		d.bad("TF_CLI_CONFIG_FILE isn't valid HCL")
		d.note(fmt.Sprintf("    %s %s", first.Subject, first.Summary))
		d.note("Fix the syntax in this file and run make doctor again.")
		d.tier1++
		return
	}
	var addr, dir string
	if opening := devOverrideOpen.FindIndex(raw); opening != nil {
		if m := devOverridePair.FindStringSubmatch(string(raw[opening[1]:])); m != nil {
			addr, dir = m[1], m[2]
		}
	}
	typ := cmp.Or(addr[strings.LastIndex(addr, "/")+1:], "k0rdent")
	switch {
	case addr == "" && dir == "":
		d.bad("TF_CLI_CONFIG_FILE has no dev override in it")
		d.note("    " + rc)
		d.note("")
		d.note("Terraform will use the normal registry path. For a local development build,")
		d.note("re-run step 1 of docs/guides/walkthrough.md, or a make live-preflight for")
		d.note("docs/guides/walkthrough-hardware.md.")
		d.tier1++
	case !hasOverrideBinary(dir, typ):
		d.bad("the dev override names a directory with no provider binary in it")
		d.note("    " + dir)
		d.note("")
		d.note("Terraform will fall back to the registry and fail with a lock-file error.")
		d.note(`Rebuild into it: go build -o "` + dir + `/" .`)
		d.tier1++
	default:
		d.good("dev override resolves to a provider binary in " + dir)
	}
}

func hasOverrideBinary(dir, typ string) bool {
	binary, err := filepath.Abs(filepath.Join(dir, "terraform-provider-"+typ))
	if err != nil {
		return false
	}
	_, err = exec.LookPath(binary)
	return err == nil
}

func withoutHCLComments(raw []byte, filename string) ([]byte, hcl.Diagnostics) {
	tokens, diags := hclsyntax.LexConfig(raw, filename, hcl.Pos{Line: 1, Column: 1})
	if diags.HasErrors() {
		return nil, diags
	}
	clean := slices.Clone(raw)
	for _, token := range tokens {
		if token.Type != hclsyntax.TokenComment {
			continue
		}
		for i := token.Range.Start.Byte; i < token.Range.End.Byte; i++ {
			if clean[i] != '\n' && clean[i] != '\r' {
				clean[i] = ' '
			}
		}
	}
	return clean, diags
}

func (d *doctor) tierTwo() {
	for _, tool := range [][2]string{
		{"docker", "Docker (OrbStack, Docker Desktop, or Docker Engine)"},
		{"kind", "kind"}, {"helm", "helm"}, {"kubectl", "kubectl"}, {"jq", "jq"}, {"uv", "uv"},
	} {
		if d.lookPath(tool[0]) != "" {
			d.good(tool[1])
			continue
		}
		d.warn(tool[1] + " is not on PATH")
		d.hint(hints[tool[0]])
		d.tier2++
		if tool[0] != "docker" {
			d.tier2Cmds = append(d.tier2Cmds, tool[0])
		}
	}

	const kindMinCPU = 6
	if executable := d.lookPath(toolDocker); executable != "" {
		// #nosec G204 -- lookPath checks the absolute path to a regular Docker executable on the diagnostic PATH. The version and format arguments are fixed.
		if _, running := quiet.Run(d.env, d.repo, exec.Command(executable, "version", "--format", "{{.Server.Version}}")); !running {
			d.warn("docker is installed but the daemon is not running")
			d.hint(hints["daemon"])
			d.tier2++
		} else {
			d.good("docker daemon is running")
			// #nosec G204 -- lookPath checks the absolute path to a regular Docker executable on the diagnostic PATH. The info and format arguments are fixed.
			out := d.output(exec.Command(d.lookPath(toolDocker), "info", "--format", "{{.NCPU}}"))
			cpus, err := strconv.Atoi(strings.TrimSpace(out))
			switch {
			case err != nil:
				d.warn("could not read the docker CPU count")
			case cpus >= kindMinCPU:
				d.good(fmt.Sprintf("docker has %d CPUs", cpus))
			default:
				d.warn(fmt.Sprintf("docker has only %d CPUs; the kind stack needs about %d", cpus, kindMinCPU))
				d.note("with fewer, pods stay Pending on 'Insufficient cpu' and 'make real-api-stack' times out")
				d.hint(hints["cpus"])
				d.tier2++
			}
		}
	}

	if len(d.tier2Cmds) > 0 {
		missing := strings.Join(d.tier2Cmds, " ")
		d.note("")
		d.hint([3]string{"install the missing ones with: brew install " + missing,
			"missing tier-2 tools: " + missing + ". Linux hints are next to each warn above (not Homebrew)", "missing tier-2 tools: " + missing})
	}
}
