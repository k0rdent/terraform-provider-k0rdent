package createrun

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

// The audit's probe: a self-owned 0755 ancestor whose access control list
// lets everyone add and delete entries. Only the mode bits were checked, so
// it was accepted.
func TestOpenRefusesAnAncestorWhoseACLLetsOthersReplaceEntries(t *testing.T) {
	for name, entry := range map[string]string{
		"different user":      "user:nobody allow delete_child",
		"delete_child":        "group:everyone allow delete_child",
		"add entries":         "group:everyone allow add_file,add_subdirectory",
		"inherited onto made": "group:everyone allow add_file,directory_inherit,only_inherit",
	} {
		t.Run(name, func(t *testing.T) {
			shared := physicalTempDir(t)
			mustDo(t, os.Chmod(shared, 0o755))
			if out, err := exec.CommandContext(t.Context(), "/bin/chmod", "+a", entry, shared).CombinedOutput(); err != nil {
				t.Fatalf("set the fixture access control list: %v: %s", err, out)
			}
			t.Setenv("TF_DATA_DIR", filepath.Join(shared, "data"))

			_, err := openCreateRunParent()
			if !errors.Is(err, errSharedCreatePath) || !strings.Contains(err.Error(), "access control list") {
				t.Fatalf("openCreateRunParent() = %v, want the access control list refused", err)
			}
		})
	}
}

func TestOpenAcceptsADenyOnlyACL(t *testing.T) {
	data := physicalTempDir(t)
	if out, err := exec.CommandContext(t.Context(), "/bin/chmod", "+a", "group:everyone deny delete", data).CombinedOutput(); err != nil {
		t.Fatalf("set the fixture access control list: %v: %s", err, out)
	}
	t.Cleanup(func() {
		// The deny entry would stop TempDir's cleanup removing data.
		if out, err := exec.CommandContext(context.Background(), "/bin/chmod", "-N", data).CombinedOutput(); err != nil {
			t.Errorf("remove the access control list: %v: %s", err, out)
		}
	})
	t.Setenv("TF_DATA_DIR", data)
	if _, err := openCreateRunParent(); err != nil {
		t.Fatalf("openCreateRunParent() = %v, want a deny entry accepted like the one on a home directory", err)
	}
}

func TestOpenAcceptsOwnerAllowACL(t *testing.T) {
	owner, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	for name, rights := range map[string]string{
		"owner-allow":        "add_file,delete_child",
		"owner-inherit-only": "add_file,directory_inherit,only_inherit",
	} {
		t.Run(name, func(t *testing.T) {
			data := physicalTempDir(t)
			entry := "user:" + owner.Username + " allow " + rights
			if out, err := exec.CommandContext(t.Context(), "/bin/chmod", "+a", entry, data).CombinedOutput(); err != nil {
				t.Fatalf("set the fixture access control list: %v: %s", err, out)
			}
			t.Setenv("TF_DATA_DIR", filepath.Join(data, "reservations"))
			if _, err := openCreateRunParent(); err != nil {
				t.Fatalf("openCreateRunParent() = %v, want the owner's allow entry accepted", err)
			}
		})
	}
}
