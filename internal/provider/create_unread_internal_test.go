package provider

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// A create reads its name first. If the platform refuses that read, the role
// that matters is the one the create needs, not the one for reading.
func TestAForbiddenReadBeforeACreateNamesTheRoleOfTheCreate(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Project, ownership.NoRow, ownership.Unreadable, ownership.UIDProof)
	done := w.run()
	said := strings.Join(done.applyErrs, "\n")
	for _, want := range []string{
		"Could not check whether the project already exists",
		"Creating a project needs organizations-member or organizations-admin",
	} {
		if !strings.Contains(said, want) {
			t.Errorf("the apply doesn't say %q: %q", want, done.applyErrs)
		}
	}
	if strings.Contains(said, "Reading a project through its organization needs") {
		t.Errorf("the apply also asks for the role of a read: %q", done.applyErrs)
	}
	if w.sent() != "" {
		t.Errorf("the apply sent %q", w.sent())
	}
}

// Whatever the platform's refusal needs, the user also has to read what comes
// after it, once and for every kind that looks for its object before a create.
func TestAForbiddenReadBeforeACreateSaysHowToGoOn(t *testing.T) {
	t.Parallel()
	for _, kind := range ownership.Kinds() {
		if !kind.Creates || kind.Name == ownership.Webhook {
			continue
		}
		proof := ownership.UIDProof
		if kind.Tagged {
			proof = ownership.TokenProof
		}
		t.Run(kind.Name, func(t *testing.T) {
			t.Parallel()
			w := start(t, kind.Name, ownership.NoRow, ownership.Ready, proof)
			w.p.failing = func(path string) int {
				if path == w.path() {
					return http.StatusForbidden
				}
				return 0
			}
			done := w.run()
			said := strings.Join(done.applyErrs, "\n")
			if n := strings.Count(said, unreadCreateAdvice); n != 1 {
				t.Errorf("the apply says %d times how to go on, want once: %q %q", n, done.planErrs, done.applyErrs)
			}
			lacks := []string{"compute role", "read permission", "needs organizations-member or organizations-admin"}
			if !slices.ContainsFunc(lacks, func(what string) bool { return strings.Contains(said, what) }) {
				t.Errorf("the apply doesn't say what the credential lacks: %q", done.applyErrs)
			}
			if w.sent() != "" || done.row != nil {
				t.Errorf("the apply sent %q and left a row = %t", w.sent(), done.row != nil)
			}
		})
	}
}

// Without an access token, the first read of a create fails before anything
// else does. The user has to read what's wrong with the credential.
func TestACreateWithoutAnAccessTokenSaysWhatToCheck(t *testing.T) {
	t.Parallel()
	for _, kind := range ownership.Kinds() {
		if !kind.Creates || kind.Name == ownership.Webhook {
			continue
		}
		proof := ownership.UIDProof
		if kind.Tagged {
			proof = ownership.TokenProof
		}
		t.Run(kind.Name, func(t *testing.T) {
			t.Parallel()
			w := start(t, kind.Name, ownership.NoRow, ownership.Absent, proof)
			with := w.core()
			with.start = func() *protocolRun {
				refused := w.provider()
				id, _ := w.p.api.ServiceAccount()
				refused.lookupEnv = envMap(map[string]string{EnvVar(envClientID): id, EnvVar(envClientSecret): "not-the-secret-of-this-account"})
				run := newProtocolRunWithProvider(t, w.p.url, w.kind.suffix, nil, nil, refused)
				run.config = tfValue(t, "", run.obj, w.config)
				return run
			}
			done := with.apply(t.Context(), nil)
			said := strings.Join(done.applyErrs, "\n")
			for _, want := range []string{
				"Could not check whether the " + kind.Name + " already exists" + refusedCredentialCause,
				"The token endpoint doesn't accept the credential in " + EnvVar(envClientID),
			} {
				if !strings.Contains(said, want) {
					t.Errorf("the apply doesn't say %q: %q %q", want, done.planErrs, done.applyErrs)
				}
			}
		})
	}
}
