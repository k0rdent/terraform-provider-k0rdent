package main

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ebitengine/purego"
)

var currentUsername = sync.OnceValues(func() (string, error) {
	me, err := user.Current()
	if err != nil {
		return "", err
	}
	return me.Username, nil
})

type darwinACLReader struct {
	get   func(string, int32) uintptr
	text  func(uintptr, *int) uintptr
	free  func(uintptr) int32
	copy  func([]byte, uintptr, uintptr) uintptr
	errno func() *uint32
}

var systemACL = sync.OnceValues(func() (darwinACLReader, error) {
	var api darwinACLReader
	// libSystem resolves directory-service identities even in a cgo-free build.
	system, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_LOCAL)
	if err != nil {
		return api, err
	}
	purego.RegisterLibFunc(&api.get, system, "acl_get_link_np")
	purego.RegisterLibFunc(&api.text, system, "acl_to_text")
	purego.RegisterLibFunc(&api.free, system, "acl_free")
	purego.RegisterLibFunc(&api.copy, system, "memcpy")
	purego.RegisterLibFunc(&api.errno, system, "__error")
	return api, nil
})

func (api darwinACLReader) getLinkACL(path string) (uintptr, syscall.Errno) {
	const extendedACL = 0x100
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	errno := api.errno()
	*errno = 0
	acl := api.get(path, extendedACL)
	return acl, syscall.Errno(*errno)
}

// transientACLError reports the results this reader repeats: an interrupted
// call, a timeout and a request to try again. A busy machine returned the
// first two while the same read succeeded when repeated.
func transientACLError(err syscall.Errno) bool {
	return err == syscall.EINTR || err == syscall.ETIMEDOUT || err == syscall.EAGAIN
}

// getUninterruptedACL repeats a transient result up to 32 times, pausing one
// millisecond longer each time (528 ms in all). Any other result, or the last
// transient one, returns as is.
func (api darwinACLReader) getUninterruptedACL(path string) (uintptr, syscall.Errno) {
	const maxRetries = 32
	acl, err := api.getLinkACL(path)
	for tries := 1; acl == 0 && transientACLError(err) && tries <= maxRetries; tries++ {
		aclRetryPause(time.Duration(tries) * time.Millisecond)
		acl, err = api.getLinkACL(path)
	}
	return acl, err
}

var aclRetryPause = time.Sleep

func (api darwinACLReader) read(path string) (string, error) {
	acl, err := api.getUninterruptedACL(path)
	// Retry an unreadable result once. A second failure remains an error.
	if acl == 0 && err != syscall.ENOENT {
		acl, err = api.getLinkACL(path)
	}
	if acl == 0 {
		if errors.Is(err, syscall.ENOENT) {
			// The ACL API uses ENOENT for both a missing ACL and a missing path.
			_, statErr := os.Lstat(path)
			return "", statErr
		}
		return "", fmt.Errorf("acl_get_link_np: %w", err)
	}
	defer api.free(acl)
	var size int
	text := api.text(acl, &size)
	if text == 0 {
		return "", errors.New("acl_to_text failed")
	}
	defer api.free(text)
	const maxACLText = 1 << 20
	if size <= 0 || size > maxACLText {
		return "", fmt.Errorf("invalid ACL text size %d", size)
	}
	raw := make([]byte, size)
	api.copy(raw, text, uintptr(size))
	return string(raw), nil
}

// aclProblem reports the first path's access grants using the same principal
// names and file or directory rights that the system displays.
func aclProblem(path string) (string, error) {
	username, err := currentUsername()
	if err != nil {
		return "", fmt.Errorf("couldn't look up the current user to read the access control list of %s: %w", path, err)
	}
	return checkACL(path, username)
}

func checkACL(path, username string) (string, error) {
	api, err := systemACL()
	if err != nil {
		return "", err
	}
	raw, err := api.read(path)
	if err != nil {
		return "", fmt.Errorf("couldn't read the access control list of %s: %w", path, err)
	}
	if raw == "" {
		return "", nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	return nativeACLWriters(raw, username, info.IsDir()), nil
}

func nativeACLWriters(raw, username string, directory bool) string {
	header, entries, _ := strings.Cut(raw, "\n")
	if header != "!#acl 1" && !strings.HasPrefix(header, "!#acl 1 ") {
		return "has an access control list this tool can't read"
	}
	var listing strings.Builder
	listing.WriteString("ACL\n")
	for _, line := range strings.Split(strings.TrimRight(entries, "\n"), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) != 6 {
			return "has an access control list this tool can't read"
		}
		kind, _, _ := strings.Cut(fields[4], ",")
		principal := fields[0] + ":" + fields[2]
		if fields[2] == "" {
			principal = fields[1]
		}
		rights := fields[5]
		if directory {
			rights = directoryACLRights(rights)
		}
		fmt.Fprintf(&listing, " 0: %s %s %s\n", principal, kind, rights)
	}
	return darwinACLWriters(listing.String(), username)
}

func directoryACLRights(rights string) string {
	// acl_to_text uses the file spelling for these shared permission bits.
	parts := strings.Split(rights, ",")
	for i, right := range parts {
		switch right {
		case "write":
			parts[i] = "add_file"
		case "append":
			parts[i] = "add_subdirectory"
		}
	}
	return strings.Join(parts, ",")
}

// firstACLProblem reads independent chunks concurrently, then reports the
// first failure in the original walk order.
func firstACLProblem(paths []string) (path, problem string, err error) {
	username, err := currentUsername()
	if err != nil {
		return "", "", fmt.Errorf("couldn't look up the current user to read access control lists: %w", err)
	}
	type result struct {
		path, problem string
		err           error
	}
	const workers = 8
	var results [workers]result
	var wg sync.WaitGroup
	size := max(1024, (len(paths)+workers-1)/workers)
	for i, start := 0, 0; start < len(paths); i, start = i+1, start+size {
		chunk := paths[start:min(start+size, len(paths))]
		wg.Go(func() {
			for _, path := range chunk {
				problem, err := checkACL(path, username)
				if err != nil || problem != "" {
					results[i] = result{path, problem, err}
					return
				}
			}
		})
	}
	wg.Wait()
	for _, r := range results {
		if r.err != nil || r.problem != "" {
			return r.path, r.problem, r.err
		}
	}
	return "", "", nil
}
