//go:build unix

package realapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

func checkHardwareVersionUpgrade(t *testing.T, sc *scenario, outcome string) {
	t.Helper()
	sc.prepare(t)
	sc.clusterType = "walkthrough-version-upgrade"
	switch outcome {
	case "one-version":
		seedHardwareVersions(t, sc, 0, 8, 1)
	case "failed":
		sc.clusterType = "gpu-inference" // version 5 accepts the request and fails reconciliation
	case "gpu-chain", "gpu-minlower":
		sc.clusterType = outcome
	case "published":
		sc.clusterType = "gpu-minlower"
	case "missing-default", "configured-default":
		minimum := 0
		if outcome == "configured-default" {
			minimum = 1
		}
		seedHardwareVersions(t, sc, 0, 8, 2, upgradeFixturePool("workers-system", 0), upgradeFixturePool("workers-third", minimum))
	default:
		seedHardwareVersions(t, sc, 0, 8, 2)
	}
	wire := watchStandInUpgrade(t, sc, outcome)
	list := filepath.Join(sc.dir, "sweep-list")
	if err := StartHardwareSweep(list, "upgrade-fixture", sc.landURL); err != nil {
		t.Fatal(err)
	}
	sc.extra = map[string]string{HardwareVersionUpgrade: "1", HardwareSweepNames: list, HardwareSweepRun: "upgrade-fixture"}
	sc.run(t)
	if outcome == "stopped" {
		sweepStoppedUpgrade(t, sc, wire)
	} else {
		checkUpgradeResult(t, sc, outcome)
	}
	if got := wire.creates.Load(); got != 2 {
		t.Errorf("the landscape got %d cluster creates, want only the baseline and worker clusters", got)
	}
	want := int32(1)
	if slices.Contains([]string{"one-version", "gpu-minlower", "deprecated", "withdrawn", "missing-default", "external-upgrade"}, outcome) {
		want = 0
	}
	if want == 0 && outcome != "external-upgrade" && strings.Contains(sc.output(), "fake/"+HardwareVersionUpgradeStep+"-apply started") {
		t.Error("the fake ran an upgrade even though the landscape selected no pair")
	}
	if slices.Contains([]string{"published", "deprecated", "withdrawn", "replaced", "external-upgrade"}, outcome) && !wire.changed.Load() {
		t.Error("the stand-in did not change during the run")
	}
	if wire.upgrades.Load() != want || wire.deletes.Load() != 1 || wire.otherWrites.Load() != 0 {
		t.Errorf("worker clusters got %d upgrades, %d deletes and %d extra writes, want %d, 1 and 0",
			wire.upgrades.Load(), wire.deletes.Load(), wire.otherWrites.Load(), want)
	}
	sc.leftNothing()
}

func upgradeFixturePool(id string, minimum int) map[string]any {
	return map[string]any{"id": id, "role": "worker", "nodeCountMin": minimum, "nodeCountMax": 8, "nodeCountDefault": minimum,
		"machineType": "/v1/regions/global/infrastructure/machine-types/gpu"}
}

