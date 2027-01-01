//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// maxStoreSymlinkDepth bounds how many allowed symlinks may be followed while
// validating a store path, so a symlink cycle cannot recurse forever.
const maxStoreSymlinkDepth = 40

// validateStoreDirectoryPath walks path with the allowed symlinks and returns
// the path it resolves to; missing components are appended to it as written.
func validateStoreDirectoryPath(path string, allowedSymlinks []string) (string, error) {
	w := storeSymlinkWalker{allowed: allowedSymlinks, validated: make(map[storeSymlinkID]validatedStoreSymlink)}
	_, resolved, err := w.walk(path, storePathAlias{}, 0, false)
	return resolved, err
}

// syncStorePathDirectory syncs one directory of the store path when a store is
// opened. It is a package variable, so tests that replace it must not run in
// parallel.
var syncStorePathDirectory = syncDirectory

// syncStoreDirectoryPath syncs every directory that the walk of path looks a
// component up in, also those on the way to the targets of the allowed symlinks.
// The store directory itself is synced with each update.
//
// An ancestor may belong to root and not be readable, and some file systems
// cannot sync a directory. A store below such a directory is still usable, so
// these errors are skipped.
func syncStoreDirectoryPath(path string, allowedSymlinks []string) error {
	w := storeSymlinkWalker{allowed: allowedSymlinks, validated: make(map[storeSymlinkID]validatedStoreSymlink)}
	if _, _, err := w.walk(path, storePathAlias{}, 0, true); err != nil {
		return err
	}
	for _, directory := range w.directories {
		err := syncStorePathDirectory(directory)
		if err != nil && !errors.Is(err, os.ErrPermission) && !errors.Is(err, errors.ErrUnsupported) &&
			!errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.EROFS) {
			return fmt.Errorf("directory %q: %w", directory, err)
		}
	}
	return nil
}

// storePathAlias is another spelling of the paths below base: a path below
// base is also spelled as the same path below spelling. The zero value spells
// no path.
type storePathAlias struct {
	base     string
	spelling string
}

// of returns the other spelling of path, if path is below base.
func (a storePathAlias) of(path string) (string, bool) {
	if a.base == "" {
		return "", false
	}
	rel, err := filepath.Rel(a.base, path)
	if err != nil || rel == "." || hasLeadingParentComponent(rel) {
		return "", false
	}
	return filepath.Join(a.spelling, rel), true
}

// storeSymlinkID identifies an allowed symlink by its file identity and the
// resolved directory that contains it, so a symlink reached through different
// paths is validated only once. The directory is part of the identity because
// a relative target is resolved in it, and a hard link to a symlink may sit in
// another directory.
type storeSymlinkID struct {
	dev    uint64
	ino    uint64
	parent string
}

// storeSymlinkWalker validates a store path and the targets of the allowed
// symlinks it passes through. validated memoizes the allowed symlinks already
// checked during one validation, so a configuration whose targets share
// symlinks is not walked again for every path that reaches them. directories
// are the resolved directories in which the walk found a component.
type storeSymlinkWalker struct {
	allowed     []string
	validated   map[storeSymlinkID]validatedStoreSymlink
	directories []string
}

// validatedStoreSymlink is an allowed symlink that was validated: its height,
// the number of allowed symlinks in the longest chain that starts at it,
// itself included, and the path its target resolves to.
type validatedStoreSymlink struct {
	height   int
	resolved string
}

