package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const (
	phaseApply   = "apply"
	phaseDestroy = "destroy"
	phaseRefresh = "refresh"
	flagNoInput  = "-input=false"
	flagNoColor  = "-no-color"
)

type options struct {
	sizes        []int
	parallelism  []int
	latency      time.Duration
	pollInterval string
	repeat       int
	terraform    string
	out          string
	budget       string
	results      string
	keep         bool
}

func main() {
	var o options
	var sizes, parallelism string
	flag.StringVar(&sizes, "sizes", "10,100,500,1000", "comma-separated resource counts, each a multiple of ten")
	flag.StringVar(&parallelism, "parallelism", "10,4,32", "comma-separated -parallelism values; Terraform's default is 10")
	flag.DurationVar(&o.latency, "latency", 3*time.Millisecond, "the round trip the fake adds to every API request")
	flag.StringVar(&o.pollInterval, "poll-interval", "100ms", "the provider's poll_interval while a create or delete settles")
	flag.IntVar(&o.repeat, "repeat", 3, "how many times plan and refresh run; the median is kept")
	flag.StringVar(&o.terraform, "terraform", envOr("TF_BIN", "terraform"), "the Terraform binary")
	flag.StringVar(&o.out, "out", ".bench", "where results.json, results.md and each command's output go")
	flag.StringVar(&o.budget, "budget", "", "a budget file to hold the results to; a breach exits 1")
	flag.StringVar(&o.results, "results", "", "hold an earlier run's results.json to -budget rather than measuring again")
	flag.BoolVar(&o.keep, "keep", false, "keep the run directory, with every configuration and log")
	flag.Parse()

	var err error
	if o.sizes, err = ints(sizes); err != nil {
		log.Fatalf("bench: -sizes: %v", err)
	}
	if o.parallelism, err = ints(parallelism); err != nil {
		log.Fatalf("bench: -parallelism: %v", err)
	}
	if o.results != "" {
		err = recheck(o)
	} else {
		err = run(o)
	}
	if err != nil {
		log.Fatalf("bench: %v", err)
	}
}

func recheck(o options) error {
	if o.budget == "" {
		return errors.New("-results needs -budget to check them against")
	}
	raw, err := os.ReadFile(o.results)
	if err != nil {
		return err
	}
	var res results
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("%s: %w", o.results, err)
	}
	return holdToBudget(res, o.budget)
}

type benchmarkCLI struct {
	execpath.TerraformCLI
	argv0 string
}

func pinBenchmarkCLI(name string) (benchmarkCLI, error) {
	selected, err := exec.LookPath(name)
	if err != nil {
		return benchmarkCLI{}, err
	}
	cli, err := execpath.PinTerraformCLI(selected)
	if err != nil {
		return benchmarkCLI{}, err
	}
	return benchmarkCLI{TerraformCLI: cli, argv0: selected}, nil
}

func run(o options) error {
	if o.repeat <= 0 {
		return errors.New("-repeat must be a positive whole number")
	}
	tf, err := pinBenchmarkCLI(o.terraform)
	if err != nil {
		return fmt.Errorf("find %s: %w", o.terraform, err)
	}
	if err = os.MkdirAll(o.out, 0o700); err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "k0rdent-bench-")
	if err != nil {
		return err
	}
	if !o.keep {
		defer os.RemoveAll(work)
	} else {
		log.Printf("run directory: %s", work)
	}

	bins, err := build(work)
	if err != nil {
		return err
	}
	env, err := machine(tf.TerraformCLI)
	if err != nil {
		return err
	}
	res := results{Machine: env, Latency: o.latency.String(), PollInterval: o.pollInterval, Repeat: o.repeat}

	kinds := make(map[int]kindCount, len(o.sizes))
	for _, size := range o.sizes {
		e, err := generate(size, o.pollInterval)
		if err != nil {
			return err
		}
		kinds[size] = e.kinds
		for _, p := range o.parallelism {
			log.Printf("%d resources, -parallelism=%d", size, p)
			ms, err := measure(o, tf, bins, work, e, p)
			res.Measurements = append(res.Measurements, ms...)
			if err != nil {
				return errors.Join(fmt.Errorf("%d resources at -parallelism=%d: %w", size, p, err), res.write(o.out))
			}
			for _, m := range ms {
				log.Printf("  %-8s %7.2fs  %5d requests (%.2f a resource, %d lists)  peak provider %.0f MiB, terraform %.0f MiB  cpu terraform and provider %.1fs (provider %.1fs), fake %.1fs",
					m.Phase, m.Seconds, m.Requests.Total, m.PerResource, m.peakListReads(), m.ProviderMiB, m.TerraformMiB,
					m.TerraformCPU, m.ProviderCPU, m.FakeCPU)
			}
		}
	}
	res.Kinds = kinds
	if err := res.write(o.out); err != nil {
		return err
	}
	fmt.Print(res.markdown())

	if o.budget == "" {
		return nil
	}
	return holdToBudget(res, o.budget)
}

