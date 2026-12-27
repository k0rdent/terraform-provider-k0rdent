package main

import (
	"encoding/binary"
	"strings"
	"testing"
)

func TestDarwinACLWritersReadsLsOutput(t *testing.T) {
	const head = "drwx------+ 3 me  staff  96 Dec 10 12:00 /private/var/folders/zz/cache\n"
	for _, tc := range []struct {
		name, entries, want string
	}{
		{"no list", "", ""},
		{"home directory deny", " 0: group:everyone deny delete\n", ""},
		{"your own entry", " 0: user:me allow add_file,add_subdirectory,delete_child\n", ""},
		{"read only for others", " 0: user:bob allow list,search,readattr,readextattr,readsecurity\n", ""},
		{"another user adds files", " 0: user:bob allow add_file,delete_child\n", "lets user:bob (add_file,delete_child) write it"},
		{"a group writes", " 0: group:staff allow write\n", "lets group:staff (write) write it"},
		{"inherited", " 0: user:bob inherited allow append,file_inherit\n", "lets user:bob (append) write it"},
		{"only for children", " 0: user:bob allow add_subdirectory,only_inherit\n", "lets user:bob (add_subdirectory) write it"},
		{"takes over the list", " 0: user:bob allow writesecurity\n", "lets user:bob (writesecurity) write it"},
		{"takes over the owner", " 0: user:bob allow chown\n", "lets user:bob (chown) write it"},
		{"a deny then an allow", " 0: group:everyone deny delete\n 1: user:bob allow add_file\n", "lets user:bob (add_file) write it"},
		{"an unresolved GUID", " 0: FFFFEEEE-DDDD-CCCC-BBBB-AAAA00000064 allow add_file\n", "FFFFEEEE-DDDD-CCCC-BBBB-AAAA00000064 (add_file)"},
		{"a line it can't read", " 0: user:bob maybe add_file\n", "can't read"},
		{"a name with a space", " 0: user:bob smith allow add_file\n", "can't read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := darwinACLWriters(head+tc.entries, "me")
			if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDarwinACLListingWritersLinesUpEachPath(t *testing.T) {
	const (
		a = "-rw-r--r--  1 me  staff  0 Dec 10 12:00 /home/a\n"
		b = "drwxr-xr-x+ 3 me  staff 96 Dec 10 12:00 /home/b\n"
		c = "-rw-r--r--+ 1 me  staff  0 Dec 10 12:00 /home/c\n"
	)
	paths := []string{"/home/a", "/home/b", "/home/c"}
	for _, tc := range []struct {
		name, listing, path, want string
	}{
		{"no one else writes", a + b + " 0: group:everyone deny delete\n" + c + " 0: user:me allow write\n", "", ""},
		{"the second lets bob write", a + b + " 0: user:bob inherited allow add_file\n" + c, "/home/b", "lets user:bob (add_file) write it"},
		{"the last lets staff write", a + b + c + " 0: group:staff allow write\n", "/home/c", "lets group:staff (write) write it"},
		{"a path missing", a + c, "/home/b", "can't match"},
		{"a stray line, as a name holding a newline prints", a + "-rw-r--r--  1 me  staff  0 Dec 10 12:00 /home/b\nx\n" + c, "/home/c", "can't match"},
		{"an extra path", a + b + c + a, "/home/c", "can't match"},
		{"an entry it can't read", a + b + " 0: user:bob maybe add_file\n" + c, "/home/b", "can't read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, got := darwinACLListingWriters(tc.listing, paths, "me")
			if path != tc.path || tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
				t.Fatalf("got %q, %q, want %q, %q", path, got, tc.path, tc.want)
			}
		})
	}
}

type posixACLEntry struct {
	tag, perm uint16
	id        uint32
}

// posixACLFixture encodes entries the way Linux stores them in
// system.posix_acl_access.
func posixACLFixture(entries ...posixACLEntry) []byte {
	acl := binary.LittleEndian.AppendUint32(nil, posixACLVersion)
	for _, e := range entries {
		acl = binary.LittleEndian.AppendUint16(acl, e.tag)
		acl = binary.LittleEndian.AppendUint16(acl, e.perm)
		acl = binary.LittleEndian.AppendUint32(acl, e.id)
	}
	return acl
}

func TestPosixACLProblemReadsTheExtendedAttributes(t *testing.T) {
	type entry = posixACLEntry
	list := posixACLFixture
	const me = 1000
	base := []entry{{posixACLUserObj, 7, 0}, {posixACLGroupObj, 5, 0}, {posixACLMask, 7, 0}, {posixACLOther, 5, 0}}
	with := func(extra ...entry) []byte { return list(append(append([]entry{}, base...), extra...)...) }
	for _, tc := range []struct {
		name             string
		access, defaults []byte
		want             string
	}{
		{"no lists", nil, nil, ""},
		{"read for others", with(entry{posixACLUser, 5, 1001}, entry{posixACLGroup, 5, 50}), nil, ""},
		{"your own entry", with(entry{posixACLUser, 7, me}), nil, ""},
		{"another user writes", with(entry{posixACLUser, 6, 1001}), nil, "has an access control list that lets user 1001 write it"},
		{"a group writes", with(entry{posixACLGroup, 2, 50}), nil, "lets group 50 write it"},
		{"the owning group writes", list(entry{posixACLUserObj, 7, 0}, entry{posixACLGroupObj, 7, 0}, entry{posixACLMask, 5, 0}, entry{posixACLOther, 0, 0}), nil, "lets its group write it"},
		{"default lets another user write", nil, with(entry{posixACLUser, 7, 1001}), "has a default access control list that lets user 1001 write what's made in it"},
		{"wrong version", []byte{1, 0, 0, 0}, nil, "can't read"},
		{"cut short", with(entry{posixACLUser, 7, 1001})[:10], nil, "can't read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := posixACLProblem(tc.access, tc.defaults, me)
			if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
