package realapi

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// The workload credentials can get the bound volume by name. The runner
// deletes the claim first, which also reclaims volumes on older provisioners.
func TestStorageReclaimsByDeletingTheClaimFirst(t *testing.T) {
	for _, tc := range []struct {
		name, policy, metadata, after, problem, calls string
	}{
		{"older provisioner", "Delete", "", `persistentvolumes "pv-probe" not found`, "", "claim\ncluster\n"},
		{"gateway 404", "Delete", "", "the server could not find the requested resource", "read persistent volume", "claim\ncluster\n"},
		{"retained volume", "Retain", "", "", "reclaim policy", "cluster\n"},
		{"already deleting", "Delete", `,"deletionTimestamp":"2026-07-13T10:00:00Z"`, "", "already being deleted", "cluster\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := storageReclaimFixture(t, true)
			kubectlScript(t, fmt.Sprintf(`
case "$4" in
  --raw=/api/v1/persistentvolumes/pv-probe) ;;
  *) echo 'Error from server (Forbidden): cannot list persistentvolumes' >&2; exit 1 ;;
esac
test ! -f "$STORAGE_RECLAIM_FIXTURE/calls" || ! grep -q cluster "$STORAGE_RECLAIM_FIXTURE/calls" || exit 1
if [ -f "$STORAGE_RECLAIM_FIXTURE/calls" ]; then
  echo 'Error from server (NotFound): %s' >&2
  exit 1
fi
printf '%%s' '{"kind":"PersistentVolume","metadata":{"name":"pv-probe","uid":"pv-uid"%s},"spec":{"persistentVolumeReclaimPolicy":%q,"csi":{"volumeHandle":"disk-123"},"claimRef":{"name":"probe","namespace":"default"}}}'
`, tc.after, tc.metadata, tc.policy))
			destroyed, err := s.destroyStorage(t.Context(), "fixture")
			if !destroyed || (tc.problem == "" && err != nil) || (tc.problem != "" && (err == nil || !strings.Contains(err.Error(), tc.problem))) {
				t.Errorf("destroyed = %t, error = %v, want completed cleanup and error containing %q", destroyed, err, tc.problem)
			}
			if got := readText(filepath.Join(s.dir, "calls")); got != tc.calls {
				t.Errorf("destroy trace = %q, want %q", got, tc.calls)
			}
		})
	}
}