func holdToBudget(res results, path string) error {
	b, err := readBudget(path)
	if err != nil {
		return err
	}
	if err := res.checkCoverage(b); err != nil {
		return err
	}
	if breaches := b.check(res); len(breaches) > 0 {
		for _, br := range breaches {
			fmt.Fprintln(os.Stderr, "BUDGET:", br)
		}
		return fmt.Errorf("%d budget breaches against %s", len(breaches), path)
	}
	fmt.Printf("\nWithin every limit in %s.\n", path)
	return nil
}

type benchFake struct{ path string }

type binaries struct {
	fake                benchFake
	provider, cliConfig string
}

func build(work string) (binaries, error) {
	fakePath := filepath.Join(work, "bin", "fakeapi")
	var b binaries
	dir := filepath.Join(work, "plugins")
	b.provider = filepath.Join(dir, "terraform-provider-"+provider.ProviderTypeName)
	for _, step := range []execpath.GoBuild{
		{Output: fakePath, Package: "./internal/tools/fakeapi"},
		{Output: b.provider, Package: ".", MainVersion: "0.0.0-bench"},
	} {
		args, err := step.Args()
		if err != nil {
			return b, err
		}
		// #nosec G204 -- GoBuild.Args checks the two fixed build packages and the provider version and yields an absolute output path. Pin checks the selected Go path is an absolute regular file.
		cmd := exec.Command("go", args...)
		if err := execpath.Pin(cmd); err != nil {
			return b, err
		}
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			return b, fmt.Errorf("build %s: %w", step.Package, err)
		}
	}
	if err := execpath.CheckBuilt(fakePath); err != nil {
		return b, err
	}
	b.fake = benchFake{path: fakePath}
	b.cliConfig = filepath.Join(work, "terraform.rc")
	rc := fmt.Sprintf("provider_installation {\n  dev_overrides {\n    %q = %q\n  }\n  direct {}\n}\n",
		provider.RegistryNamespace+"/"+provider.ProviderTypeName, dir)
	return b, os.WriteFile(b.cliConfig, []byte(rc), 0o600)
}

func measure(o options, tf benchmarkCLI, bins binaries, work string, e estate, p int) ([]measurement, error) {
	dir := filepath.Join(work, fmt.Sprintf("n%d-p%d", e.size, p))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(e.hcl), 0o600); err != nil {
		return nil, err
	}
	f, err := startFake(bins.fake, dir, o.latency)
	if err != nil {
		return nil, err
	}
	defer f.stop()

	env := append(scrubbed(os.Environ()),
		"TF_CLI_CONFIG_FILE="+bins.cliConfig,
		"TF_IN_AUTOMATION=1",
		"CHECKPOINT_DISABLE=1",
		"TF_VAR_endpoint="+f.url,
		provider.EnvVar("CLIENT_ID")+"="+f.clientID,
		provider.EnvVar("CLIENT_SECRET")+"="+f.clientSecret,
	)
	steps := []struct {
		phase   string
		times   int
		wantOK0 bool
	}{
		{phaseApply, 1, false},
		{"plan", o.repeat, true},
		{phaseRefresh, o.repeat, true},
		{phaseDestroy, 1, false},
	}
	workspace := benchmarkWorkspace{dir: dir, env: env}
	var out []measurement
	for _, s := range steps {
		m := measurement{Size: e.size, Parallelism: p, Phase: s.phase}
		var cpu struct{ terraform, provider, fake []float64 }
		for i := range s.times {
			before, err := f.logLines()
			if err != nil {
				return out, err
			}
			logPath := filepath.Join(dir, fmt.Sprintf("%s-%d.out", s.phase, i))
			fakeCPU := cpuOf(f.cmd.Process.Pid)
			r, err := workspace.timePhase(tf, s.phase, p, logPath, bins.provider)
			if err != nil {
				return out, fmt.Errorf("%s: %w\n%s", s.phase, err, tail(logPath, 40))
			}
			if r.code != 0 {
				what := "failed"
				if r.code == 2 && s.wantOK0 {
					what = "proposed changes after an apply that changed nothing, so the plan isn't accurate"
				}
				return out, fmt.Errorf("terraform %s %s (exit %d)\n%s", s.phase, what, r.code, tail(logPath, 40))
			}
			counts, err := f.requestsSince(before)
			if err != nil {
				return out, err
			}
			m.Runs = append(m.Runs, r.seconds)
			m.RequestRuns = append(m.RequestRuns, counts)
			if len(m.RequestRuns) == 1 || counts.Total-counts.Mints > m.Requests.Total-m.Requests.Mints {
				m.Requests = counts
			}
			m.ProviderMiB = max(m.ProviderMiB, r.providerMiB)
			m.TerraformMiB = max(m.TerraformMiB, r.terraformMiB)
			cpu.terraform = append(cpu.terraform, r.terraformCPU)
			cpu.provider = append(cpu.provider, r.providerCPU)
			cpu.fake = append(cpu.fake, cpuOf(f.cmd.Process.Pid)-fakeCPU)
		}
		m.Seconds = median(m.Runs)
		m.TerraformCPU, m.ProviderCPU, m.FakeCPU = median(cpu.terraform), median(cpu.provider), median(cpu.fake)
		m.PerResource = float64(m.Requests.Total-m.Requests.Mints) / float64(e.size)
		out = append(out, m)
	}
	return out, nil
}

