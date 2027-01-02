//go:build windows

package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// validateStoreDirectory checks the owner and ACL of the store directory and
// returns path unchanged: Windows rejects every reparse point in the path.
func validateStoreDirectory(path string) (validatedStoreDirectory, error) {
	if err := validateWindowsStoreDirectory(path); err != nil {
		return validatedStoreDirectory{}, err
	}
	return validatedStoreDirectory{path: path}, nil
}

// validateStoreDirectoryParent returns path unchanged: the Windows guard
// opens and checks the whole directory chain itself.
func validateStoreDirectoryParent(path string) (validatedStoreDirectory, error) {
	return validatedStoreDirectory{path: path}, nil
}

func validateWindowsStoreDirectory(path string) error {
	handle, err := openWindowsPathNoFollow(path, true, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	descriptor, err := windows.GetSecurityInfo(
		handle, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION,
	)
	if err != nil {
		return fmt.Errorf("read OSCORE store directory ACL: %w", err)
	}
	if err := validateStoreDirectoryOwner(descriptor); err != nil {
		return err
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return fmt.Errorf("read OSCORE store directory DACL: %w", err)
	}
	return validateStoreDirectoryACL(dacl)
}

type windowsStoreDirectoryGuard struct {
	path string
}

func newStoreDirectoryGuard(path string, _ validatedStoreDirectory) (storeDirectoryGuard, error) {
	guard := &windowsStoreDirectoryGuard{path: path}
	if err := guard.withOperation(func() error { return nil }); err != nil {
		return nil, err
	}
	return guard, nil
}

// validateOpenedStoreDirectory and validateOpenedStoreDirectoryParent have
// nothing to add on Windows: the guard opens
// and validates the whole directory chain without reparse points on every
// operation.
func validateOpenedStoreDirectory(storeDirectoryGuard, validatedStoreDirectory) error {
	return nil
}

func validateOpenedStoreDirectoryParent(storeDirectoryGuard, validatedStoreDirectory) error {
	return nil
}

func (g *windowsStoreDirectoryGuard) withOperation(action func() error) error {
	handles, err := openWindowsStoreDirectoryChain(g.path)
	if err != nil {
		return err
	}
	defer closeWindowsHandles(handles)
	return action()
}

func openWindowsStoreDirectoryChain(path string) ([]windows.Handle, error) {
	absolute, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("resolve OSCORE store directory: %w", err)
	}
	volume := filepath.VolumeName(absolute)
	rest := strings.TrimPrefix(absolute, volume)
	current := volume
	if strings.HasPrefix(rest, `\`) {
		current = volume + `\`
		rest = strings.TrimPrefix(rest, `\`)
	}
	handles := make([]windows.Handle, 0, strings.Count(rest, `\`)+2)
	closeOnError := func(err error) ([]windows.Handle, error) {
		closeWindowsHandles(handles)
		return nil, err
	}
	if current != "" {
		handle, err := openWindowsDirectoryGuardHandle(current)
		if err != nil {
			return nil, err
		}
		handles = append(handles, handle)
		allowCreate := filepath.Clean(current) != filepath.Clean(absolute)
		if err := validateWindowsDirectoryHandleACL(handle, current, true, allowCreate); err != nil {
			return closeOnError(err)
		}
	}
	for _, component := range strings.Split(rest, `\`) {
		if component == "" {
			continue
		}
		current = filepath.Join(current, component)
		handle, err := openWindowsDirectoryGuardHandle(current)
		if err != nil {
			return closeOnError(err)
		}
		handles = append(handles, handle)
		allowCreate := filepath.Clean(current) != filepath.Clean(absolute)
		if err := validateWindowsDirectoryHandleACL(handle, current, true, allowCreate); err != nil {
			return closeOnError(err)
		}
	}
	return handles, nil
}

func openWindowsDirectoryGuardHandle(path string) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	handle, err := windows.CreateFile(
		name,
		windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return 0, fmt.Errorf("open OSCORE store ancestor %q without delete sharing: %w", path, err)
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		windows.CloseHandle(handle)
		return 0, fmt.Errorf("inspect OSCORE store ancestor %q: %w", path, err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		windows.CloseHandle(handle)
		return 0, fmt.Errorf("OSCORE store ancestor %q is not a regular directory", path)
	}
	return handle, nil
}

func validateWindowsDirectoryHandleACL(handle windows.Handle, path string, validateOwner, allowCreate bool) error {
	information := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION)
	if validateOwner {
		information |= windows.OWNER_SECURITY_INFORMATION
	}
	descriptor, err := windows.GetSecurityInfo(
		handle,
		windows.SE_FILE_OBJECT,
		information,
	)
	if err != nil {
		return fmt.Errorf("read OSCORE store ancestor ACL %q: %w", path, err)
	}
	if validateOwner {
		if err := validateStoreDirectoryOwner(descriptor); err != nil {
			return fmt.Errorf("validate OSCORE store directory owner %q: %w", path, err)
		}
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return fmt.Errorf("read OSCORE store ancestor DACL %q: %w", path, err)
	}
	if err := validateStoreDirectoryACLPolicy(dacl, allowCreate); err != nil {
		return fmt.Errorf("validate OSCORE store ancestor ACL %q: %w", path, err)
	}
	return nil
}

func closeWindowsHandles(handles []windows.Handle) {
	for i := len(handles) - 1; i >= 0; i-- {
		_ = windows.CloseHandle(handles[i])
	}
}

// validateStoreDirectoryPath rejects directory symlinks and reparse points in
// every component. os.Lstat alone is useful for the final component; opening
// the directory by handle below also verifies that no reparse point was raced
// in while the path was being resolved.
// It returns the absolute path.
func validateStoreDirectoryPath(path string, allowedSymlinks []string) (string, error) {
	if len(allowedSymlinks) > 0 {
		return "", errors.New("allowed OSCORE store symlinks are unsupported on Windows")
	}
	absolute, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("make OSCORE store directory absolute: %w", err)
	}
	if err = validateWindowsStoreDirectoryComponents(absolute); err != nil {
		return "", err
	}
	return absolute, nil
}

func validateWindowsStoreDirectoryComponents(absolute string) error {
	volume := filepath.VolumeName(absolute)
	rest := strings.TrimPrefix(absolute, volume)
	current := volume
	if strings.HasPrefix(rest, `\`) {
		current = volume + `\`
		rest = strings.TrimPrefix(rest, `\`)
	}
	for _, component := range strings.Split(rest, `\`) {
		if component == "" {
			continue
		}
		current = filepath.Join(current, component)
		if err := validateWindowsStoreDirectoryComponent(current); err != nil {
			return err
		}
	}
	return nil
}

func validateWindowsStoreDirectoryComponent(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("lstat OSCORE store directory component %q: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("OSCORE store directory component %q is a reparse point or symlink", path)
	}
	return validateWindowsHandleFileAttributes(path, true)
}

func validateWindowsHandleFileAttributes(path string, directory bool) error {
	handle, err := openWindowsPathNoFollow(path, directory, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	return windows.CloseHandle(handle)
}

func openWindowsPathNoFollow(path string, directory bool, access uint32) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	flags := uint32(windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if directory {
		flags |= windows.FILE_FLAG_BACKUP_SEMANTICS
	}
	handle, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return 0, fmt.Errorf("open OSCORE store path %q without following reparse points: %w", path, err)
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		windows.CloseHandle(handle)
		return 0, fmt.Errorf("inspect OSCORE store path %q: %w", path, err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		windows.CloseHandle(handle)
		return 0, fmt.Errorf("OSCORE store path %q is a reparse point", path)
	}
	if directory && info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		windows.CloseHandle(handle)
		return 0, fmt.Errorf("OSCORE store path %q is not a directory", path)
	}
	if !directory && info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		windows.CloseHandle(handle)
		return 0, fmt.Errorf("OSCORE store path %q is a directory", path)
	}
	return handle, nil
}

func validateStoreDirectoryACL(dacl *windows.ACL) error {
	return validateStoreDirectoryACLPolicy(dacl, false)
}

func validateStoreDirectoryACLPolicy(dacl *windows.ACL, allowCreate bool) error {
	if dacl == nil {
		return fmt.Errorf("directory has a null DACL")
	}
	trustedSIDs, err := storeDirectoryTrustedSIDs()
	if err != nil {
		return err
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		if err := validateStoreDirectoryACE(dacl, i, trustedSIDs, allowCreate); err != nil {
			return err
		}
	}
	return nil
}

func validateStoreDirectoryOwner(descriptor *windows.SECURITY_DESCRIPTOR) error {
	owner, _, err := descriptor.Owner()
	if err != nil {
		return fmt.Errorf("read OSCORE store directory owner: %w", err)
	}
	if owner == nil || !owner.IsValid() {
		return fmt.Errorf("directory has an invalid or missing owner")
	}
	trusted, err := storeDirectoryTrustedSIDs()
	if err != nil {
		return err
	}
	for _, trustedSID := range trusted {
		if owner.Equals(trustedSID) {
			return nil
		}
	}
	return fmt.Errorf("directory owner is not a trusted OSCORE store account")
}

func validateStoreFileOwner(descriptor *windows.SECURITY_DESCRIPTOR) error {
	owner, _, err := descriptor.Owner()
	if err != nil {
		return fmt.Errorf("read OSCORE store file owner: %w", err)
	}
	if owner == nil || !owner.IsValid() {
		return fmt.Errorf("store file has an invalid or missing owner")
	}
	trusted, err := storeDirectoryTrustedSIDs()
	if err != nil {
		return err
	}
	for _, trustedSID := range trusted {
		if owner.Equals(trustedSID) {
			return nil
		}
	}
	return fmt.Errorf("store file owner is not a trusted OSCORE store account")
}

func storeDirectoryTrustedSIDs() ([]*windows.SID, error) {
	sids := make([]*windows.SID, 0, 5)
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err == nil && user != nil && user.User.Sid != nil {
		sids = append(sids, user.User.Sid)
	}
	for _, sidType := range []windows.WELL_KNOWN_SID_TYPE{
		windows.WinBuiltinAdministratorsSid,
		windows.WinLocalSystemSid,
		windows.WinCreatorOwnerSid,
	} {
		sid, err := windows.CreateWellKnownSid(sidType)
		if err != nil {
			return nil, fmt.Errorf("create trusted SID for OSCORE directory ownership: %w", err)
		}
		sids = append(sids, sid)
	}
	trustedInstaller, err := windows.StringToSid("S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464")
	if err != nil {
		return nil, fmt.Errorf("create trusted Windows Installer SID: %w", err)
	}
	sids = append(sids, trustedInstaller)
	return sids, nil
}

func validateStoreDirectoryACE(dacl *windows.ACL, index uint32, trustedSIDs []*windows.SID, allowCreate bool) error {
	const directoryWriteRights = windows.FILE_WRITE_DATA |
		windows.FILE_APPEND_DATA |
		windows.FILE_WRITE_EA |
		windows.FILE_WRITE_ATTRIBUTES |
		windows.ACCESS_MASK(0x40) |
		windows.ACCESS_MASK(0x10) | // FILE_DELETE_CHILD
		windows.DELETE |
		windows.WRITE_DAC |
		windows.WRITE_OWNER |
		windows.GENERIC_WRITE |
		windows.GENERIC_ALL

	writeRights := directoryWriteRights
	if allowCreate {
		writeRights = windows.ACCESS_MASK(0x40) |
			windows.DELETE |
			windows.WRITE_DAC |
			windows.WRITE_OWNER |
			windows.GENERIC_ALL
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, index, &ace); err != nil {
		return fmt.Errorf("read OSCORE store directory ACL entry %d: %w", index, err)
	}
	if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
		return nil
	}
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
		return fmt.Errorf("unsupported ACE type %d in OSCORE store directory ACL", ace.Header.AceType)
	}
	if allowCreate && ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
		return nil
	}
	if ace.Mask&writeRights == 0 {
		return nil
	}
	sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	if !sid.IsValid() {
		return fmt.Errorf("invalid SID in OSCORE store directory ACL")
	}
	for _, trustedSID := range trustedSIDs {
		if sid.Equals(trustedSID) {
			return nil
		}
	}
	return fmt.Errorf("directory ACL grants write access to an untrusted principal")
}

func openFileNoFollow(path string, flags int, perm os.FileMode) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	var access uint32
	switch {
	case flags&(os.O_WRONLY|os.O_RDWR) == os.O_RDWR:
		access = windows.GENERIC_READ | windows.GENERIC_WRITE
	case flags&os.O_WRONLY != 0:
		access = windows.GENERIC_WRITE
	default:
		access = windows.GENERIC_READ
	}
	var disposition uint32
	switch {
	case flags&os.O_CREATE != 0 && flags&os.O_EXCL != 0:
		disposition = windows.CREATE_NEW
	case flags&os.O_CREATE != 0:
		disposition = windows.OPEN_ALWAYS
	default:
		disposition = windows.OPEN_EXISTING
	}
	// Used only when the file is created. A file that exists keeps its ACL, which
	// is checked below.
	descriptor, err := privateStoreFileDescriptor()
	if err != nil {
		return nil, err
	}
	attributes := &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: descriptor,
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	handle, err := windows.CreateFile(name, access, share, attributes, disposition,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	if err := secureOpenedStoreFile(handle, path); err != nil {
		windows.CloseHandle(handle)
		return nil, err
	}
	return os.NewFile(uintptr(handle), path), nil
}

// secureOpenedStoreFile checks the type, owner and ACL of an opened store file
// and takes the access away that other principals have to read it.
func secureOpenedStoreFile(handle windows.Handle, path string) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return fmt.Errorf("inspect OSCORE store file %q: %w", path, err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("OSCORE store file %q is a reparse point", path)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return fmt.Errorf("OSCORE store file %q is a directory", path)
	}
	descriptor, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read OSCORE store file security %q: %w", path, err)
	}
	if err = validateStoreFileOwner(descriptor); err != nil {
		return err
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return fmt.Errorf("read OSCORE store file DACL %q: %w", path, err)
	}
	if err = validateStoreDirectoryACL(dacl); err != nil {
		return fmt.Errorf("validate OSCORE store file ACL %q: %w", path, err)
	}
	private, err := isPrivateStoreFileACL(dacl)
	if err != nil {
		return fmt.Errorf("check OSCORE store file ACL %q: %w", path, err)
	}
	if private {
		return nil
	}
	if err = setPrivateStoreFileACL(path); err != nil {
		return fmt.Errorf("restrict OSCORE store file ACL %q, which the user of the process must own or have full control of: %w", path, err)
	}
	return nil
}

// privateStoreFileDescriptor returns a security descriptor that gives access
// only to the current user, SYSTEM and Administrators, and inherits nothing
// from the directory. Read access is enough to hold the lock of a lock file, or
// to keep a state file from being replaced.
func privateStoreFileDescriptor() (*windows.SECURITY_DESCRIPTOR, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("get the user of the process for OSCORE store files: %w", err)
	}
	descriptor, err := windows.SecurityDescriptorFromString(
		"D:P(A;;FA;;;" + user.User.Sid.String() + ")(A;;FA;;;SY)(A;;FA;;;BA)")
	if err != nil {
		return nil, fmt.Errorf("create security descriptor for OSCORE store files: %w", err)
	}
	return descriptor, nil
}

// isPrivateStoreFileACL reports whether dacl allows access to trusted
// principals only.
func isPrivateStoreFileACL(dacl *windows.ACL) (bool, error) {
	trustedSIDs, err := storeDirectoryTrustedSIDs()
	if err != nil {
		return false, err
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return false, fmt.Errorf("read ACL entry %d: %w", i, err)
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if ace.Header.AceType == windows.ACCESS_ALLOWED_ACE_TYPE && !slices.ContainsFunc(trustedSIDs, sid.Equals) {
			return false, nil
		}
	}
	return true, nil
}

// setPrivateStoreFileACL opens the file again, as only this rare case needs the
// right to change the ACL. SetSecurityInfo also reads the descriptor it changes.
func setPrivateStoreFileACL(path string) error {
	descriptor, err := privateStoreFileDescriptor()
	if err != nil {
		return err
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return err
	}
	handle, err := openWindowsPathNoFollow(path, false, windows.READ_CONTROL|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	return windows.SetSecurityInfo(handle, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}

func openFileAtRoot(root *os.Root, path string, flags int, perm os.FileMode) (*os.File, error) {
	return root.OpenFile(path, flags, perm)
}

func replaceFileAtomically(source, destination string) error {
	sourceName, err := windows.UTF16PtrFromString(source)
	if err != nil {
		return err
	}
	destinationName, err := windows.UTF16PtrFromString(destination)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(
		sourceName,
		destinationName,
		windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH,
	); err != nil {
		return fmt.Errorf("durably replace OSCORE state file: %w", err)
	}
	return nil
}

func replaceFileAtomicallyAt(root *os.Root, dir, source, destination string) error {
	if root == nil {
		return replaceFileAtomically(source, destination)
	}
	return replaceFileAtomically(filepath.Join(dir, source), filepath.Join(dir, destination))
}

// checkCreatedStoreDirectoryInfo has nothing to check: directories are
// created in a rooted guard only on Unix-like systems.
func checkCreatedStoreDirectoryInfo(string, os.FileInfo, bool) error {
	return nil
}

// syncStoreDirectoryPath has nothing to do: directories cannot be synced here.
func syncStoreDirectoryPath(string, []string) error {
	return nil
}