func checkUpgradeResult(t *testing.T, sc *scenario, outcome string) {
	t.Helper()
	code := sc.wait()
	step := "real/" + HardwareVersionUpgradeStep
	results := filepath.Join(sc.runDir(), "results.txt")
	sc.passed("real/"+nodeLocalStep, "real/"+poolStep+"grow-worker", "real/"+hardwareMetadataDir+"-destroy")
	switch outcome {
	case "success":
		if code != 0 {
			t.Fatalf("the upgrade run exited %d:\n%s", code, sc.output())
		}
		sc.passed("fake/"+HardwareVersionUpgradeStep, step, step+"-replan", "fake drift")
		report := sc.read("real", HardwareVersionUpgradeStep+".log")
		t.Logf("landscape stand-in upgrade: %s", strings.TrimSpace(report))
		t.Logf("comparison fake upgrade: %s", strings.TrimSpace(sc.read("fake", HardwareVersionUpgradeStep+".log")))
		sc.has(results, "PASS +"+step+" +.*one accepted provider upgrade request, same cluster UID and 3 nodes, Ready Node, empty plan")
	case "one-version", "deprecated", "withdrawn":
		if code != 0 {
			t.Fatalf("the run with one version exited %d:\n%s", code, sc.output())
		}
		if outcome != "one-version" {
			sc.has(results, "PASS +real/"+HardwareCatalogProof+" +.* lists 2 available versions")
			sc.has(results, "PASS +real/"+HardwareVersionUpgradeCatalog+" +.* available versions "+standInVersionIDs(t, sc, 1)[0]+"$")
		}
		sc.has(results, "SKIP +"+step+" +"+HardwareVersionUpgradeOmitted)
	case "gpu-chain", "gpu-minlower", "published", "replaced", "missing-default", "configured-default":
		if code != 0 {
			t.Fatalf("the %s run exited %d:\n%s", outcome, code, sc.output())
		}
		switch outcome {
		case "gpu-chain":
			sc.has(results, "PASS +"+step+" +dddddddd-0000-4000-8000-000000000001 to dddddddd-0000-4000-8000-000000000002")
		case "gpu-minlower", "missing-default":
			sc.has(results, "SKIP +"+step+" +no compatible adjacent available cluster type versions")
		case "published":
			sc.has(results, "PASS +real/"+HardwareCatalogProof+" +.* lists 2 available versions")
			sc.has(results, "PASS +real/"+HardwareVersionUpgradeCatalog+" +.* available versions [0-9a-f-]+ [0-9a-f-]+ [0-9a-f-]+$")
			sc.has(results, "PASS +"+step+" +cccccccc-0000-4000-8000-000000000002 to ")
		case "replaced":
			versions := standInVersionIDs(t, sc, 3)
			sc.has(results, "PASS +real/"+HardwareCatalogProof+" +.* lists 2 available versions")
			sc.has(results, "PASS +real/"+HardwareVersionUpgradeCatalog+" +.* available versions "+strings.Join(versions, " ")+"$")
			sc.has(results, "PASS +"+step+" +"+versions[1]+" to "+versions[2]+",")
		case "configured-default":
			sc.passed(step, step+"-replan")
		}
	case "external-upgrade":
		if code != 1 {
			t.Errorf("the externally upgraded run exited %d, want 1:\n%s", code, sc.output())
		}
		sc.has(results, "FAIL +"+step+" +.*want exactly one provider upgrade request")
		if _, err := os.Stat(sc.record); !os.IsNotExist(err) {
			t.Fatalf("an external upgrade wrote a hardware record: %v", err)
		}
	default:
		if code != 1 {
			t.Fatalf("the %s upgrade exited %d, want 1:\n%s", outcome, code, sc.output())
		}
		sc.has(results, "FAIL +"+step+"-apply")
		want := "stand-in refused the cluster upgrade"
		if outcome == "failed" {
			want = "did not reconcile"
		}
		sc.has(filepath.Join(sc.runDir(), "real", HardwareVersionUpgradeStep+"-apply.log"), ".*"+regexp.QuoteMeta(want))
		if _, err := os.Stat(sc.record); !os.IsNotExist(err) {
			t.Fatalf("an unsuccessful upgrade wrote a hardware record: %v", err)
		}
	}
}

func standInVersionIDs(t *testing.T, sc *scenario, count int) []string {
	t.Helper()
	token, err := sc.mintToken()
	if err != nil {
		t.Fatal(err)
	}
	endpoint := sc.landURL + "/v1/regions/us-texas-1/compute/cluster-types/" + sc.clusterType + "/versions?status=available"
	code, raw, err := call(token, http.MethodGet, endpoint, nil)
	var page k0rdent.ClusterTypeVersionPage
	if err != nil || code != http.StatusOK || json.Unmarshal(raw, &page) != nil {
		t.Fatalf("read the stand-in catalog: HTTP %d %v: %s", code, err, raw)
	}
	if len(page.Versions) != count {
		t.Fatalf("the stand-in catalog lists %d versions, want %d", len(page.Versions), count)
	}
	slices.SortFunc(page.Versions, func(a, b k0rdent.ClusterTypeVersion) int { return int(*a.Version - *b.Version) })
	ids := make([]string, 0, len(page.Versions))
	for _, v := range page.Versions {
		ids = append(ids, v.VersionId.String())
	}
	return ids
}

