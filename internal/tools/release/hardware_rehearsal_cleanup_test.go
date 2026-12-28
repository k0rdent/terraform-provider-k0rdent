package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// TestRehearseTheCleanup runs the release's own cleanup, through make, against
// a fake in its own process. A run records what's there, creates a cluster, and
// is killed. The resumed one deletes that cluster and leaves somebody else's.
func TestRehearseTheCleanup(t *testing.T) {
	clis := strings.Fields(os.Getenv(rehearsalCLIs))
	if len(clis) == 0 {
		t.Skipf("not run: %s names the pinned CLIs", rehearsalCLIs)
	}
	t.Chdir("../../..")
	settings := startFake(t)
	d := &hardwareReleaseDriver{do: settings, directory: t.TempDir(), cliDir: filepath.Dir(filepath.Dir(clis[0])), report: &lockedWriter{w: io.Discard}}
	d.do[realapi.HardwareSweepNames] = filepath.Join(d.directory, "hardware-names")
	run, err := sweepRunID(d.directory)
	if err != nil {
		t.Fatal(err)
	}
	d.do[realapi.HardwareSweepRun] = run
	list := realapi.SweepList{Path: d.do[realapi.HardwareSweepNames], Run: run, Endpoint: settings["K0RDENT_ENDPOINT"]}
	if err := realapi.StartHardwareSweep(list.Path, list.Run, list.Endpoint); err != nil {
		t.Fatal(err)
	}
	rehearsedCluster(t, d, "somebody-elses")
	if err := d.recordWhatIsThere(t.Context()); err != nil {
		t.Fatalf("%v\n%s", err, sweepLogs(t, d.directory))
	}
	if err := realapi.RecordHardwareName(list, "cluster", "acc-pipeline-ours"); err != nil {
		t.Fatal(err)
	}
	if err := realapi.RecordCreate(list, rehearsedCluster(t, d, "acc-pipeline-ours")); err != nil {
		t.Fatal(err)
	}
	if err := d.cleanUpEarlier(t.Context()); err != nil {
		t.Fatalf("%v\n%s", err, sweepLogs(t, d.directory))
	}
	if ours, theirs := clusterStatus(t, d, "acc-pipeline-ours"), clusterStatus(t, d, "somebody-elses"); ours != http.StatusNotFound || theirs != http.StatusOK {
		t.Errorf("after the cleanup the run's cluster answers %d and somebody else's %d, want 404 and 200\n%s", ours, theirs, sweepLogs(t, d.directory))
	}
	if len(d.ledger.pending) != 1 {
		t.Errorf("%d releases are pending, want the earlier attempt's", len(d.ledger.pending))
	}
}

func startFake(t *testing.T) env {
	t.Helper()
	dir := t.TempDir()
	binary, secrets := filepath.Join(dir, "fakeapi"), filepath.Join(dir, "secrets")
	if out, err := exec.Command("go", "build", "-o", binary, "./internal/tools/fakeapi").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	fake := exec.Command(binary, "-exit-with-stdin", "-secrets-file", secrets)
	stdin, err := fake.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	fake.Stdout, fake.Stderr = log, log
	if err := fake.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := stdin.Close(); err != nil {
			t.Error(err)
		}
		if err := fake.Wait(); err != nil {
			t.Logf("the fake ended with %v", err)
		}
		if err := log.Close(); err != nil {
			t.Error(err)
		}
	})
	address := regexp.MustCompile(`http://(127\.0\.0\.1:[0-9]+)`)
	var host string
	if !testwait.Within(t.Context(), 30*time.Second, 100*time.Millisecond, func(context.Context) bool {
		if found := address.FindStringSubmatch(string(readFile(t, log.Name()))); found != nil {
			host = found[1]
		}
		return host != ""
	}) {
		t.Fatalf("the fake didn't start: %s", readFile(t, log.Name()))
	}
	settings := maps.Clone(environ(os.Environ()))
	lines := bufio.NewScanner(strings.NewReader(string(readFile(t, secrets))))
	for lines.Scan() {
		if name, value, ok := strings.Cut(lines.Text(), "="); ok {
			settings[name] = strings.Trim(value, "'")
		}
	}
	maps.Copy(settings, env{"K0RDENT_ENDPOINT": "http://" + host, "REAL_API_CONFIRM": host, "K0RDENT_REGION": "us-texas-1", "K0RDENT_PROJECT": "demo",
		"K0RDENT_CLIENT_ID": settings["FAKE_CLIENT_ID"], "K0RDENT_CLIENT_SECRET": settings["FAKE_CLIENT_SECRET"]})
	return settings
}

func rehearsedCluster(t *testing.T, d *hardwareReleaseDriver, id string) *http.Response {
	t.Helper()
	api, err := d.client()
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"id":%q,"clusterType":"/v1/regions/us-texas-1/compute/cluster-types/gpu-training","nodePools":[]}`, id)
	resp, err := api.CreateClusterWithBody(t.Context(), d.do["K0RDENT_REGION"], d.do["K0RDENT_PROJECT"], "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := resp.Body.Close(); err != nil {
			t.Error(err)
		}
	})
	if resp.StatusCode >= http.StatusMultipleChoices {
		raw, readErr := io.ReadAll(resp.Body)
		t.Fatalf("creating %s answered %d: %s %v", id, resp.StatusCode, raw, readErr)
	}
	return resp
}

func clusterStatus(t *testing.T, d *hardwareReleaseDriver, id string) int {
	t.Helper()
	resp, err := d.api.GetCluster(t.Context(), d.do["K0RDENT_REGION"], d.do["K0RDENT_PROJECT"], id, &k0rdent.GetClusterParams{})
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode
}

func sweepLogs(t *testing.T, dir string) string {
	t.Helper()
	logs, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, log := range logs {
		all.Write(readFile(t, log))
	}
	if list, err := os.ReadFile(filepath.Join(dir, "hardware-names")); err == nil {
		all.WriteString("The run's list:\n" + string(list))
	}
	return all.String()
}
