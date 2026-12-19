package createrun

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const createRunChild = "k0rdent-provider"

func openCreateRunParent() (string, error) {
	dataDir := os.Getenv("TF_DATA_DIR")
	if dataDir == "" {
		dataDir = ".terraform"
	}
	dir, err := prepareWindowsCreateStore(dataDir)
	if err != nil {
		return "", fmt.Errorf("cannot use CLI data directory %q for create reservations (%w). Set TF_DATA_DIR to a directory you own on a local fixed drive with Windows ACLs and no junctions or other reparse points", dataDir, err)
	}
	return dir, nil
}

func prepareWindowsCreateStore(dataDir string) (string, error) {
	clean := filepath.Clean(dataDir)
	drive, parts, err := windowsCreatePath(clean)
	if err != nil {
		return "", err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	owner := user.User.Sid
	host, err := createRunHost()
	if err != nil {
		return "", err
	}
	sd, err := privateWindowsCreateACL(owner)
	if err != nil {
		return "", err
	}
	if err := checkWindowsCreateDrive(drive, owner); err != nil {
		return "", err
	}

	// Check every component before using it as a parent. The ACL checks
	// prevent other users from redirecting or replacing a checked component.
	// Missing parents may be created only for paths inside the CLI's cwd.
	firstCreate := len(parts) - 1
	if filepath.IsLocal(clean) && clean != "." {
		firstCreate = len(parts) - 1 - strings.Count(clean, `\`)
	}
	dir := drive
	for i, part := range parts {
		dir = filepath.Join(dir, part)
		leaf := i == len(parts)-1
		policy := windowsCreateAncestor
		if leaf {
			policy = windowsCreateData
		}
		if err := checkWindowsCreateDir(dir, owner, policy, sd, i >= firstCreate); err != nil {
			return "", err
		}
	}
	dir = filepath.Join(dir, createRunChild)
	if err := checkWindowsCreateDir(dir, owner, windowsCreatePrivate, sd, true); err != nil {
		return "", err
	}
	// Temporary run directories have no owner record until initialization
	// finishes. Only this machine's directory is eligible for cleanup.
	dir = filepath.Join(dir, host)
	return dir, checkWindowsCreateDir(dir, owner, windowsCreatePrivate, sd, true)
}

func windowsCreatePath(clean string) (string, []string, error) {
	if !filepath.IsAbs(clean) && (filepath.VolumeName(clean) != "" || os.IsPathSeparator(clean[0])) {
		return "", nil, errors.New("use a path relative to the CLI working directory or an absolute drive path")
	}
	abs, err := filepath.Abs(clean)
	if err != nil {
		return "", nil, err
	}
	volume := filepath.VolumeName(abs)
	if len(volume) != 2 || volume[1] != ':' {
		return "", nil, errors.New("use a local drive-letter path")
	}
	drive := volume + `\`
	rel := strings.TrimPrefix(abs, drive)
	if rel == "" {
		return "", nil, errors.New("choose a directory below the drive root")
	}
	parts := strings.Split(rel, `\`)
	for _, part := range parts {
		if !filepath.IsLocal(part) || strings.TrimRight(part, ". ") != part || strings.ContainsAny(part, "<>\"|?*\x00") {
			return "", nil, fmt.Errorf("ambiguous path component %q", part)
		}
	}
	root, err := windows.UTF16PtrFromString(drive)
	if err != nil {
		return "", nil, err
	}
	if windows.GetDriveType(root) != windows.DRIVE_FIXED {
		return "", nil, fmt.Errorf("drive %q must be local and fixed", drive)
	}
	if err := checkWindowsDriveMapping(volume); err != nil {
		return "", nil, err
	}
	return drive, parts, nil
}

func privateWindowsCreateACL(owner *windows.SID) (*windows.SECURITY_DESCRIPTOR, error) {
	sid := owner.String()
	return windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + sid + ")")
}

func checkWindowsDriveMapping(volume string) error {
	name, err := windows.UTF16PtrFromString(volume)
	if err != nil {
		return err
	}
	// The first QueryDosDevice result is the current mapping. Check that it
	// names a volume device directly, so an alias can't hide path components.
	var target [windows.MAX_PATH]uint16
	if _, err := windows.QueryDosDevice(name, &target[0], uint32(len(target))); err != nil {
		return err
	}
	device, ok := strings.CutPrefix(windows.UTF16ToString(target[:]), `\Device\`)
	if !ok || device == "" || strings.ContainsRune(device, '\\') {
		return fmt.Errorf("use the underlying path in place of drive-letter alias %q", volume)
	}
	return nil
}

func checkWindowsCreateDrive(path string, user *windows.SID) error {
	return checkWindowsCreateObject(path, true, nil, func(handle windows.Handle) error {
		var flags uint32
		if err := windows.GetVolumeInformationByHandle(handle, nil, 0, nil, nil, &flags, nil, 0); err != nil {
			return err
		}
		if flags&windows.FILE_PERSISTENT_ACLS == 0 {
			return errors.New("the drive does not support persistent Windows ACLs")
		}
		return checkWindowsCreateACL(handle, user, windowsCreateAncestor, true)
	})
}

func checkWindowsCreateDir(path string, user *windows.SID, policy windowsCreateACL, sd *windows.SECURITY_DESCRIPTOR, create bool) error {
	if !create {
		sd = nil
	}
	return checkWindowsCreateObject(path, true, sd, func(handle windows.Handle) error {
		return checkWindowsCreateACL(handle, user, policy, true)
	})
}

// OPEN_REPARSE_POINT checks the entry itself. Callers check each ancestor
// before opening a descendant. A security descriptor on CreateDirectory
// makes a new directory private from its first open.
func checkWindowsCreateObject(path string, dir bool, create *windows.SECURITY_DESCRIPTOR, check func(windows.Handle) error) (err error) {
	defer func() {
		if err != nil {
			err = &os.PathError{Op: "check create reservation path", Path: path, Err: err}
		}
	}()
	name, err := windows.UTF16PtrFromString(`\\?\` + path)
	if err != nil {
		return err
	}
	open := func() (windows.Handle, error) {
		return windows.CreateFile(name, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
			windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	}
	handle, err := open()
	if create != nil && errors.Is(err, fs.ErrNotExist) {
		sa := windows.SecurityAttributes{SecurityDescriptor: create}
		sa.Length = uint32(unsafe.Sizeof(sa))
		if err = windows.CreateDirectory(name, &sa); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		handle, err = open()
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("junctions and other reparse points are unsupported")
	}
	if dir != (info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) {
		return errors.New("unexpected file type")
	}
	if !dir && info.NumberOfLinks != 1 {
		return errors.New("hard-linked reservation files are unsupported")
	}
	return check(handle)
}

type windowsCreateACL int

const (
	windowsCreateAncestor windowsCreateACL = iota
	windowsCreateData
	windowsCreatePrivate
	windowsFileAllAccess = windows.STANDARD_RIGHTS_REQUIRED | windows.SYNCHRONIZE | 0x1ff
	trustedInstallerSID  = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
)

func checkWindowsCreateACL(handle windows.Handle, user *windows.SID, policy windowsCreateACL, dir bool) error {
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	if owner == nil || !owner.Equals(user) && !trustedWindowsCreateSID(owner, policy) {
		return errors.New("the owner is outside the permitted Windows accounts")
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if acl == nil {
		return errors.New("the Windows access list grants unrestricted access")
	}

	// Traverse and read grants are common on the user's inherited CLI path.
	// Ancestors can also grant subdirectory creation when they protect existing
	// entries from deletion and modification. Reservation contents are private.
	allowed := uint32(windows.FILE_GENERIC_READ | windows.FILE_GENERIC_EXECUTE | windows.GENERIC_READ | windows.GENERIC_EXECUTE)
	if policy == windowsCreateAncestor {
		allowed |= windows.FILE_APPEND_DATA // FILE_ADD_SUBDIRECTORY for directory ACLs.
	}
	if policy == windowsCreatePrivate {
		allowed = 0
	}
	inheritsUserAccess, err := checkWindowsCreateGrants(acl, user, policy, allowed)
	if err != nil {
		return err
	}
	if policy == windowsCreatePrivate && dir && !inheritsUserAccess {
		return errors.New("the current user's full access must inherit to both files and directories")
	}
	return nil
}

func checkWindowsCreateGrants(acl *windows.ACL, user *windows.SID, policy windowsCreateACL, allowed uint32) (bool, error) {
	var inheritsUserAccess bool
	for i := range uint32(acl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil {
			return false, err
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
			continue
		case windows.ACCESS_ALLOWED_ACE_TYPE:
		default:
			return false, errors.New("unsupported Windows access-list entry")
		}
		flags := ace.Header.AceFlags
		inheritedOnly := flags&windows.INHERIT_ONLY_ACE != 0
		if inheritedOnly && policy != windowsCreatePrivate {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		mask := uint32(ace.Mask)
		if sid.Equals(user) {
			inheritsUserAccess = inheritsUserAccess || windowsCreateInheritsFullAccess(flags, mask)
			continue
		}
		if mask&^allowed != 0 && !trustedWindowsCreateSID(sid, policy) {
			return false, fmt.Errorf("Windows access list grants unsafe permissions to %s", sid)
		}
	}
	return inheritsUserAccess, nil
}

func windowsCreateInheritsFullAccess(flags byte, mask uint32) bool {
	const inherit = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	return flags&(inherit|windows.NO_PROPAGATE_INHERIT_ACE) == inherit &&
		(mask&windowsFileAllAccess == windowsFileAllAccess || mask&windows.GENERIC_ALL != 0)
}

func trustedWindowsCreateSID(sid *windows.SID, policy windowsCreateACL) bool {
	return sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
		policy == windowsCreateAncestor && sid.String() == trustedInstallerSID
}

func privateCreateRunDir(path string, _ fs.FileInfo) bool {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	if err := checkWindowsCreateDir(path, user.User.Sid, windowsCreatePrivate, nil, false); err != nil {
		return false
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		err := checkWindowsCreateObject(filepath.Join(path, entry.Name()), false, nil, func(handle windows.Handle) error {
			return checkWindowsCreateACL(handle, user.User.Sid, windowsCreatePrivate, false)
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) { // Another provider can finish an owner-record rename.
			return false
		}
	}
	return true
}