func TestVersionUpgradeRequestEvidence(t *testing.T) {
	const path = "/v1/regions/test/projects/example/compute/clusters/worker/upgrade"
	target := uuid.New()
	accepted := fmt.Sprintf("{\"method\":\"POST\",\"path\":%q,\"status\":200,\"upgradeTo\":%q}\n", path, target)
	for _, tc := range []struct {
		name, recording string
		want            bool
	}{
		{"accepted", accepted, true},
		{"missing", "", false},
		{"wrong version", strings.Replace(accepted, target.String(), uuid.NewString(), 1), false},
		{"wrong cluster", strings.Replace(accepted, "/worker/", "/other/", 1), false},
		{"duplicate", accepted + accepted, false},
		{"unanswered then accepted", strings.Replace(accepted, "200", "0", 1) + accepted, false},
		{"extra cluster write", accepted + fmt.Sprintf("{\"method\":\"PATCH\",\"path\":%q}\n", strings.TrimSuffix(path, "/upgrade")), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkUpgradeRequest(strings.NewReader(tc.recording), path, target); (err == nil) != tc.want {
				t.Fatalf("checkUpgradeRequest returned %v for %s", err, tc.recording)
			}
		})
	}
}

type standInVersionUpgrade struct {
	creates, upgrades, deletes, otherWrites atomic.Int32
	earlyDeletes, heldReads                 atomic.Int32
	held                                    atomic.Pointer[heldVersionUpgrade]
	changed                                 atomic.Bool
	sweep                                   *standInSweepBudget
}

type heldVersionUpgrade struct {
	path string
	body []byte
}

type standInSweepBudget struct {
	start, accepted atomic.Pointer[time.Time]
	showedActive    atomic.Bool
}

const (
	standInSweepTimeout = 15 * time.Second
	standInSettlesAfter = 9 * time.Second
	standInDeletesAfter = 10 * time.Second
)

func watchStandInUpgrade(t *testing.T, sc *scenario, outcome string) *standInVersionUpgrade {
	t.Helper()
	upstream, err := url.Parse(sc.landURL)
	if err != nil {
		t.Fatal(err)
	}
	seen := &standInVersionUpgrade{}
	proxy := httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(upstream) }}
	switch outcome {
	case "stopped":
		seen.sweep = &standInSweepBudget{}
		proxy.ModifyResponse = seen.watchStoppedUpgrade
	case "published", "deprecated", "withdrawn", "replaced", "missing-default", "configured-default":
		proxy.ModifyResponse = func(r *http.Response) error {
			return seen.changeUpgradeCatalog(sc, upstream, r, outcome)
		}
	case "external-upgrade":
		proxy.ModifyResponse = func(r *http.Response) error {
			return seen.upgradeExternally(sc, upstream, r)
		}
	}
	land := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/compute/clusters") {
			seen.creates.Add(1)
		}
		if strings.Contains(r.URL.Path, "/compute/clusters/") && seen.intercept(w, r, outcome) {
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(land.Close)
	sc.landURL, sc.host = land.URL, strings.TrimPrefix(land.URL, "http://")
	return seen
}

func (s *standInVersionUpgrade) changeUpgradeCatalog(sc *scenario, upstream *url.URL, r *http.Response, outcome string) error {
	req := r.Request
	base := "/compute/cluster-types/" + sc.clusterType + "/versions"
	if req.Method == http.MethodDelete && strings.HasSuffix(req.URL.Path, "-walkthrough") && !strings.HasSuffix(req.URL.Path, "-pool-walkthrough") &&
		strings.Contains(req.URL.Path, "/compute/clusters/") && r.StatusCode/100 == 2 && s.changed.CompareAndSwap(false, true) {
		if outcome == "replaced" {
			if err := publishStandInVersion(upstream, req, base); err != nil {
				return err
			}
		}
		if outcome == "published" || outcome == "replaced" {
			return publishStandInVersion(upstream, req, base)
		}
	}
	if req.Method != http.MethodGet || r.StatusCode != http.StatusOK {
		return nil
	}
	withdrawn := withdrawnStandInVersion(outcome)
	if withdrawn > 0 && s.changed.Load() && strings.HasSuffix(req.URL.Path, base) && req.URL.Query().Get("status") == "available" {
		return editUpgradeCatalog(r, func(page *k0rdent.ClusterTypeVersionPage) {
			page.Versions = slices.DeleteFunc(page.Versions, func(v k0rdent.ClusterTypeVersion) bool { return pointed(v.Version) == withdrawn })
		})
	}
	if !strings.Contains(req.URL.Path, base+"/") || outcome == "published" {
		return nil
	}
	return editUpgradeCatalog(r, func(v *k0rdent.ClusterType) {
		if withdrawn > 0 && s.changed.Load() && pointed(v.Version) == withdrawn {
			v.Status = k0rdent.ClusterTypeVersionStatusDeprecated
		}
		if pointed(v.Version) != 1 {
			return
		}
		for i := range v.NodePools {
			if v.NodePools[i].Id == "workers-third" {
				v.NodePools[i].NodeCountDefault = nil
				if outcome == "configured-default" {
					two := int32(2)
					v.NodePools[i].NodeCountDefault = &two
				}
			}
		}
	})
}

