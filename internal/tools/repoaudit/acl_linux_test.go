package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
)

// grantReuseWriteByACL adds a masked write grant to a saved entry or file.
func grantReuseWriteByACL(t *testing.T, path string) {
	t.Helper()
	grantWriteByACL(t, path)
}

// grantWriteByACL masks write so the mode bits stay 0750. Use a named
// group in a user namespace that maps only this user.
func grantWriteByACL(t *testing.T, path string) {
	t.Helper()
	uid, hasOtherUser := otherMappedUID(t)
	entries := []posixACLEntry{{posixACLUserObj, 7, 0xffffffff}}
	if hasOtherUser {
		entries = append(entries, posixACLEntry{posixACLUser, 7, uid})
	}
	entries = append(entries, posixACLEntry{posixACLGroupObj, 5, 0xffffffff})
	if !hasOtherUser {
		entries = append(entries, posixACLEntry{posixACLGroup, 7, uint32(os.Getgid())})
	}
	entries = append(entries,
		posixACLEntry{posixACLMask, 5, 0xffffffff},
		posixACLEntry{posixACLOther, 0, 0xffffffff},
	)
	if err := syscall.Setxattr(path, posixACLAccess, posixACLFixture(entries...), 0); errors.Is(err, syscall.ENOTSUP) {
		t.Skipf("this file system has no POSIX access control lists: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
}

func otherMappedUID(t *testing.T) (uint32, bool) {
	t.Helper()
	mapping, err := os.ReadFile("/proc/self/uid_map")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(mapping)) {
		var first, outside, size uint32
		if _, err := fmt.Sscan(line, &first, &outside, &size); err != nil {
			t.Fatalf("read the UID map: %v", err)
		}
		if int(first) != os.Getuid() {
			return first, true
		}
		if size > 1 {
			return first + 1, true
		}
	}
	return 0, false
}