// walk checks every existing component of path: each must be a directory or
// an allowed symlink, which is validated together with its own target.
// Missing components end the walk, unless mustExist is set. A symlink is
// allowed if it is listed as spelled in path or as spelled by alias. walk
// returns the greatest height of the allowed symlinks that path passes
// through and the path that path resolves to, with the missing components
// appended as written.
func (w *storeSymlinkWalker) walk(path string, alias storePathAlias, depth int, mustExist bool) (int, string, error) {
	absolute, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return 0, "", fmt.Errorf("make OSCORE store directory absolute: %w", err)
	}
	height := 0
	current := string(filepath.Separator)
	resolved := current
	components := strings.Split(strings.TrimPrefix(absolute, current), current)
	for i, component := range components {
		if component == "" {
			continue
		}
		current = filepath.Join(current, component)
		// #nosec G703 -- current is a cleaned prefix of the caller-selected store root.
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) && !mustExist {
			return height, filepath.Join(append([]string{resolved}, components[i:]...)...), nil
		}
		if err != nil {
			return 0, "", fmt.Errorf("lstat OSCORE store directory component %q: %w", current, err)
		}
		if !slices.Contains(w.directories, resolved) {
			w.directories = append(w.directories, resolved)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := w.walkSymlink(current, resolved, alias, info, depth)
			if err != nil {
				return 0, "", err
			}
			height = max(height, link.height)
			resolved = link.resolved
			continue
		}
		if !info.IsDir() {
			return 0, "", fmt.Errorf("OSCORE store path component %q is not a directory", current)
		}
		resolved = filepath.Join(resolved, component)
	}
	return height, resolved, nil
}

// walkSymlink checks that the symlink at path is allowed, as spelled in path
// or as spelled by alias, and validates it. parent is the resolved directory
// that the walk found it in.
func (w *storeSymlinkWalker) walkSymlink(
	path, parent string, alias storePathAlias, info os.FileInfo, depth int,
) (validatedStoreSymlink, error) {
	spelling, ok := alias.of(path)
	if !ok {
		spelling = path
	}
	if !isAllowedStoreSymlink(path, w.allowed) && !isAllowedStoreSymlink(spelling, w.allowed) {
		return validatedStoreSymlink{}, fmt.Errorf(
			"OSCORE store directory component %q is a symlink; list it in WithAllowedSymlinks to allow it", path)
	}
	return w.validateSymlink(path, spelling, parent, info, depth)
}

func isAllowedStoreSymlink(path string, allowedSymlinks []string) bool {
	cleaned := filepath.Clean(path)
	for _, allowed := range allowedSymlinks {
		if cleaned == allowed {
			return true
		}
	}
	return isAllowedUnixSystemSymlink(cleaned)
}

func isAllowedUnixSystemSymlink(path string) bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	switch filepath.Clean(path) {
	case "/var", "/tmp":
		return true
	default:
		return false
	}
}

// validateSymlink checks an allowed symlink, the directory that contains it
// and its target. The symlink must be owned by the current user or root, and
// every component of the resolved path of the directory that contains it must
// be trusted, so no other user can repoint, remove or recreate the symlink
// after its target was validated.
//
// The target is walked like the store path itself: every symlink it passes
// through must also be allowed and is validated the same way, so resolving
// the target never traverses a symlink that another user can repoint.
//
// The owner and the parent are checked every time the symlink is reached; its
// target is walked only the first time, with the spelling it was reached by
// then: the symlinks of the target are the same files whichever listed
// spelling lets them through. A symlink validated before is reused
// only if the chain it starts still fits within maxStoreSymlinkDepth at the
// current depth. spelling is the path of the symlink as the configuration
// spells it, which differs from path when path was reached through the
// relative target of another symlink.
func (w *storeSymlinkWalker) validateSymlink(
	path, spelling, parent string, info os.FileInfo, depth int,
) (validatedStoreSymlink, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return validatedStoreSymlink{}, fmt.Errorf("cannot determine owner of allowed OSCORE store symlink %q", path)
	}
	if stat.Uid != currentEUID() && stat.Uid != 0 {
		return validatedStoreSymlink{}, fmt.Errorf(
			"allowed OSCORE store symlink %q is not owned by the current user or root", path)
	}
	// Not the directory that path resolves to now: a component of path may have
	// been replaced by a symlink since the walk checked it.
	if _, err := validateTrustedStoreDirectoryChain(parent); err != nil {
		return validatedStoreSymlink{}, fmt.Errorf("validate parent of allowed OSCORE store symlink %q: %w", path, err)
	}
	id := storeSymlinkID{dev: statDevice(stat), ino: stat.Ino, parent: parent}
	if link, ok := w.validated[id]; ok {
		if depth+link.height > maxStoreSymlinkDepth {
			return validatedStoreSymlink{}, fmt.Errorf("too many levels of allowed OSCORE store symlinks at %q", path)
		}
		return link, nil
	}
	below, resolved, err := w.validateHops(path, spelling, parent, depth)
	if err != nil {
		return validatedStoreSymlink{}, err
	}
	if err := validateStoreSymlinkTarget(path, resolved); err != nil {
		return validatedStoreSymlink{}, err
	}
	link := validatedStoreSymlink{height: below + 1, resolved: resolved}
	w.validated[id] = link
	return link, nil
}