func benchPhaseArgs(phase string, parallelism int) ([]string, error) {
	if parallelism <= 0 {
		return nil, fmt.Errorf("parallelism must be positive")
	}
	parallel := "-parallelism=" + strconv.Itoa(parallelism)
	switch phase {
	case phaseApply, phaseDestroy:
		return []string{phase, "-auto-approve", flagNoInput, flagNoColor, parallel}, nil
	case "plan":
		return []string{"plan", "-detailed-exitcode", flagNoInput, flagNoColor, "-lock=false", parallel}, nil
	case phaseRefresh:
		return []string{"plan", "-refresh-only", "-detailed-exitcode", flagNoInput, flagNoColor, "-lock=false", parallel}, nil
	default:
		return nil, fmt.Errorf("unknown benchmark phase %q", phase)
	}
}

type benchmarkWorkspace struct {
	dir string
	env []string
}

func (w benchmarkWorkspace) timePhase(tf benchmarkCLI, phase string, parallelism int, logPath string, providerBin string) (commandRun, error) {
	args, err := benchPhaseArgs(phase, parallelism)
	if err != nil {
		return commandRun{}, err
	}
	if checkErr := tf.Check(); checkErr != nil {
		return commandRun{}, checkErr
	}
	logf, err := os.Create(filepath.Clean(logPath))
	if err != nil {
		return commandRun{}, err
	}
	defer logf.Close()
	// #nosec G204 -- TerraformCLI checks the selected file identity, size, modification time and mode. benchPhaseArgs selects the fixed phase flags and accepts only positive numeric parallelism.
	cmd := exec.Command(tf.Path(), args...)
	cmd.Args[0] = tf.argv0
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = w.dir, w.env, logf, logf

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	if err = cmd.Start(); err != nil {
		return commandRun{}, err
	}
	s := &sampler{provider: providerBin, terraform: cmd.Process.Pid, interval: 100 * time.Millisecond}
	done := make(chan struct{})
	go func() { s.run(ctx); close(done) }()
	err = cmd.Wait()
	r := commandRun{seconds: time.Since(start).Seconds()}
	cancel()
	<-done

	var exit *exec.ExitError
	if errors.As(err, &exit) {
		r.code, err = exit.ExitCode(), nil
	}
	r.providerMiB, r.terraformMiB, r.providerCPU = s.figures()
	if cmd.ProcessState != nil {
		r.terraformCPU = (cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()).Seconds()
	}
	return r, err
}

type commandRun struct {
	seconds                   float64
	providerMiB, terraformMiB float64
	providerCPU, terraformCPU float64
	code                      int
}

type fake struct {
	cmd                    *exec.Cmd
	url, log               string
	clientID, clientSecret string
}