func withdrawnStandInVersion(outcome string) int32 {
	switch outcome {
	case "deprecated":
		return 1
	case "withdrawn", "replaced":
		return 2
	default:
		return 0
	}
}

func publishStandInVersion(upstream *url.URL, req *http.Request, path string) error {
	token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	endpoint := upstream.String() + "/v1/regions/us-texas-1" + path
	code, raw, err := call(token, http.MethodPost, endpoint, map[string]string{"status": "available"})
	if err != nil || code != http.StatusCreated {
		return fmt.Errorf("publish the stand-in version: HTTP %d %v: %s", code, err, raw)
	}
	return nil
}

func editUpgradeCatalog[T any](r *http.Response, edit func(*T)) error {
	defer r.Body.Close()
	var row T
	if err := json.NewDecoder(r.Body).Decode(&row); err != nil {
		return err
	}
	edit(&row)
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.Header.Del("Content-Length")
	r.ContentLength = int64(len(raw))
	return nil
}

func (s *standInVersionUpgrade) upgradeExternally(sc *scenario, upstream *url.URL, r *http.Response) error {
	req := r.Request
	if s.changed.Load() || req.Method != http.MethodGet || r.StatusCode != http.StatusOK {
		return nil
	}
	if !strings.HasSuffix(req.URL.Path, "-pool-walkthrough") || !strings.HasSuffix(req.UserAgent(), "-real-api-check") ||
		!strings.Contains(readText(filepath.Join(sc.runDir(), "results.txt")), "real/"+nodeLocalStep) {
		return nil
	}
	if !s.changed.CompareAndSwap(false, true) {
		return nil
	}
	raw, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		return err
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	endpoint := upstream.String() + req.URL.Path
	code, response, err := call(token, http.MethodPost, endpoint+"/upgrade", nil)
	if err != nil || code != http.StatusOK {
		return fmt.Errorf("external stand-in upgrade: HTTP %d %v: %s", code, err, response)
	}
	var before struct{ NextAvailableClusterTypeVersion string }
	if err := json.Unmarshal(raw, &before); err != nil {
		return err
	}
	return waitForExternalUpgrade(sc, token, endpoint, before.NextAvailableClusterTypeVersion)
}

func waitForExternalUpgrade(sc *scenario, token, endpoint, target string) error {
	if !testwait.Within(sc.t.Context(), 5*time.Second, 20*time.Millisecond, func(context.Context) bool {
		code, raw, err := call(token, http.MethodGet, endpoint, nil)
		var row struct{ State, ClusterType string }
		return err == nil && code == http.StatusOK && json.Unmarshal(raw, &row) == nil && row.State == "active" && row.ClusterType == target
	}) {
		return errors.New("the external upgrade never settled")
	}
	return nil
}

func (s *standInVersionUpgrade) intercept(w http.ResponseWriter, r *http.Request, outcome string) bool {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(path, "-pool-walkthrough/upgrade"):
		s.upgrades.Add(1)
		if outcome == "refused" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = fmt.Fprint(w, `{"error":{"code":422,"message":"stand-in refused the cluster upgrade"}}`)
			return true
		}
	case r.Method == http.MethodDelete && strings.HasSuffix(path, "-pool-walkthrough"):
		s.deletes.Add(1)
		if s.sweep != nil && s.sweep.settling() {
			s.earlyDeletes.Add(1)
		}
	case r.Method != http.MethodGet && s.upgrades.Load() > 0 && strings.Contains(path, "-pool-walkthrough"):
		s.otherWrites.Add(1)
	case r.Method == http.MethodGet:
		if held := s.held.Load(); held != nil && held.path == path {
			s.heldReads.Add(1)
			return s.sweep.read(w, held.body)
		}
	}
	return false
}

