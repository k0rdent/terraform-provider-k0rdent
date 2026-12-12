// Command doctor checks this machine can run the tests, before anything long
// fails halfway.
//
//	go run ./internal/tools/doctor    or make doctor
//
// Tier 1 is the local fake: `make check`, `make demo`, `make plan-fake`. A
// missing tool is an error.
//
// Tier 2 is a local kind stack serving the real API on http://localhost:8000.
// A missing tool is a warning, since most people never need it.
//
// Exits 0 when tier 1 can run, 1 when it can't, and 2 when the report can't
// be written. Tier 2 never fails it.
// Go itself is checked before this runs: make doctor says so when go isn't
// on PATH, and go run refuses a toolchain older than go.mod, naming both
// versions.
package main

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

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

// osKind is darwin, linux or other, which decides the install hints.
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

// lookPath finds name on the PATH this doctor was given.
func (d *doctor) lookPath(name string) string {
	for _, dir := range filepath.SplitList(d.getenv("PATH")) {
		p := filepath.Join(cmp.Or(dir, "."), name)
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// output is what name printed with args, found on the doctor's PATH: ""
// when it isn't there, and whatever it printed when it failed.
func (d *doctor) output(name string, args ...string) string {
	out, _ := d.run(name, args...)
	return out
}

// succeeds is whether name ran with args and exited 0.
func (d *doctor) succeeds(name string, args ...string) bool {
	_, ok := d.run(name, args...)
	return ok
}

func (d *doctor) run(name string, args ...string) (string, bool) {
	if p := d.lookPath(name); p != "" {
		return quiet.Run(d.env, d.repo, p, args...)
	}
	return "", false
}

func firstLine(s string) string { return strings.SplitN(s, "\n", 2)[0] }

// versionAtLeast is whether a >= b, comparing major.minor.patch. A missing
// part counts as 0, a leading "v" or "go" is dropped, and anything after a
// part's digits is ignored.
func versionAtLeast(a, b string) bool {
	parts := func(v string) [3]int {
		v = strings.TrimPrefix(strings.TrimPrefix(v, "v"), "go")
		var n [3]int
		for i, p := range strings.SplitN(v, ".", 3) {
			if num, err := strconv.Atoi(regexp.MustCompile(`^[0-9]*`).FindString(p)); err == nil {
				n[i] = num
			}
		}
		return n
	}
	x, y := parts(a), parts(b)
	for i := range 3 {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return true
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
	// The floor is the full version go.mod declares, since Go refuses to
	// build a module that declares a newer one than the toolchain.
	d.goMin = "1.26.12"
	if mod, err := os.ReadFile(filepath.Join(abs, "go.mod")); err == nil {
		if m := regexp.MustCompile(`(?m)^go (\S+)`).FindSubmatch(mod); m != nil {
			d.goMin = string(m[1])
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

// exit is code, or 2 when the report didn't all reach out.
func (d *doctor) exit(code int) int {
	if err := d.out.Err(); err != nil {
		fmt.Fprintln(os.Stderr, "doctor: write the report:", err)
		return 2
	}
	return code
}

// hints are how to install or fix each thing the doctor checks, on macOS,
// on Linux, and elsewhere. GOMIN is go.mod's Go version.
var hints = map[string][3]string{
	"make":      {"install: xcode-select --install   or: brew install make", "install: sudo apt-get install -y make", "install GNU make"},
	"go":        {"install: brew install go", "install: https://go.dev/doc/install  (need GOMIN+; apt's golang-go is often too old)", "install Go GOMIN+ from https://go.dev/doc/install"},
	"terraform": {"install: brew install hashicorp/tap/terraform   or: brew install opentofu", "install: HashiCorp apt, https://developer.hashicorp.com/terraform/install  or OpenTofu", "install Terraform from https://developer.hashicorp.com/terraform/install"},
	"python3":   {"install: brew install python", "install: sudo apt-get install -y python3", "install Python 3"},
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

// hint notes each line of the hint for this OS.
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
	// Run directly, this still needs make: every command it suggests is a
	// target.
	if d.lookPath("make") != "" {
		v := d.output("make", "--version")
		d.good(firstLine(v))
	} else {
		d.bad("make is not on PATH")
		d.note("every tier-1 command is a make target; doctor itself is usually 'make doctor'")
		d.hint(hints["make"])
		d.tier1++
	}

	if d.lookPath("go") == "" {
		d.bad("go is not on PATH")
		d.hint(hints["go"])
		d.tier1++
	} else {
		v := d.output("go", "env", "GOVERSION")
		v = strings.TrimPrefix(strings.TrimSpace(v), "go")
		if versionAtLeast(cmp.Or(v, "0"), d.goMin) {
			d.good("go " + v)
		} else {
			d.bad(fmt.Sprintf("go %s is too old; need %s or newer", v, d.goMin))
			d.note("go.mod declares go " + d.goMin + ", and a lower toolchain cannot build it")
			d.hint(hints["go"])
			d.tier1++
		}
	}

	// Either works, and the scripts prefer terraform.
	cliVersion := func(name string) string {
		v := d.output(name, "version")
		if f := strings.Fields(firstLine(v)); len(f) > 1 {
			return f[1]
		}
		return ""
	}
	switch {
	case d.lookPath("terraform") != "":
		d.good("terraform " + cliVersion("terraform"))
	case d.lookPath("tofu") != "":
		d.good("tofu " + cliVersion("tofu") + " (terraform not found; scripts fall back to this)")
	default:
		d.bad("neither terraform nor tofu is on PATH")
		d.hint(hints["terraform"])
		d.tier1++
	}

	// v1 can't load .golangci.yml, and a v2 built with a Go older than go.mod
	// refuses to lint the module.
	if d.lookPath("golangci-lint") == "" {
		d.bad("golangci-lint is not on PATH")
		d.note("make check runs it")
		d.golangciHint()
		d.tier1++
	} else {
		out := d.output("golangci-lint", "version")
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

	if d.lookPath("python3") != "" {
		v := d.output("python3", "--version")
		if f := strings.Fields(v); len(f) > 1 {
			v = f[1]
		}
		d.good("python3 " + strings.TrimSpace(v))
	} else {
		d.bad("python3 is not on PATH")
		d.note("make live and the scripts it shares helpers with read JSON with it")
		d.hint(hints["python3"])
		d.tier1++
	}

	d.devOverride()
}

// devOverridePair is the first "<source address>" = "<directory>" pair inside
// dev_overrides, whether the block is written on one line or across several.
var devOverridePair = regexp.MustCompile(`"([^"]*)"\s*=\s*"([^"]*)"`)

// devOverride checks TF_CLI_CONFIG_FILE. A missing CLI config file is only a
// warning to Terraform. It drops the dev override and fails later with a
// lock-file error that doesn't name the cause.
func (d *doctor) devOverride() {
	rc := d.getenv("TF_CLI_CONFIG_FILE")
	if rc == "" {
		return
	}
	raw, err := os.ReadFile(rc) //nolint:gosec // the file the user's environment names
	if err != nil {
		d.bad("TF_CLI_CONFIG_FILE points at a file that is not there")
		d.note("    " + rc)
		d.note("")
		d.note("Terraform treats this as a warning, ignores your dev override, and fails")
		d.note("later with a lock-file error that does not mention it. Re-run step 1 of")
		d.note("docs/walkthrough.md, or unset the variable.")
		d.tier1++
		return
	}
	var addr, dir string
	inBlock := false
	for _, line := range strings.Split(string(raw), "\n") {
		if i := regexp.MustCompile(`dev_overrides\s*\{`).FindStringIndex(line); i != nil && !inBlock {
			inBlock, line = true, line[i[1]:]
		}
		if !inBlock {
			continue
		}
		if m := devOverridePair.FindStringSubmatch(line); m != nil {
			addr, dir = m[1], m[2]
			break
		}
		if strings.Contains(line, "}") {
			break
		}
	}
	// The binary is terraform-provider-<type>, the address's last segment.
	typ := cmp.Or(addr[strings.LastIndex(addr, "/")+1:], "k0rdent")
	switch info, err := os.Stat(filepath.Join(dir, "terraform-provider-"+typ)); {
	case addr == "" && dir == "":
		d.bad("TF_CLI_CONFIG_FILE has no dev override in it")
		d.note("    " + rc)
		d.note("")
		d.note("Terraform will resolve the provider from a registry it was never published")
		d.note("to, and fail with a lock-file error. Re-run step 1 of docs/walkthrough.md, or")
		d.note("a make live-preflight for docs/walkthrough-hardware.md.")
		d.tier1++
	case err != nil || info.Mode().Perm()&0o111 == 0:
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
		// Docker isn't a brew formula, so it stays out of the brew install
		// line.
		if tool[0] != "docker" {
			d.tier2Cmds = append(d.tier2Cmds, tool[0])
		}
	}

	// OrbStack's default of 2 CPUs leaves the kind stack's pods Pending.
	const kindMinCPU = 6
	if d.lookPath("docker") != "" {
		if !d.succeeds("docker", "version", "--format", "{{.Server.Version}}") {
			d.warn("docker is installed but the daemon is not running")
			d.hint(hints["daemon"])
			d.tier2++
		} else {
			d.good("docker daemon is running")
			out := d.output("docker", "info", "--format", "{{.NCPU}}")
			cpus, err := strconv.Atoi(strings.TrimSpace(out))
			switch {
			case err != nil:
				d.warn("could not read the docker CPU count")
			case cpus >= kindMinCPU:
				d.good(fmt.Sprintf("docker has %d CPUs", cpus))
			default:
				d.warn(fmt.Sprintf("docker has only %d CPUs; the kind stack needs about %d", cpus, kindMinCPU))
				d.note("with fewer, pods stay Pending on 'Insufficient cpu' and 'make kind-up' times out")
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
