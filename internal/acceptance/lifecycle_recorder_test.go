package acceptance

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLifecycleTraceFoldsDeadlineBetweenClusterAndEvents(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"taint-timeout", "delayed-create-failure", "stopped-destroy"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			data, err := os.ReadFile(filepath.Join("testdata", "lifecycle", name+".golden"))
			if err != nil {
				t.Fatal(err)
			}
			for step := range strings.SplitSeq(string(data), "\n== terraform ") {
				if !strings.Contains(step, "timed out waiting for the operation to settle") {
					continue
				}
				_, requests, _ := strings.Cut(step, "\nrequests:\n")
				requests, _, _ = strings.Cut(requests, "\noutput:\n")
				lines := strings.Split(strings.TrimPrefix(requests, "  "), "\n  ")
				for i, line := range lines {
					if line != "(repeated)" || i < 2 || !strings.Contains(lines[i-1], "/runtime/events?after=") {
						continue
					}
					want := lines[i-2:]
					cluster, events := want[0], want[1]
					raw := append([]string{cluster, events, cluster, events, cluster}, want[3:]...)
					got := foldRepeats(raw, true)
					if d := lineDiff(strings.Join(want, "\n"), strings.Join(got, "\n")); d != "" {
						t.Errorf("deadline fired during the event read (- golden, + replay):\n%s", d)
					}
					return
				}
			}
			t.Fatal("golden has no timeout after repeated cluster and event reads")
		})
	}
}

