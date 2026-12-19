package createrun

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io/fs"
	"math"
	"os"
	"runtime"
	"sync"
	"syscall"

	"github.com/ebitengine/purego"

	"golang.org/x/sys/unix"
)

// macOS access control lists sit beside the mode bits, so a 0755 directory
// can still let everyone add or delete its entries. getattrlist returns the
// list as a kauth_filesec in host byte order.
const (
	filesecMagic  = 0x012cc16d
	filesecNoACL  = 0xffffffff
	filesecHeader = 4 + 16 + 16 + 4 + 4 // magic, owner, group, entry count, flags
	aceSize       = 16 + 4 + 4          // applicable GUID, flags, rights
	aceKindMask   = 0xf
	aceKindPermit = 1
	// add_file, delete, add_subdirectory, delete_child, writesecurity,
	// chown, generic_all and generic_write
	aclReplaceable = 1<<2 | 1<<4 | 1<<5 | 1<<6 | 1<<12 | 1<<13 | 1<<21 | 1<<23
)

// rootGUID is the fixed identity of uid 0. Root can replace any path anyway.
var rootGUID = []byte{0xff, 0xff, 0xee, 0xee, 0xdd, 0xdd, 0xcc, 0xcc, 0xbb, 0xbb, 0xaa, 0xaa, 0, 0, 0, 0}

type directoryACLReader struct {
	read      func(int32, *unix.Attrlist, []byte, uintptr, uintptr) int32
	errno     func() *uint32
	uidToUUID func(uint32, *[16]byte) int32
}

var directoryACL = sync.OnceValues(func() (directoryACLReader, error) {
	var api directoryACLReader
	system, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_LOCAL)
	if err != nil {
		return api, err
	}
	purego.RegisterLibFunc(&api.read, system, "fgetattrlist")
	purego.RegisterLibFunc(&api.errno, system, "__error")
	purego.RegisterLibFunc(&api.uidToUUID, system, "mbr_uid_to_uuid")
	return api, nil
})

func (api directoryACLReader) readACL(dir *os.File, buf []byte) error {
	attrs := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_RETURNED_ATTRS | unix.ATTR_CMN_EXTENDED_SECURITY}
	fd := dir.Fd()
	if fd > math.MaxInt32 {
		return fmt.Errorf("directory descriptor %d is outside the system call's range", fd)
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for range 3 {
		if api.read(int32(fd), &attrs, buf, uintptr(len(buf)), 0) == 0 {
			return nil
		}
		if err := syscall.Errno(*api.errno()); err != syscall.EINTR {
			return err
		}
	}
	return syscall.EINTR
}

// createDataDirACLProblem checks the same directory whose ownership and mode
// were verified. A file descriptor keeps the check anchored to that object.
func createDataDirACLProblem(root *os.Root, path string, checked fs.FileInfo) (string, error) {
	dir, err := root.Open(path)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	now, err := dir.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(checked, now) {
		return "", fmt.Errorf("%q changed while checking the reservation path", path)
	}
	api, err := directoryACL()
	if err != nil {
		return "", err
	}
	buf := make([]byte, 16<<10)
	if err := api.readACL(dir, buf); err != nil {
		return "", fmt.Errorf("cannot read the access control list of %q: %w", path, err)
	}
	stat, ok := now.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("cannot determine the owner of %q", path)
	}
	// Use the owner of the verified descriptor. If membership cannot resolve
	// the UID, an ACL granting write access still has to pass the usual checks.
	var uuid [16]byte
	var owner []byte
	if api.uidToUUID(stat.Uid, &uuid) == 0 {
		owner = uuid[:]
	}
	return aclProblem(buf, owner), nil
}

const unreadableACL = "has an access control list this provider can't read"

// aclProblem reads a getattrlist reply holding the returned attribute set and
// then, when present, the extended security reference. A reply it can't read
// counts against the path.
func aclProblem(reply, owner []byte) string {
	const setEnd = 4 + 5*4 // length, then the returned attribute_set_t
	if len(reply) < setEnd {
		return unreadableACL
	}
	size := int(binary.NativeEndian.Uint32(reply))
	if size < setEnd || size > len(reply) {
		return unreadableACL
	}
	reply = reply[:size]
	if binary.NativeEndian.Uint32(reply[4:])&unix.ATTR_CMN_EXTENDED_SECURITY == 0 {
		return ""
	}
	if len(reply) < setEnd+8 {
		return unreadableACL
	}
	// attrreference_t uses a signed offset. Negative offsets point into
	// the header, and interpreting them as unsigned also rejects them by size.
	offset := int64(setEnd) + int64(binary.NativeEndian.Uint32(reply[setEnd:]))
	length := int64(binary.NativeEndian.Uint32(reply[setEnd+4:]))
	if offset < setEnd+8 || length < filesecHeader || offset+length > int64(len(reply)) {
		return unreadableACL
	}
	return filesecACLProblem(reply[offset:offset+length], owner)
}

func filesecACLProblem(sec, owner []byte) string {
	if binary.NativeEndian.Uint32(sec) != filesecMagic {
		return unreadableACL
	}
	count := binary.NativeEndian.Uint32(sec[filesecHeader-8:])
	if count == filesecNoACL {
		return ""
	}
	if int64(count)*aceSize > int64(len(sec)-filesecHeader) {
		return unreadableACL
	}
	for i := range int(count) {
		ace := sec[filesecHeader+i*aceSize:]
		flags, rights := binary.NativeEndian.Uint32(ace[16:]), binary.NativeEndian.Uint32(ace[20:])
		// Deny entries are ignored rather than weighed against allows, and
		// inherit-only entries count, since a directory made here would
		// carry them.
		if flags&aceKindMask != aceKindPermit || rights&aclReplaceable == 0 ||
			bytes.Equal(ace[:16], rootGUID) || bytes.Equal(ace[:16], owner) {
			continue
		}
		return fmt.Sprintf("has an access control list entry that lets a user or group other than the owner or root add or delete its entries (rights %#x)", rights)
	}
	return ""
}
