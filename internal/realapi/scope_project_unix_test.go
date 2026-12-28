//go:build unix

package realapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestScopeProjectDestroysAfterFailureAndCancellation(t *testing.T) {
	t.Parallel()
	failed := errors.New("scope test failed")
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"passed", nil},
		{"failed", failed},
		{"interrupted", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			project, runner := scopeProjectTestFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			const id = "acc-run-token-scope"
			err := project.runScopeProject(ctx, runner, id, func(got string) error {
				if got != id {
					t.Errorf("scope test got project %q, want %q", got, id)
				}
				if _, err := os.Stat(filepath.Join(runner.dir, "project")); err != nil {
					t.Errorf("project is missing during scope test: %v", err)
				}
				if tc.err == context.Canceled {
					cancel()
					return ctx.Err()
				}
				return tc.err
			})
			if !errors.Is(err, tc.err) {
				t.Errorf("scope run returned %v, want %v", err, tc.err)
			}
			if _, err := os.Stat(filepath.Join(runner.dir, "project")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("temporary project still exists after %s: stat error %v", tc.name, err)
			}
		})
	}
}

func recordScopeProject(t *testing.T, project *ScopeProject, uid string) {
	t.Helper()
	path := newSweepTestList(t, sweepTestEndpoint)
	project.environment = map[string]string{HardwareSweepNames: path, HardwareSweepRun: sweepTestRun, "K0RDENT_ENDPOINT": sweepTestEndpoint}
	if uid != "" {
		o := SweepObject{Kind: "project", Parent: project.org, ID: "acc-run-token-scope", UID: uid}
		if err := RecordSweepUID(sweepTestList(path, sweepTestEndpoint), o); err != nil {
			t.Fatal(err)
		}
	}
}

func TestScopeProjectNeedsRecordedUID(t *testing.T) {
	t.Parallel()
	for _, uid := range []string{"", "00000000-0000-4000-8000-0000000000cd"} {
		project, runner := scopeProjectTestFixture(t)
		recordScopeProject(t, project, uid)
		runner.env = append(runner.env, "LOSE_STATE=1")
		err := project.runScopeProject(t.Context(), runner, "acc-run-token-scope", func(string) error {
			t.Fatal("the scope case ran after a failed apply")
			return nil
		})
		calls, readErr := os.ReadFile(filepath.Join(runner.dir, "calls"))
		if err == nil || !strings.Contains(err.Error(), "refusing to clean up project acc-run-token-scope") || readErr != nil || string(calls) != "apply\n" {
			t.Errorf("with recorded UID %q got %v and calls %q (%v), want refusal before import", uid, err, calls, readErr)
		}
	}
}

func TestScopeProjectRecoversApplyWithoutState(t *testing.T) {
	t.Parallel()
	project, runner := scopeProjectTestFixture(t)
	recordScopeProject(t, project, sweepTestUID)
	runner.env = append(runner.env, "LOSE_STATE=1")
	err := project.runScopeProject(t.Context(), runner, "acc-run-token-scope", func(string) error {
		t.Error("the scope case ran after Terraform apply failed")
		return nil
	})
	if err == nil {
		t.Error("scope run hid the failed apply")
	}
	if _, err := os.Stat(filepath.Join(runner.dir, "imported")); err != nil {
		t.Errorf("cleanup did not recover the project into Terraform state: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runner.dir, "project")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("temporary project still exists after apply failed: stat error %v", err)
	}
}

func TestScopeProjectRefusesPreexistingProjectBeforeTerraform(t *testing.T) {
	t.Parallel()
	project, runner := scopeProjectTestFixture(t)
	if err := os.WriteFile(filepath.Join(runner.dir, "project"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := project.runScopeProject(t.Context(), runner, "acc-run-token-scope", func(string) error {
		t.Error("the scope case ran against a preexisting project")
		return nil
	})
	calls, readErr := os.ReadFile(filepath.Join(runner.dir, "calls"))
	if !errors.Is(readErr, os.ErrNotExist) {
		t.Errorf("Terraform ran against a preexisting project: %s (%v)", calls, readErr)
	}
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("want preexisting project refusal, got %v", err)
	}
}

func TestScopeProjectRefusesToImportForeignProject(t *testing.T) {
	t.Parallel()
	project, runner := scopeProjectFixture(t, "another project's description", 0)
	runner.env = append(runner.env, "LOSE_STATE=1")
	err := project.runScopeProject(t.Context(), runner, "acc-run-token-scope", func(string) error {
		t.Error("the scope case ran after Terraform apply failed")
		return nil
	})
	calls, readErr := os.ReadFile(filepath.Join(runner.dir, "calls"))
	if readErr != nil || string(calls) != "apply\n" {
		t.Errorf("want only Terraform apply, got %q (%v)", calls, readErr)
	}
	if err == nil || !strings.Contains(err.Error(), "without its run description") {
		t.Errorf("want lost-state ownership refusal, got %v", err)
	}
}

func TestScopeProjectRefusesUnexpectedTerraformStateAddresses(t *testing.T) {
	t.Parallel()
	const address = "k0rdent_project.unexpected"
	for _, tc := range []struct {
		name      string
		addresses []string
	}{
		{"unexpected only", []string{address}},
		{"scope and unexpected", []string{scopeProjectAddress, address}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project, runner := scopeProjectTestFixture(t)
			runner.env = append(runner.env, "STATE_ADDRESSES="+strings.Join(tc.addresses, "\n"))
			err := project.runScopeProject(t.Context(), runner, "acc-run-token-scope", func(string) error { return nil })
			want := "unexpected Terraform state addresses: " + strings.Join(tc.addresses, ", ")
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("want %q, got %v", want, err)
			}
			calls, readErr := os.ReadFile(filepath.Join(runner.dir, "calls"))
			if readErr != nil || string(calls) != "apply\nstate\n" {
				t.Errorf("want only Terraform apply and state list, got %q (%v)", calls, readErr)
			}
			if _, err := os.Stat(filepath.Join(runner.dir, "terraform.tfstate")); err != nil {
				t.Errorf("Terraform state was not retained for recovery: %v", err)
			}
		})
	}
}