// statDevice returns the device of stat, whose type differs between
// platforms.
func statDevice(stat *syscall.Stat_t) uint64 {
	return deviceNumber(stat.Dev)
}

// deviceNumber converts a device number of any platform to uint64. A negative
// device number only needs to stay distinct, so sign extension is harmless.
func deviceNumber[T ~int32 | ~uint32 | ~uint64](dev T) uint64 {
	return uint64(dev)
}

// validateHops walks the target of an allowed symlink. A relative target is
// joined to parent, the resolved directory that contains the symlink, which
// is where the kernel resolves it: parent has no symlinks and every component
// of it is trusted, so leading ".." components of the target are resolved
// lexically exactly as the kernel resolves them, and the system symlinks that
// lead to parent, such as /home on ostree-based systems, are not walked again.
//
// A ".." component after any other component of the target is rejected: the
// lexical walk would remove the component before it, while the kernel
// resolves ".." against the target of that component if it is a symlink.
//
// The symlinks a relative target without leading ".." components passes
// through are also matched as spelled below the directory of spelling, the
// path the configuration uses for the symlink, so they may be listed as
// reached through the symlinks that lead to parent.
//
// It returns the greatest height of the allowed symlinks the target passes
// through and the path the target resolves to.
func (w *storeSymlinkWalker) validateHops(path, spelling, parent string, depth int) (int, string, error) {
	if depth >= maxStoreSymlinkDepth {
		return 0, "", fmt.Errorf("too many levels of allowed OSCORE store symlinks at %q", path)
	}
	target, err := os.Readlink(path)
	if err != nil {
		return 0, "", fmt.Errorf("read allowed OSCORE store symlink %q: %w", path, err)
	}
	if hasInnerParentComponent(target) {
		return 0, "", fmt.Errorf("allowed OSCORE store symlink %q has a target with a \"..\" component after another component", path)
	}
	var alias storePathAlias
	if !filepath.IsAbs(target) {
		if !hasLeadingParentComponent(filepath.Clean(target)) {
			alias = storePathAlias{base: parent, spelling: filepath.Dir(spelling)}
		}
		target = filepath.Join(parent, target)
	}
	return w.walk(target, alias, depth+1, true)
}

// hasLeadingParentComponent reports whether the cleaned relative path starts
// with a ".." component.
func hasLeadingParentComponent(path string) bool {
	return path == ".." || strings.HasPrefix(path, ".."+string(filepath.Separator))
}

// hasInnerParentComponent reports whether target has a ".." component that
// follows a component other than "." or "..".
func hasInnerParentComponent(target string) bool {
	leading := true
	for _, component := range strings.Split(filepath.ToSlash(target), "/") {
		switch component {
		case "", ".":
		case "..":
			if !leading {
				return true
			}
		default:
			leading = false
		}
	}
	return false
}

// validateStoreSymlinkTarget checks every component of the resolved target of
// an allowed symlink, including the target itself, which must be a directory.
// The target must resolve to walked, the path the walk of the target reached.
func validateStoreSymlinkTarget(path, walked string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("resolve allowed OSCORE store symlink %q: %w", path, err)
	}
	if resolved != walked {
		return fmt.Errorf("allowed OSCORE store symlink %q resolves to %q, not to the walked %q", path, resolved, walked)
	}
	if _, err := validateTrustedStoreDirectoryChain(resolved); err != nil {
		return fmt.Errorf("validate allowed OSCORE store symlink target: %w", err)
	}
	return nil
}