func TestLifecycleTracePreservesDifferentRequests(t *testing.T) {
	t.Parallel()
	const (
		cluster = "GET /v1/regions/test/projects/demo/compute/clusters/one -> 200"
		events  = "GET /v1/regions/test/projects/demo/compute/clusters/one/runtime/events?after=one%3A5&limit=500 -> 200"
	)
	for _, tc := range []struct {
		name     string
		timedOut bool
		tail     []string
	}{
		{"no timeout", false, []string{cluster}},
		{"cluster error", true, []string{strings.Replace(cluster, "200", "404", 1)}},
		{"event error", true, []string{cluster, strings.Replace(events, "200", "503", 1)}},
		{"new event cursor", true, []string{cluster, strings.Replace(events, "one%3A5", "one%3A6", 1)}},
		{"write after the poll", true, []string{cluster, strings.Replace(cluster, "GET", "DELETE", 1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := append([]string{cluster, events, cluster, events}, tc.tail...)
			want := append([]string{cluster, events, "(repeated)"}, tc.tail...)
			if got := foldRepeats(raw, tc.timedOut); !slices.Equal(got, want) {
				t.Errorf("folded requests = %q, want %q", got, want)
			}
		})
	}
}

func TestLifecycleTimeoutRequiresATerraformDiagnostic(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		event, detail string
		want          bool
	}{
		{"diagnostic", "timed out waiting for the operation to settle: waited 1s for the cluster", true},
		{"diagnostic", "The create timeout expired with the cluster `creating`.", true},
		{"diagnostic", "The wait ended shortly before `timeouts.create` with the cluster `creating`.", true},
		{"diagnostic", "interrupted while waiting for the operation to settle", false},
		{"log", "The create timeout expired with the cluster `creating`.", false},
	} {
		line, err := json.Marshal(map[string]any{
			"type":       tc.event,
			"diagnostic": map[string]string{"detail": tc.detail},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := lifecycleTimedOut(string(line)); got != tc.want {
			t.Errorf("lifecycleTimedOut(%s) = %t, want %t", line, got, tc.want)
		}
	}
}

func TestLifecycleTraceIgnoresSharedTerraformPaths(t *testing.T) {
	t.Setenv("TF_DATA_DIR", "/shared/data")
	t.Setenv("TF_PLUGIN_CACHE_DIR", "/shared/plugins")
	t.Setenv("TF_CLI_CONFIG_FILE", "/shared/terraformrc")
	dir := t.TempDir()
	rc := filepath.Join(dir, "terraformrc")
	tr := &lifecycleTrace{c: &cliRun{t: t, terraform: "terraform", dir: dir, rc: rc}}
	cmd := tr.command("apply")
	if cmd.Dir != dir || getenv(cmd.Env, "TF_CLI_CONFIG_FILE") != rc {
		t.Fatalf("Terraform didn't use the scenario's working directory and CLI config")
	}
	for _, kv := range cmd.Env {
		key, _, _ := strings.Cut(kv, "=")
		if key == "TF_DATA_DIR" || key == "TF_PLUGIN_CACHE_DIR" {
			t.Errorf("Terraform inherited %s", key)
		}
	}
}

func TestLifecycleTraceSortsAddressedDiagnosticsWithinARun(t *testing.T) {
	t.Parallel()
	diag := func(severity, address, summary string) string {
		line, err := json.Marshal(map[string]any{
			"type":       "diagnostic",
			"diagnostic": map[string]string{"severity": severity, "address": address, "summary": summary, "detail": "d"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(line)
	}
	const (
		first  = "11111111-1111-1111-1111-111111111111"
		second = "22222222-2222-2222-2222-222222222222"
	)
	stream := []string{
		// Severity and arrival both disagree with address order, and the
		// placeholder numbers must follow the written order.
		diag("error", "data.b", "b "+first), diag("warning", "data.a", "z arrives first "+second),
		diag("error", "data.b", "b second"), diag("warning", "data.a", "m arrives second"),
		`{"type":"planned_change","change":{"resource":{"addr":"k0rdent_x.p"},"action":"create"}}`,
		diag("warning", "data.d", "after the change"), diag("warning", "data.c", "after the change"),
		"plain text",
		diag("warning", "data.f", "after the text"), diag("warning", "data.e", "after the text"),
	}
	want := []string{
		"warning [data.a] z arrives first <uid-1>", "warning [data.a] m arrives second",
		"error [data.b] b <uid-2>", "error [data.b] b second",
		"planned_change k0rdent_x.p create",
		"warning [data.c] after the change", "warning [data.d] after the change",
		"text: plain text",
		"warning [data.e] after the text", "warning [data.f] after the text",
	}
	// A long run, so a sort that isn't stable shows in the order within one address.
	for i := range 20 {
		stream = append(stream, diag("warning", []string{"data.q", "data.p"}[i%2], fmt.Sprintf("long %02d", i)))
	}
	for i := 1; i < 20; i += 2 {
		want = append(want, fmt.Sprintf("warning [data.p] long %02d", i))
	}
	for i := 0; i < 20; i += 2 {
		want = append(want, fmt.Sprintf("warning [data.q] long %02d", i))
	}
	stream = append(stream,
		`{"type":"change_summary","@message":"Plan: 0 to add, 0 to change, 0 to destroy."}`,
		diag("warning", "data.z", "after the summary"), diag("error", "", "execution halted"), diag("warning", "data.y", "after the halt"),
	)
	want = append(want,
		"Plan: 0 to add, 0 to change, 0 to destroy.",
		"warning [data.z] after the summary", "error [] execution halted", "warning [data.y] after the halt",
	)
	tr := &lifecycleTrace{t: t, names: map[string]string{}, count: map[string]int{}}
	tr.writeJSONOutput(strings.Join(stream, "\n"))
	var got []string
	for line := range strings.SplitSeq(tr.out.String(), "\n") {
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "    |") {
			got = append(got, strings.TrimSpace(line))
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("written order:\n%s", lineDiff(strings.Join(want, "\n"), strings.Join(got, "\n")))
	}
}

func TestLifecycleTraceFoldsConsecutiveExecutionHalts(t *testing.T) {
	t.Parallel()
	const (
		halt          = `{"type":"diagnostic","diagnostic":{"severity":"error","summary":"execution halted"}}`
		addressed     = `{"type":"diagnostic","diagnostic":{"severity":"error","summary":"execution halted","address":"data.a"}}`
		other         = `{"type":"diagnostic","diagnostic":{"severity":"error","summary":"execution halted","detail":"with details"}}`
		haltLine      = "  error [] execution halted\n    | \n"
		addressedLine = "  error [data.a] execution halted\n    | \n"
		otherLine     = "  error [] execution halted\n    | with details\n"
	)
	for _, tc := range []struct {
		name   string
		stream []string
		want   string
	}{
		{"one halt", []string{halt}, haltLine},
		{"two halts", []string{halt, halt}, haltLine},
		{"three halts", []string{halt, halt, halt}, haltLine},
		{"plain text between halts", []string{halt, "plain text", halt}, haltLine + "  text: plain text\n" + haltLine},
		{"ignored event between halts", []string{halt, `{"type":"log"}`, halt}, haltLine + haltLine},
		{"addressed halts", []string{halt, addressed, addressed, halt}, haltLine + addressedLine + addressedLine + haltLine},
		{"halts with detail", []string{halt, other, other, halt}, haltLine + otherLine + otherLine + haltLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := &lifecycleTrace{t: t, names: map[string]string{}, count: map[string]int{}}
			tr.writeJSONOutput(strings.Join(tc.stream, "\n"))
			if diff := lineDiff("output:\n"+tc.want, tr.out.String()); diff != "" {
				t.Errorf("written output (- want, + got):\n%s", diff)
			}
		})
	}
}
