package realapi

import (
	"strings"
	"testing"
)

func TestLiveSkips(t *testing.T) {
	const complete = "live run\n\nPASS  build\nPASS  apply\nPASS  replan\nPASS  scale   1 to 2\nPASS  upgrade\nPASS  head-ref\nPASS  import\nPASS  destroy\n"
	scale := strings.Replace(complete, "PASS  scale   1 to 2", "SKIP  scale   platform requires a node reservation", 1)
	limited := strings.Replace(scale, "PASS  upgrade\nPASS  head-ref", "SKIP  upgrade", 1)
	for _, tt := range []struct{ name, log, want string }{
		{"complete", complete, ""},
		{"reservation", scale, "scale"},
		{"keep", strings.Replace(limited, "PASS  destroy", "SKIP  destroy", 1), "scale,upgrade,head-ref,destroy"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := liveSkips(tt.log)
			if err != nil || strings.Join(got, ",") != tt.want {
				t.Fatalf("skipped %v, error %v, want %q", got, err, tt.want)
			}
		})
	}
	for name, log := range map[string]string{
		"missing":       "",
		"truncated":     strings.TrimSuffix(complete, "\n"),
		"missing head":  strings.Replace(complete, "PASS  head-ref\n", "", 1),
		"missing scale": strings.Replace(complete, "PASS  scale   1 to 2\n", "", 1),
		"duplicate":     complete + "PASS  destroy\n",
		"failed":        strings.Replace(complete, "PASS", "FAIL", 1),
		"unknown":       strings.Replace(complete, "PASS", "OK", 1),
		"required":      strings.Replace(complete, "PASS", "SKIP", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := liveSkips(log); err == nil {
				t.Fatal("accepted incomplete results")
			}
		})
	}
}

func TestLiveSummary(t *testing.T) {
	const complete = "live run\n\nPASS  build\nPASS  apply\nPASS  replan\nPASS  scale\nPASS  upgrade\nPASS  head-ref\nPASS  import\nPASS  destroy\n"
	upgrade := strings.Replace(complete, "PASS  upgrade\nPASS  head-ref", "SKIP  upgrade", 1)
	keep := strings.Replace(complete, "PASS  destroy", "SKIP  destroy", 1)
	partial := strings.Replace(complete, "PASS  scale", "SKIP  scale  platform requires a node reservation", 1)
	for _, tt := range []struct {
		name      string
		mode      liveMode
		journal   string
		wantError bool
		last      string
	}{
		{"verified", releaseRun, complete, false, "PASS against localhost. All live steps passed."},
		{"incomplete release", releaseRun, partial, true, "Incomplete run against localhost. Skipped scale."},
		{"standalone skip", standaloneRun, partial, false, "Incomplete run against localhost. Skipped scale."},
		{"no upgrade", standaloneRun, upgrade, false, "Skipped upgrade, head-ref."},
		{"required upgrade", releaseRun, upgrade, true, "Skipped upgrade, head-ref."},
		{"kept", standaloneRun, keep, false, "Skipped destroy."},
		{"required destroy", releaseRun, keep, true, "Skipped destroy."},
		{"missing", releaseRun, "", true, "Results"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			err := tt.mode.report(newOutput(&out, &out), "localhost", tt.journal)
			if (err != nil) != tt.wantError || !strings.HasSuffix(strings.TrimSpace(out.String()), tt.last) {
				t.Fatalf("summary %q, error %v", out.String(), err)
			}
		})
	}
}