// validateTrustedStoreDirectoryChain checks every component of resolved, a
// path without symlinks, from the root directory down to and including
// resolved itself, with validateTrustedStoreDirectory. It returns the
// information of resolved recorded by the check.
func validateTrustedStoreDirectoryChain(resolved string) (os.FileInfo, error) {
	creds := currentCredentials()
	current := string(filepath.Separator)
	info, err := validateTrustedStoreDirectory(current, creds)
	if err != nil {
		return nil, fmt.Errorf("validate OSCORE store directory component %q: %w", current, err)
	}
	for _, component := range strings.Split(strings.TrimPrefix(resolved, current), current) {
		if component == "" {
			continue
		}
		current = filepath.Join(current, component)
		// #nosec G703 -- current is a cleaned component of a resolved store path.
		if info, err = validateTrustedStoreDirectory(current, creds); err != nil {
			return nil, fmt.Errorf("validate OSCORE store directory component %q: %w", current, err)
		}
	}
	return info, nil
}

func validateTrustedStoreDirectory(path string, creds processCredentials) (os.FileInfo, error) {
	// Lstat rather than Stat: path comes from EvalSymlinks, so a symlink here
	// means the component was swapped after resolution. This only detects a
	// swap that happened before the check; it cannot prevent one afterwards.
	// #nosec G703 -- path is a component of a path resolved by EvalSymlinks.
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%q became a symlink after resolution", path)
	}
	if err = checkTrustedDirectoryInfo(path, info, creds); err != nil {
		return nil, err
	}
	return info, nil
}

// validateStoreDirectoryParent checks the existing directory that missing
// store directories are created in. It returns the resolved path, every
// component of which must be trusted, and the identity the directory had when
// it was checked.
func validateStoreDirectoryParent(path string) (validatedStoreDirectory, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return validatedStoreDirectory{}, err
	}
	info, err := validateTrustedStoreDirectoryChain(resolved)
	if err != nil {
		return validatedStoreDirectory{}, err
	}
	return validatedStoreDirectory{path: resolved, info: info}, nil
}

// validateStoreDirectory checks the store directory after it has been created
// and returns its resolved path and the identity it had when it was checked.
// Every ancestor of the resolved path must be trusted, and the store directory
// itself must be private to the current user.
//
// It resolves symlinks without checking whether they are allowed: the caller
// must run validateStoreDirectoryPath on path first, which rejects every
// symlink that is not allowed.
func validateStoreDirectory(path string) (validatedStoreDirectory, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return validatedStoreDirectory{}, err
	}
	if _, err = validateTrustedStoreDirectoryChain(filepath.Dir(resolved)); err != nil {
		return validatedStoreDirectory{}, err
	}
	// #nosec G703 -- resolved is the caller-selected store root without symlinks.
	info, err := os.Lstat(resolved)
	if err != nil {
		return validatedStoreDirectory{}, err
	}
	if err = checkPrivateStoreDirectoryInfo(resolved, info); err != nil {
		return validatedStoreDirectory{}, err
	}
	return validatedStoreDirectory{path: resolved, info: info}, nil
}

// validateOpenedStoreDirectory checks that the guard holds the validated
// store directory open, that it is still private to the current user and
// that its ancestors are still trusted. A directory swapped in after
// validation and before os.OpenRoot is rejected.
func validateOpenedStoreDirectory(guard storeDirectoryGuard, validated validatedStoreDirectory) error {
	info, err := openedStoreDirectoryInfo(guard, validated)
	if err != nil {
		return err
	}
	if err = checkPrivateStoreDirectoryInfo(validated.path, info); err != nil {
		return err
	}
	_, err = validateTrustedStoreDirectoryChain(filepath.Dir(validated.path))
	return err
}

// validateOpenedStoreDirectoryParent checks that the guard holds the validated
// parent directory open and that it and its ancestors are still trusted.
func validateOpenedStoreDirectoryParent(guard storeDirectoryGuard, validated validatedStoreDirectory) error {
	info, err := openedStoreDirectoryInfo(guard, validated)
	if err != nil {
		return err
	}
	if err = checkTrustedDirectoryInfo(validated.path, info, currentCredentials()); err != nil {
		return err
	}
	_, err = validateTrustedStoreDirectoryChain(filepath.Dir(validated.path))
	return err
}

