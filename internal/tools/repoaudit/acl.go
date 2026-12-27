package main

import (
	"encoding/binary"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// An access control list can let another user write a path whose mode bits
// look private, so the cache checks read them too. The readers here are
// plain functions over what the system reports, so every platform tests
// them; acl_darwin.go and acl_linux.go fetch the lists.

// darwinACLWrite holds the macOS rights that let their holder change what
// Cargo reads: add, replace or delete entries, rewrite a file, or take over
// the list or the owner.
var darwinACLWrite = []string{"write", "append", "add_file", "add_subdirectory", "delete_child", "delete", "writesecurity", "chown"}

// darwinACLEntry matches one entry line of `ls -lde`, such as
// " 0: group:everyone deny delete" or
// " 1: user:alice inherited allow add_file,file_inherit".
var darwinACLEntry = regexp.MustCompile(`^ *[0-9]+: (\S+) (?:inherited )?(allow|deny) (\S+)$`)

// darwinACLWriters reads the `ls -lde` output for one path and says who
// besides username its list lets write it, or "" when no one does. Deny
// entries are ignored rather than weighed against allows, and a line it
// can't read counts against the path, so it errs toward refusing.
func darwinACLWriters(listing, username string) string {
	lines := strings.Split(strings.TrimRight(listing, "\n"), "\n")
	var who []string
	for _, line := range lines[1:] {
		m := darwinACLEntry.FindStringSubmatch(line)
		if m == nil {
			return fmt.Sprintf("has an access control list entry this tool can't read (%q)", strings.TrimSpace(line))
		}
		principal, kind, rights := m[1], m[2], strings.Split(m[3], ",")
		if kind == "deny" || principal == "user:"+username {
			continue
		}
		rights = slices.DeleteFunc(rights, func(r string) bool { return !slices.Contains(darwinACLWrite, r) })
		if len(rights) > 0 {
			who = append(who, fmt.Sprintf("%s (%s)", principal, strings.Join(rights, ",")))
		}
	}
	if len(who) == 0 {
		return ""
	}
	return "has an access control list that lets " + strings.Join(who, " and ") + " write it"
}

// darwinACLEntryStart matches the start of an entry line in `ls -lde`, which
// no path's own line has, since those start with the mode.
var darwinACLEntryStart = regexp.MustCompile(`^ *[0-9]+: `)

// darwinACLListingWriters reads the `ls -lde` output for paths, listed in that
// order, and returns the first path whose list lets someone besides username
// write it, with what darwinACLWriters says of it. Output that doesn't line up
// with paths, as a name holding a newline would make, counts against the
// first path it can't match, so it errs toward refusing.
func darwinACLListingWriters(listing string, paths []string, username string) (path, problem string) {
	if len(paths) == 0 {
		return "", ""
	}
	var blocks [][]string
	for _, line := range strings.Split(strings.TrimRight(listing, "\n"), "\n") {
		if len(blocks) > 0 && darwinACLEntryStart.MatchString(line) {
			blocks[len(blocks)-1] = append(blocks[len(blocks)-1], line)
			continue
		}
		blocks = append(blocks, []string{line})
	}
	const unmatched = "has an access control list listing this tool can't match to its path"
	for i, p := range paths {
		if i >= len(blocks) || !strings.HasSuffix(blocks[i][0], " "+p) {
			return p, unmatched
		}
	}
	if len(blocks) != len(paths) {
		return paths[len(paths)-1], unmatched
	}
	for i, p := range paths {
		if problem := darwinACLWriters(strings.Join(blocks[i], "\n"), username); problem != "" {
			return p, problem
		}
	}
	return "", ""
}

// Linux stores POSIX access control lists in these extended attributes, as a
// version word then one tag, permission and id per entry, little endian.
const (
	posixACLAccess   = "system.posix_acl_access"
	posixACLDefault  = "system.posix_acl_default"
	posixACLVersion  = 2
	posixACLUserObj  = 0x01
	posixACLUser     = 0x02
	posixACLGroupObj = 0x04
	posixACLGroup    = 0x08
	posixACLMask     = 0x10
	posixACLOther    = 0x20
	posixACLWrite    = 0x02
)

// posixACLWriters reads one POSIX access control list and returns who
// besides uid its entries let write. It ignores the mask, which the owner can
// widen at any time. ok is false when the list can't be read.
func posixACLWriters(acl []byte, uid int) (who []string, ok bool) {
	if len(acl) < 4 || (len(acl)-4)%8 != 0 || binary.LittleEndian.Uint32(acl) != posixACLVersion {
		return nil, false
	}
	for entry := acl[4:]; len(entry) > 0; entry = entry[8:] {
		tag, perm, id := binary.LittleEndian.Uint16(entry), binary.LittleEndian.Uint16(entry[2:]), binary.LittleEndian.Uint32(entry[4:])
		if perm&posixACLWrite == 0 {
			continue
		}
		switch tag {
		case posixACLUserObj, posixACLMask, posixACLOther:
			// The owner is you, the mode bits already show others, and the
			// mask is ignored.
		case posixACLUser:
			if int64(id) != int64(uid) {
				who = append(who, fmt.Sprintf("user %d", id))
			}
		case posixACLGroupObj:
			who = append(who, "its group")
		case posixACLGroup:
			who = append(who, fmt.Sprintf("group %d", id))
		}
	}
	return who, true
}

// posixACLProblem describes what the access and default lists of one path
// let others do, or returns "" when they let no one else write.
func posixACLProblem(access, defaults []byte, uid int) string {
	var problems []string
	for _, list := range []struct {
		acl        []byte
		name, does string
	}{
		{access, "an access control list", "write it"},
		{defaults, "a default access control list", "write what's made in it"},
	} {
		if list.acl == nil {
			continue
		}
		who, ok := posixACLWriters(list.acl, uid)
		switch {
		case !ok:
			problems = append(problems, "has "+list.name+" this tool can't read")
		case len(who) > 0:
			problems = append(problems, fmt.Sprintf("has %s that lets %s %s", list.name, strings.Join(who, " and "), list.does))
		}
	}
	return strings.Join(problems, " and ")
}
