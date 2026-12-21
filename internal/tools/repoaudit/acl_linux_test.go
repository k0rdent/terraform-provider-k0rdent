package main

import (
	"errors"
	"syscall"
	"testing"
)

// grantReuseWriteByACL gives user 65534 a named entry with write on a saved
// reuse entry or a file in it, masked off, which the owner could widen at any
// time.
func grantReuseWriteByACL(t *testing.T, path string) {
	t.Helper()
	grantWriteByACL(t, path)
}

// grantWriteByACL gives user 65534 write through a named entry, and keeps the
// mask without write so the mode bits stay 0750 and only the list says so.
func grantWriteByACL(t *testing.T, dir string) {
	t.Helper()
	acl := posixACLFixture(
		posixACLEntry{posixACLUserObj, 7, 0xffffffff},
		posixACLEntry{posixACLUser, 7, 65534},
		posixACLEntry{posixACLGroupObj, 5, 0xffffffff},
		posixACLEntry{posixACLMask, 5, 0xffffffff},
		posixACLEntry{posixACLOther, 0, 0xffffffff},
	)
	if err := syscall.Setxattr(dir, posixACLAccess, acl, 0); errors.Is(err, syscall.ENOTSUP) {
		t.Skipf("this file system has no POSIX access control lists: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
}