// openedStoreDirectoryInfo returns the information of the directory the guard
// holds open. The directory must be the one recorded by the validation, which
// rejects a directory swapped in before os.OpenRoot, and the one validated.path
// still names, which rejects a directory swapped in after it.
func openedStoreDirectoryInfo(guard storeDirectoryGuard, validated validatedStoreDirectory) (os.FileInfo, error) {
	rooted, ok := guard.(*unixStoreDirectoryGuard)
	if !ok {
		return nil, fmt.Errorf("unexpected OSCORE store directory guard for %q", validated.path)
	}
	if validated.info == nil {
		return nil, fmt.Errorf("OSCORE store directory %q has no recorded identity", validated.path)
	}
	openedInfo, err := rooted.root.Stat(".")
	if err != nil {
		return nil, fmt.Errorf("stat rooted OSCORE store directory: %w", err)
	}
	if !os.SameFile(openedInfo, validated.info) {
		return nil, fmt.Errorf("opened OSCORE store directory is not the validated directory %q", validated.path)
	}
	// #nosec G703 -- validated.path is a resolved path checked by the caller.
	currentInfo, err := os.Lstat(validated.path)
	if err != nil {
		return nil, fmt.Errorf("stat validated OSCORE store directory: %w", err)
	}
	if !os.SameFile(openedInfo, currentInfo) {
		return nil, fmt.Errorf("opened OSCORE store directory is not the validated directory %q", validated.path)
	}
	return openedInfo, nil
}

// checkCreatedStoreDirectoryInfo checks a directory created for a missing
// directory of the store path, possibly by another process first: the store
// directory must be private, and a directory above it must be trusted.
func checkCreatedStoreDirectoryInfo(path string, info os.FileInfo, store bool) error {
	if store {
		return checkPrivateStoreDirectoryInfo(path, info)
	}
	return checkTrustedDirectoryInfo(path, info, currentCredentials())
}

func checkPrivateStoreDirectoryInfo(path string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%q is a symlink", path)
	}
	owner, err := directoryOwner(path, info)
	if err != nil {
		return err
	}
	return checkPrivateStoreDirectory(path, owner.uid, info.Mode(), currentEUID())
}

func checkTrustedDirectoryInfo(path string, info os.FileInfo, creds processCredentials) error {
	owner, err := directoryOwner(path, info)
	if err != nil {
		return err
	}
	return checkTrustedDirectory(path, owner, info.Mode(), creds)
}

// fileOwner is the owning user and group of a file.
type fileOwner struct {
	uid uint32
	gid uint32
}

// processCredentials is the effective user and every group of the process.
// groupsErr is the error of looking up the supplementary groups, if any; gids
// then holds only the effective group, and a check that needs another group
// fails with groupsErr.
type processCredentials struct {
	euid      uint32
	gids      []uint32
	groupsErr error
}

