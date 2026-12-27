//go:build unix && !aix && !solaris

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlainKindAPICheckUsesReservations(t *testing.T) {
	repo := t.TempDir()
	t.Chdir(repo)
	version := filepath.Join(repo, "ci", "real-api")
	if err := os.MkdirAll(version, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(version, "api-version"), []byte("v1.3.1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const goScript = `#!/bin/sh
[ "${K0RDENT_API_VERSION:-}" = v1.3.1 ] || exit 3
if [ "$#" -ne 5 ] || [ "$1 $2 $3" != "test -c -o" ] || [ "$5" != "./internal/tools/release" ]; then
    exit 2
fi
/bin/cat > "$4" <<'FIXTURE'
#!/bin/sh
while [ "$#" -gt 0 ] && [ "$1" != "--" ]; do shift; done
[ "$1" = "--" ] || exit 2
shift
[ "$#" -eq 3 ] && [ "$1" = "walkthrough" ] && [ "$3" = "terraform" ] || exit 2
[ -z "${REAL_API_FAKE_RESERVED_CLUSTER_TYPES:-}" ] || exit 2
printf 'reservation walkthrough selected\n'
FIXTURE
/bin/chmod 700 "$4"
`
	if err := os.WriteFile(filepath.Join(repo, "go"), []byte(goScript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/sh", filepath.Join(repo, "terraform")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", repo+string(os.PathListSeparator)+os.Getenv("PATH"))

	var output bytes.Buffer
	code := run([]string{"kind-api-check"}, env{}, &output, &output)
	if code != 0 || !strings.Contains(output.String(), "reservation walkthrough selected") {
		t.Fatalf("plain kind check exited %d, want the reservation walkthrough:\n%s", code, &output)
	}
}

func TestKindAPICheckPassesAPIVersionToLiveRun(t *testing.T) {
	repo := t.TempDir()
	t.Chdir(repo)
	version := filepath.Join(repo, "ci", "real-api")
	if err := os.MkdirAll(version, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(version, "api-version"), []byte("v1.4.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const goScript = `#!/bin/sh
[ "${K0RDENT_API_VERSION:-}" = v1.4.0 ] || exit 3
[ "$#" -eq 3 ] && [ "$1 $2 $3" = "run ./internal/tools/realapi run" ] || exit 2
printf 'live run received the API version\n'
`
	if err := os.WriteFile(filepath.Join(repo, "go"), []byte(goScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", repo+string(os.PathListSeparator)+os.Getenv("PATH"))

	var output bytes.Buffer
	code := run([]string{"kind-api-check"}, env{"REAL_API_POOL_METADATA_CLUSTER_TYPE": "reserved-test"}, &output, &output)
	if code != 0 || !strings.Contains(output.String(), "live run received the API version") {
		t.Fatalf("kind check exited %d, want the live run with its API version:\n%s", code, &output)
	}
}