func TestScopeProjectDestroysFromStateDespiteTransientRead(t *testing.T) {
	t.Parallel()
	project, runner := scopeProjectFixture(t, "acc-run-token-scope", 2)
	err := project.runScopeProject(t.Context(), runner, "acc-run-token-scope", func(string) error { return nil })
	calls, readErr := os.ReadFile(filepath.Join(runner.dir, "calls"))
	if err != nil || readErr != nil || string(calls) != "apply\nstate\ndestroy\n" {
		t.Fatalf("want state-based destroy and retried absence read, got err=%v, calls=%q (%v)", err, calls, readErr)
	}
}

func TestScopeProjectRetriesReadBeforeLostStateImport(t *testing.T) {
	t.Parallel()
	project, runner := scopeProjectFixture(t, "acc-run-token-scope", 2)
	recordScopeProject(t, project, sweepTestUID)
	runner.env = append(runner.env, "LOSE_STATE=1")
	err := project.runScopeProject(t.Context(), runner, "acc-run-token-scope", func(string) error {
		t.Error("the scope case ran after Terraform apply failed")
		return nil
	})
	calls, readErr := os.ReadFile(filepath.Join(runner.dir, "calls"))
	if err == nil || readErr != nil || string(calls) != "apply\nimport\ndestroy\n" {
		t.Fatalf("want retry, import and destroy after failed apply, got err=%v, calls=%q (%v)", err, calls, readErr)
	}
}

func TestScopeProjectReportsProjectRemainingAfterDestroy(t *testing.T) {
	t.Parallel()
	project, runner := scopeProjectTestFixture(t)
	runner.env = append(runner.env, "KEEP_PROJECT=1")
	err := project.runScopeProject(t.Context(), runner, "acc-run-token-scope", func(string) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "remains after Terraform destroy") {
		t.Errorf("want failure for a project that survived destroy, got %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), runner.results) {
		t.Errorf("want cleanup error to name recovery note %s, got %v", runner.results, err)
	}
}

func scopeProjectTestFixture(t *testing.T) (*ScopeProject, *tfRun) {
	t.Helper()
	return scopeProjectFixture(t, "acc-run-token-scope", 0)
}

type scopeProjectTransport struct{ http.Handler }

func (s scopeProjectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	return w.Result(), nil
}

func scopeProjectFixture(t *testing.T, description string, unavailableRead int32) (*ScopeProject, *tfRun) {
	t.Helper()
	dir := t.TempDir()
	script, err := filepath.Abs(filepath.Join("testdata", "scope-project-terraform.sh"))
	if err != nil {
		t.Fatal(err)
	}
	cli, err := execpath.PinTerraformCLI(script)
	if err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/regions/global/organizations/test-org/projects/acc-run-token-scope" {
			t.Errorf("unexpected project path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if reads.Add(1) == unavailableRead {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		_, statErr := os.Stat(filepath.Join(dir, "project"))
		if errors.Is(statErr, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		if statErr != nil {
			http.Error(w, "can't read test inventory", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"acc-run-token-scope","description":%q,"uid":%q}`, description, sweepTestUID)
	})
	api, err := k0rdent.New(sweepTestEndpoint, k0rdent.WithTransport(scopeProjectTransport{handler}))
	if err != nil {
		t.Fatal(err)
	}
	return &ScopeProject{api: api, org: "test-org"}, &tfRun{o: newOutput(io.Discard, io.Discard), bin: cli, dir: dir, results: filepath.Join(dir, "summary")}
}