func directoryOwner(path string, info os.FileInfo) (fileOwner, error) {
	if !info.IsDir() {
		return fileOwner{}, fmt.Errorf("%q is not a directory", path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileOwner{}, fmt.Errorf("cannot determine owner of %q", path)
	}
	return fileOwner{uid: stat.Uid, gid: stat.Gid}, nil
}

func currentEUID() uint32 {
	// #nosec G115 -- Unix effective user IDs are uint32.
	return uint32(os.Geteuid())
}

// currentCredentials returns the credentials of the process. A failure to
// look up the supplementary groups is kept in groupsErr, so it only matters
// for a directory whose trust depends on them.
func currentCredentials() processCredentials {
	groups, err := os.Getgroups()
	var groupsErr error
	if err != nil {
		groups = nil
		groupsErr = fmt.Errorf("get process groups: %w", err)
	}
	// Converting back to uint32 is lossless: os.Getgroups and os.Getegid
	// return each uint32 group ID as an int, which is negative on 32-bit
	// platforms for group IDs above math.MaxInt32.
	gids := make([]uint32, 0, 1+len(groups))
	// #nosec G115 -- Unix group IDs are uint32.
	gids = append(gids, uint32(os.Getegid()))
	for _, gid := range groups {
		// #nosec G115 -- Unix group IDs are uint32.
		gids = append(gids, uint32(gid))
	}
	slices.Sort(gids)
	return processCredentials{euid: currentEUID(), gids: slices.Compact(gids), groupsErr: groupsErr}
}

// checkTrustedDirectory is the trust rule for every ancestor of the store
// directory, from the root directory down:
//   - it must be owned by the current user or root;
//   - if it is world-writable, it must be sticky;
//   - if it is group-writable and not sticky, its group must be the effective
//     group or a supplementary group of the process.
//
// A sticky directory such as /tmp, /var/tmp or /dev/shm stops other users
// from renaming or removing entries they do not own, so they cannot swap the
// next component. Members of a group the process belongs to are in the same
// trust domain as the process, as with a Kubernetes fsGroup volume.
func checkTrustedDirectory(path string, owner fileOwner, mode os.FileMode, creds processCredentials) error {
	if owner.uid != creds.euid && owner.uid != 0 {
		return fmt.Errorf("directory %q is not owned by the current user or root", path)
	}
	if mode&os.ModeSticky != 0 {
		return nil
	}
	if mode.Perm()&0o002 != 0 {
		return fmt.Errorf("directory %q is world-writable without the sticky bit", path)
	}
	if mode.Perm()&0o020 != 0 && !slices.Contains(creds.gids, owner.gid) {
		if creds.groupsErr != nil {
			return fmt.Errorf("directory %q is group-writable, and the groups of the process are unknown: %w",
				path, creds.groupsErr)
		}
		return fmt.Errorf("directory %q is group-writable by a group the process is not in", path)
	}
	return nil
}

// checkPrivateStoreDirectory is the rule for the store directory itself: it
// must be owned by the current user and must not be group- or world-writable.
func checkPrivateStoreDirectory(path string, uid uint32, mode os.FileMode, euid uint32) error {
	if uid != euid {
		return fmt.Errorf("directory %q is not owned by the current user", path)
	}
	if mode.Perm()&0o022 != 0 {
		return fmt.Errorf("directory %q is group- or world-writable", path)
	}
	return nil
}

// unixStoreDirectoryGuard holds a directory open. path is the configured
// path of the directory, which must name the opened directory before every
// operation.
type unixStoreDirectoryGuard struct {
	path string
	root *os.Root
}

// newStoreDirectoryGuard opens the validated directory by its resolved path,
// so no symlink of configured is followed again, and keeps configured for the
// checks before every operation.
func newStoreDirectoryGuard(configured string, validated validatedStoreDirectory) (storeDirectoryGuard, error) {
	path := validated.path
	if path == "" {
		path = configured
	}
	runStoreDirectoryTestHook(beforeOpenStoreDirectory, path)
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("open rooted OSCORE store directory %q: %w", path, err)
	}
	return &unixStoreDirectoryGuard{path: configured, root: root}, nil
}

func (g *unixStoreDirectoryGuard) withOperation(action func() error) error {
	rootInfo, err := g.root.Stat(".")
	if err != nil {
		return fmt.Errorf("stat rooted OSCORE store directory: %w", err)
	}
	pathInfo, err := os.Stat(g.path)
	if err != nil {
		return fmt.Errorf("stat configured OSCORE store directory: %w", err)
	}
	if !os.SameFile(rootInfo, pathInfo) {
		return errors.New("configured OSCORE store directory no longer matches its rooted directory")
	}
	return action()
}

func (g *unixStoreDirectoryGuard) fileRoot() *os.Root {
	return g.root
}

func (g *unixStoreDirectoryGuard) Close() error {
	return g.root.Close()
}

func openFileNoFollow(path string, flags int, perm os.FileMode) (*os.File, error) {
	fd, err := syscall.Open(path, flags|syscall.O_NOFOLLOW, uint32(perm.Perm()))
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func openFileAtRoot(root *os.Root, path string, flags int, perm os.FileMode) (*os.File, error) {
	if path == "" || filepath.IsAbs(path) || filepath.Base(path) != path || path == "." || path == ".." {
		return nil, fmt.Errorf("invalid rooted OSCORE store file path %q", path)
	}
	return root.OpenFile(path, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm)
}

func replaceFileAtomically(source, destination string) error {
	// #nosec G703 -- both paths are generated inside the validated store directory.
	return os.Rename(source, destination)
}

func replaceFileAtomicallyAt(root *os.Root, _, source, destination string) error {
	if root != nil {
		return root.Rename(source, destination)
	}
	return replaceFileAtomically(source, destination)
}