func (s *standInSweepBudget) settling() bool {
	start := s.start.Load()
	return start == nil || time.Since(*start) < standInSettlesAfter
}

func (s *standInSweepBudget) read(w http.ResponseWriter, raw []byte) bool {
	switch {
	case s.start.Load() != nil && s.showedActive.CompareAndSwap(false, true):
		raw = bytes.Replace(raw, []byte(`"updating"`), []byte(`"active"`), 1)
	case s.settling():
	case s.accepted.Load() != nil && time.Since(*s.accepted.Load()) < standInDeletesAfter:
		raw = bytes.Replace(raw, []byte(`"updating"`), []byte(`"deleting"`), 1)
	default:
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprint(w, string(raw))
	return true
}

func (s *standInVersionUpgrade) watchStoppedUpgrade(r *http.Response) error {
	if held := s.held.Load(); held != nil && r.Request.Method == http.MethodDelete && r.Request.URL.Path == held.path && r.StatusCode/100 == 2 {
		now := time.Now()
		s.sweep.accepted.CompareAndSwap(nil, &now)
	}
	if r.Request.Method != http.MethodPost || !strings.HasSuffix(r.Request.URL.Path, "-pool-walkthrough/upgrade") || r.StatusCode != http.StatusOK {
		return nil
	}
	raw, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		return err
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	s.held.Store(&heldVersionUpgrade{strings.TrimSuffix(r.Request.URL.Path, "/upgrade"), raw})
	return nil
}

func sweepStoppedUpgrade(t *testing.T, sc *scenario, wire *standInVersionUpgrade) {
	t.Helper()
	sc.waitFor(sc.out, "real/look started")
	sc.waitFor(sc.out, "real/"+HardwareVersionUpgradeStep+"-apply started")
	if !testwait.Within(t.Context(), 30*time.Second, 20*time.Millisecond, func(context.Context) bool {
		return wire.held.Load() != nil
	}) {
		t.Fatalf("the runner never sent an upgrade:\n%s", sc.output())
	}
	// A hard stop leaves the new pin and the existing UID in the sweep list.
	children := below(sc.cmd.Process.Pid)
	if err := sc.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	for _, pid := range children {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Error(err)
		}
	}
	if code := sc.wait(); code == 0 {
		t.Fatal("an interrupted upgrade passed")
	}
	if _, err := os.Stat(sc.record); !os.IsNotExist(err) {
		t.Fatalf("an interrupted upgrade wrote a hardware record: %v", err)
	}
	runUpgradeSweep(t, sc, wire)
}

func runUpgradeSweep(t *testing.T, sc *scenario, wire *standInVersionUpgrade) {
	t.Helper()
	log := filepath.Join(sc.dir, "sweep.log")
	out, err := os.Create(log)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := exec.CommandContext(ctx, "make", "sweep", "SWEEP_REGION=us-texas-1", "SWEEP_CONFIRM="+sc.host, "SWEEP_TIMEOUT=5m")
	cmd.Dir, cmd.Env = sc.repo, sc.cmd.Env
	cmd.Env = append(cmd.Env, envVar("OPERATION_TIMEOUT")+"="+standInSweepTimeout.String())
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	sc.hasSweepWait(log, wire)
	now := time.Now()
	wire.sweep.start.Store(&now)
	if err := <-done; err != nil {
		t.Fatalf("the resumed sweep failed: %v\n%s", err, readText(log))
	}
	if wire.earlyDeletes.Load() != 0 {
		t.Fatal("the sweep sent a DELETE while the cluster was still upgrading")
	}
	if !wire.sweep.showedActive.Load() || wire.sweep.accepted.Load() == nil {
		t.Fatal("the stand-in missed the transient settled read or the accepted DELETE")
	}
}

func (sc *scenario) hasSweepWait(log string, wire *standInVersionUpgrade) {
	sc.t.Helper()
	said := regexp.MustCompile("sweep: cluster .* may still be creating or updating")
	if !testwait.Within(sc.t.Context(), time.Minute, 100*time.Millisecond, func(context.Context) bool {
		return said.MatchString(readText(log)) && wire.heldReads.Load() > 0
	}) {
		sc.t.Fatalf("the sweep didn't wait for the upgrading cluster:\n%s", readText(log))
	}
}