func startFake(bin benchFake, dir string, latency time.Duration) (*fake, error) {
	f := &fake{log: filepath.Join(dir, "fake.log")}
	secrets := filepath.Join(dir, "fake-secrets.env")
	logf, err := os.Create(f.log)
	if err != nil {
		return nil, err
	}
	if checkErr := execpath.CheckBuilt(bin.path); checkErr != nil {
		return nil, checkErr
	}
	// #nosec G204 -- build produces the benchmark fake and CheckBuilt checks its path and mode. The secrets path and typed duration are values of fixed flags.
	f.cmd = exec.Command(bin.path, "-secrets-file", secrets, "-latency", latency.String())
	f.cmd.Stderr = logf
	stdout, err := f.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = f.cmd.Start(); err != nil {
		return nil, err
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		f.stop()
		return nil, fmt.Errorf("the fake printed no URL: %w", err)
	}
	f.url = strings.TrimSpace(line)
	go func() {
		if _, cerr := io.Copy(io.Discard, stdout); cerr != nil {
			log.Printf("bench: the fake's output: %v", cerr)
		}
	}()

	vals, err := readEnvFile(secrets)
	if err != nil {
		f.stop()
		return nil, err
	}
	f.clientID, f.clientSecret = vals["FAKE_CLIENT_ID"], vals["FAKE_CLIENT_SECRET"]
	if f.clientID == "" || f.clientSecret == "" {
		f.stop()
		return nil, errors.New("the fake's secrets file holds no client credential")
	}
	return f, nil
}

func (f *fake) stop() {
	if f.cmd.Process == nil {
		return
	}
	if err := f.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		log.Printf("bench: stop the fake: %v", err)
	}
	var exit *exec.ExitError
	if err := f.cmd.Wait(); err != nil && !errors.As(err, &exit) {
		log.Printf("bench: wait for the fake: %v", err)
	}
}

func (f *fake) logLines() (int, error) {
	b, err := os.ReadFile(f.log)
	return strings.Count(string(b), "\n"), err
}

func (f *fake) requestsSince(skip int) (requestCounts, error) {
	b, err := os.ReadFile(f.log)
	if err != nil {
		return requestCounts{}, err
	}
	lines := strings.SplitAfterN(string(b), "\n", skip+1)
	rest := ""
	if len(lines) > skip {
		rest = lines[skip]
	}
	return countRequests(strings.NewReader(rest))
}

func readEnvFile(path string) (map[string]string, error) {
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	vals := map[string]string{}
	for line := range strings.Lines(string(b)) {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && !strings.HasPrefix(k, "#") {
			vals[k] = strings.Trim(v, "'")
		}
	}
	return vals, nil
}

func scrubbed(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		return strings.HasPrefix(kv, provider.EnvPrefix()) || strings.HasPrefix(kv, "TF_")
	})
}

func machine(tf execpath.TerraformCLI) (environment, error) {
	if err := tf.Check(); err != nil {
		return environment{}, err
	}
	// #nosec G204 -- TerraformCLI checks the selected file identity, size, modification time and mode and the command uses the fixed JSON version query.
	v, err := exec.Command(tf.Path(), "version", "-json").Output()
	if err != nil {
		return environment{}, fmt.Errorf("%s version: %w", tf.Path(), err)
	}
	var tv struct {
		Version string `json:"terraform_version"`
	}
	if err = json.Unmarshal(v, &tv); err != nil {
		return environment{}, fmt.Errorf("%s version -json: %w", tf.Path(), err)
	}
	if !semver.IsValid("v" + tv.Version) {
		return environment{}, fmt.Errorf("invalid Terraform version %q", tv.Version)
	}
	env := environment{OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: runtime.NumCPU(), Go: runtime.Version(), Terraform: tv.Version}
	if b, err := exec.Command("uname", "-mrs").Output(); err == nil {
		env.Kernel = strings.TrimSpace(string(b))
	}
	if runtime.GOOS == "darwin" {
		if b, err := exec.Command("sysctl", "-n", "machdep.cpu.brand_string").Output(); err == nil {
			env.CPU = strings.TrimSpace(string(b))
		}
		if b, err := exec.Command("sysctl", "-n", "hw.memsize").Output(); err == nil {
			if n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil {
				env.MemoryGiB = float64(n) / (1 << 30)
			}
		}
	} else if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for line := range strings.Lines(string(b)) {
			if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "model name" {
				env.CPU = strings.TrimSpace(v)
				break
			}
		}
	}
	return env, nil
}

func tail(path string, n int) string {
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return fmt.Sprintf("(the output in %s couldn't be read: %v)", path, err)
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

func ints(s string) ([]int, error) {
	var out []int
	for f := range strings.SplitSeq(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("%q isn't a positive whole number", f)
		}
		out = append(out, n)
	}
	return out, nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
