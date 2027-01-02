//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestNewHighWaterFileStoreRejectsWritableDirectory(t *testing.T) {
	dir := privateTempDir(t)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := newTestStore(t, dir, "writable-directory"); err == nil {
		t.Fatal("NewHighWaterFileStore accepted a group/world-writable directory")
	}
}

func TestNewHighWaterFileStoreRejectsSymlinkDirectoryComponent(t *testing.T) {
	root := privateTempDir(t)
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "alias")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	storePath := filepath.Join(link, "nested")
	if _, err := newTestStore(t, storePath, "symlink-component"); err == nil {
		t.Fatal("NewHighWaterFileStore accepted a directory path containing a symlink")
	}
	if _, err := os.Lstat(filepath.Join(target, "nested")); !os.IsNotExist(err) {
		t.Fatalf("symlink target child status = %v, want not exist", err)
	}
}

// requireTrustedTempDir fails the test with a clear message when an ancestor
// of dir does not pass the trust rule of the OSCORE file store, for example
// when TMPDIR points below a directory owned by another user. Every store in
// such a directory would be rejected, so the test cannot run.
func requireTrustedTempDir(t testing.TB, dir string) {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := validateTrustedStoreDirectoryChain(filepath.Dir(resolved)); err != nil {
		t.Fatalf("temporary directory %q is below a directory that the OSCORE file store does not trust; "+
			"set TMPDIR to a directory whose ancestors are owned by the current user or root and are "+
			"not writable by others, or the trust rule regressed: %v", dir, err)
	}
}

// resolvedPath returns path with every symlink resolved, as it appears in
// errors of the store.
func resolvedPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// requireErrorContains fails the test unless err is non-nil and its message
// contains every part.
func requireErrorContains(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want an error containing %q", parts)
	}
	for _, part := range parts {
		if !strings.Contains(err.Error(), part) {
			t.Fatalf("error = %v, want it to contain %q", err, part)
		}
	}
}

func TestValidateTrustedStoreDirectory(t *testing.T) {
	root := privateTempDir(t)
	sticky := filepath.Join(root, "sticky")
	if err := os.Mkdir(sticky, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sticky, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	writable := filepath.Join(root, "writable")
	if err := os.Mkdir(writable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(writable, 0o777); err != nil {
		t.Fatal(err)
	}
	groupWritable := filepath.Join(root, "group-writable")
	if err := os.Mkdir(groupWritable, 0o700); err != nil {
		t.Fatal(err)
	}
	// BSD systems inherit the group of the parent, so set it explicitly.
	if err := os.Chown(groupWritable, -1, os.Getegid()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(groupWritable, 0o770); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{name: "private", path: root},
		{name: "sticky writable", path: sticky},
		{name: "writable without sticky bit", path: writable, wantErr: true},
		{name: "group-writable by the process group", path: groupWritable},
		{name: "regular file", path: file, wantErr: true},
		{name: "symlink to trusted directory", path: link, wantErr: true},
		{name: "missing", path: filepath.Join(root, "missing"), wantErr: true},
	}
	creds := currentCredentials()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := validateTrustedStoreDirectory(tt.path, creds)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateTrustedStoreDirectory(%q) error = %v, wantErr %v", tt.path, err, tt.wantErr)
			}
		})
	}
}

func TestNewHighWaterFileStoreAllowsConfiguredTrustedSymlink(t *testing.T) {
	root := privateTempDir(t)
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "alias")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	store, err := newTestStore(t,
		filepath.Join(link, "nested"), "allowed-symlink", WithAllowedSymlinks(link),
	)
	if err != nil {
		t.Fatalf("NewHighWaterFileStore rejected configured trusted symlink: %v", err)
	}
	if _, err := os.Stat(store.dir); err != nil {
		t.Fatalf("store directory was not created through the allowed symlink: %v", err)
	}
}

func TestNewHighWaterFileStoreAllowsConfiguredSymlinkBelowStickyDirectory(t *testing.T) {
	root := privateTempDir(t)
	shared := filepath.Join(root, "shared")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(shared, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "alias")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	if _, err := newTestStore(t,
		filepath.Join(link, "nested"), "sticky-symlink-parent", WithAllowedSymlinks(link),
	); err != nil {
		t.Fatalf("NewHighWaterFileStore rejected an allowed symlink below a sticky directory: %v", err)
	}
}

func TestNewHighWaterFileStoreRejectsAllowedSymlinkWithWritableParent(t *testing.T) {
	root := privateTempDir(t)
	parent := filepath.Join(root, "writable-parent")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o777); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "alias")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	_, err := newTestStore(t,
		filepath.Join(link, "nested"), "writable-symlink-parent", WithAllowedSymlinks(link),
	)
	requireErrorContains(t, err, resolvedPath(t, parent), "world-writable without the sticky bit")
}

// makeAllowedSymlinkIn creates a private target directory and a symlink to it
// in a new directory of root with the given mode, and returns that directory
// and the symlink.
func makeAllowedSymlinkIn(t *testing.T, root string, mode os.FileMode) (parent, link string) {
	t.Helper()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	parent = filepath.Join(root, "link-parent")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	link = filepath.Join(parent, "alias")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	if err := os.Chmod(parent, mode); err != nil {
		t.Fatal(err)
	}
	return parent, link
}

func TestNewHighWaterFileStoreRejectsAllowedSymlinkInWritableDirectory(t *testing.T) {
	root := privateTempDir(t)
	parent, link := makeAllowedSymlinkIn(t, root, 0o777)
	_, err := newTestStore(t,
		filepath.Join(link, "nested"), "symlink-in-writable-directory", WithAllowedSymlinks(link),
	)
	requireErrorContains(t, err, "parent of allowed OSCORE store symlink",
		resolvedPath(t, parent), "world-writable without the sticky bit")
	if _, statErr := os.Lstat(filepath.Join(root, "target", "nested")); !os.IsNotExist(statErr) {
		t.Fatalf("symlink target child status = %v, want not exist", statErr)
	}
}

// The parent that is checked is the one the walk found the symlink in, also when
// it was replaced by a symlink to a trusted directory since.
func TestWalkSymlinkRejectsParentReplacedBySymlink(t *testing.T) {
	root := resolvedPath(t, privateTempDir(t))
	trusted, trustedLink := makeAllowedSymlinkIn(t, root, 0o700)
	info, err := os.Lstat(trustedLink)
	if err != nil {
		t.Fatal(err)
	}
	writable := filepath.Join(root, "writable")
	if err = os.Mkdir(writable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(writable, 0o777); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(writable, "parent")
	if err = os.Symlink(trusted, parent); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, filepath.Base(trustedLink))
	w := &storeSymlinkWalker{allowed: []string{link}, validated: make(map[storeSymlinkID]validatedStoreSymlink)}
	_, err = w.walkSymlink(link, parent, storePathAlias{}, info, 0)
	requireErrorContains(t, err, "parent of allowed OSCORE store symlink", writable, "world-writable without the sticky bit")
}

func TestNewHighWaterFileStoreRejectsAllowedSymlinkInGroupWritableDirectoryOfAnotherGroup(t *testing.T) {
	creds := currentCredentials()
	otherGID := uint32(54321)
	for slices.Contains(creds.gids, otherGID) {
		otherGID++
	}
	root := privateTempDir(t)
	parent, link := makeAllowedSymlinkIn(t, root, 0o770)
	if err := os.Chown(parent, -1, int(otherGID)); err != nil {
		t.Skipf("cannot change the group of a directory to one the process is not in: %v", err)
	}
	_, err := newTestStore(t,
		filepath.Join(link, "nested"), "symlink-in-foreign-group-directory", WithAllowedSymlinks(link),
	)
	requireErrorContains(t, err, "parent of allowed OSCORE store symlink",
		resolvedPath(t, parent), "group-writable by a group the process is not in")
}

func TestNewHighWaterFileStoreAllowsAllowedSymlinkInStickyDirectory(t *testing.T) {
	root := privateTempDir(t)
	_, link := makeAllowedSymlinkIn(t, root, 0o777|os.ModeSticky)
	if _, err := newTestStore(t,
		filepath.Join(link, "nested"), "symlink-in-sticky-directory", WithAllowedSymlinks(link),
	); err != nil {
		t.Fatalf("NewHighWaterFileStore rejected an allowed symlink in a sticky directory: %v", err)
	}
}

// makeSymlinkChain creates a private target directory, a symlink hop to it
// and an alias symlink to the hop, all directly in root.
func makeSymlinkChain(t *testing.T, root string) (hop, alias string) {
	t.Helper()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	hop = filepath.Join(root, "hop")
	if err := os.Symlink(target, hop); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	alias = filepath.Join(root, "alias")
	if err := os.Symlink(hop, alias); err != nil {
		t.Fatal(err)
	}
	return hop, alias
}

func TestNewHighWaterFileStoreRejectsAllowedSymlinkThroughUnallowedSymlink(t *testing.T) {
	root := privateTempDir(t)
	hop, alias := makeSymlinkChain(t, root)
	_, err := newTestStore(t,
		filepath.Join(alias, "nested"), "symlink-through-unallowed-hop", WithAllowedSymlinks(alias),
	)
	requireErrorContains(t, err, hop, "is a symlink")
	if _, statErr := os.Lstat(filepath.Join(root, "target", "nested")); !os.IsNotExist(statErr) {
		t.Fatalf("symlink target child status = %v, want not exist", statErr)
	}
}

func TestNewHighWaterFileStoreAllowsChainOfAllowedSymlinks(t *testing.T) {
	root := privateTempDir(t)
	hop, alias := makeSymlinkChain(t, root)
	if _, err := newTestStore(t,
		filepath.Join(alias, "nested"), "chain-of-allowed-symlinks", WithAllowedSymlinks(alias, hop),
	); err != nil {
		t.Fatalf("NewHighWaterFileStore rejected a chain of allowed symlinks: %v", err)
	}
}

// makeRelativeSymlink creates the private directory root/targetDir and a
// symlink root/linkPath with the relative target, and returns the symlink.
func makeRelativeSymlink(t *testing.T, root, targetDir, linkPath, target string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, targetDir), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, linkPath)
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	return link
}

func TestNewHighWaterFileStoreAllowsAllowedSymlinkWithRelativeTarget(t *testing.T) {
	const (
		alias  = "alias"
		target = "target"
	)
	tests := []struct {
		name      string
		targetDir string
		linkPath  string
		target    string
	}{
		{name: "sibling", targetDir: target, linkPath: alias, target: target},
		{name: "nested", targetDir: filepath.Join("sub", target), linkPath: alias, target: "sub/" + target},
		{name: "leading parent", targetDir: target, linkPath: filepath.Join("sub", alias), target: "../" + target},
		{name: "dot dot prefixed name", targetDir: dotDotData, linkPath: alias, target: dotDotData},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := privateTempDir(t)
			link := makeRelativeSymlink(t, root, tt.targetDir, tt.linkPath, tt.target)
			if _, err := newTestStore(t,
				filepath.Join(link, "nested"), "symlink-with-relative-target", WithAllowedSymlinks(link),
			); err != nil {
				t.Fatalf("NewHighWaterFileStore rejected an allowed symlink to %q: %v", tt.target, err)
			}
			if _, err := os.Stat(filepath.Join(root, tt.targetDir, "nested")); err != nil {
				t.Fatalf("store directory was not created in the symlink target: %v", err)
			}
		})
	}
}

// TestNewHighWaterFileStoreAllowsRelativeTargetSpelledThroughSymlink reaches
// shared through the relative target of inner, which sits behind the symlink
// hop. shared may be allowed as spelled through hop, like the store path, or
// as spelled in the resolved directory that contains it.
func TestNewHighWaterFileStoreAllowsRelativeTargetSpelledThroughSymlink(t *testing.T) {
	tests := []struct {
		name   string
		shared string
	}{
		{name: "through symlink", shared: filepath.Join("hop", "shared")},
		{name: "resolved", shared: filepath.Join("dir", "shared")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := resolvedPath(t, privateTempDir(t))
			for _, dir := range []string{filepath.Join(root, "dir"), filepath.Join(root, "target")} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			hop := filepath.Join(root, "hop")
			if err := os.Symlink(filepath.Join(root, "dir"), hop); err != nil {
				t.Skipf("directory symlinks are unavailable: %v", err)
			}
			if err := os.Symlink("shared", filepath.Join(root, "dir", "inner")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(root, "target"), filepath.Join(root, "dir", "shared")); err != nil {
				t.Fatal(err)
			}
			if _, err := newTestStore(t,
				filepath.Join(hop, "inner", "nested"), "relative-target-spelled-through-symlink",
				WithAllowedSymlinks(hop, filepath.Join(hop, "inner"), filepath.Join(root, tt.shared)),
			); err != nil {
				t.Fatalf("NewHighWaterFileStore rejected an allowed symlink: %v", err)
			}
			if _, err := os.Stat(filepath.Join(root, "target", "nested")); err != nil {
				t.Fatalf("store directory was not created in the symlink target: %v", err)
			}
		})
	}
}

func TestNewHighWaterFileStoreRejectsRelativeTargetThroughUnlistedSymlink(t *testing.T) {
	root := resolvedPath(t, privateTempDir(t))
	if err := os.Mkdir(filepath.Join(root, "target"), 0o700); err != nil {
		t.Fatal(err)
	}
	hop := makeRelativeSymlink(t, root, "dir", "hop", "dir")
	if err := os.Symlink("shared", filepath.Join(hop, "inner")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "target"), filepath.Join(hop, "shared")); err != nil {
		t.Fatal(err)
	}
	_, err := newTestStore(t,
		filepath.Join(hop, "inner", "nested"), "relative-target-through-unlisted-symlink",
		WithAllowedSymlinks(hop, filepath.Join(hop, "inner"), filepath.Join(hop, "other")),
	)
	requireErrorContains(t, err, filepath.Join(root, "dir", "shared"), "is a symlink")
}

func TestNewHighWaterFileStoreRejectsAllowedSymlinkWithInnerParentTarget(t *testing.T) {
	root := privateTempDir(t)
	if err := os.Mkdir(filepath.Join(root, "other"), 0o700); err != nil {
		t.Fatal(err)
	}
	alias := makeRelativeSymlink(t, root, "target", "alias", "other/../target")
	_, err := newTestStore(t,
		filepath.Join(alias, "nested"), "symlink-with-inner-parent-target", WithAllowedSymlinks(alias),
	)
	requireErrorContains(t, err, alias, `".." component after another component`)
}

func TestNewHighWaterFileStoreRejectsAllowedHopInWritableDirectory(t *testing.T) {
	root := privateTempDir(t)
	hopParent, hop := makeAllowedSymlinkIn(t, root, 0o777)
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(hop, alias); err != nil {
		t.Fatal(err)
	}
	_, err := newTestStore(t,
		filepath.Join(alias, "nested"), "hop-in-writable-directory", WithAllowedSymlinks(alias, hop),
	)
	requireErrorContains(t, err, "parent of allowed OSCORE store symlink", hop,
		resolvedPath(t, hopParent), "world-writable without the sticky bit")
}

func TestNewHighWaterFileStoreAllowsAllowedSymlinkReachedTwice(t *testing.T) {
	root := privateTempDir(t)
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(filepath.Join(target, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	hop := filepath.Join(root, "hop")
	if err := os.Symlink(target, hop); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	// The store path passes through hop, and so does the target of inner,
	// which is reached through hop; hop is validated only once.
	inner := filepath.Join(hop, "inner")
	if err := os.Symlink(filepath.Join(hop, "sub"), inner); err != nil {
		t.Fatal(err)
	}
	if _, err := newTestStore(t,
		filepath.Join(inner, "nested"), "symlink-reached-twice", WithAllowedSymlinks(hop, inner),
	); err != nil {
		t.Fatalf("NewHighWaterFileStore rejected an allowed symlink reached twice: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "sub", "nested")); err != nil {
		t.Fatalf("store directory was not created in the symlink target: %v", err)
	}
}

// makeLongSymlinkChain creates a private target directory and a chain of n
// symlinks in root that ends at it, and returns the symlinks, first to last.
// The chain is created in the resolved root, so it does not pass through a
// system symlink that leads to root, such as /var on darwin, which would add
// a hop to every link of the chain.
func makeLongSymlinkChain(t *testing.T, root string, n int) []string {
	t.Helper()
	root = resolvedPath(t, root)
	next := filepath.Join(root, "target")
	if err := os.Mkdir(next, 0o700); err != nil {
		t.Fatal(err)
	}
	links := make([]string, n)
	for i := n - 1; i >= 0; i-- {
		links[i] = filepath.Join(root, fmt.Sprintf("link%d", i))
		if err := os.Symlink(next, links[i]); err != nil {
			t.Skipf("directory symlinks are unavailable: %v", err)
		}
		next = links[i]
	}
	return links
}

func TestValidateStoreDirectoryPathSymlinkDepthLimit(t *testing.T) {
	root := privateTempDir(t)
	links := makeLongSymlinkChain(t, root, maxStoreSymlinkDepth+1)
	// The path ends at the first symlink: the kernel limit on symlinks in
	// one lookup, 32 on darwin, would otherwise reject a path below it.
	if _, err := validateStoreDirectoryPath(links[1], links[1:]); err != nil {
		t.Fatalf("validateStoreDirectoryPath rejected %d allowed symlinks: %v", maxStoreSymlinkDepth, err)
	}
	_, err := validateStoreDirectoryPath(links[0], links)
	requireErrorContains(t, err, "too many levels of allowed OSCORE store symlinks")
}

func TestValidateStoreDirectoryPathRejectsMemoizedSymlinkReusedTooDeep(t *testing.T) {
	root := privateTempDir(t)
	links := makeLongSymlinkChain(t, root, maxStoreSymlinkDepth+1)
	const middle = maxStoreSymlinkDepth / 2
	newWalker := func(t *testing.T) *storeSymlinkWalker {
		t.Helper()
		w := &storeSymlinkWalker{allowed: links, validated: make(map[storeSymlinkID]validatedStoreSymlink)}
		// Memoize links[middle], which starts a chain of
		// maxStoreSymlinkDepth+1-middle allowed symlinks.
		if _, _, err := w.walk(links[middle], storePathAlias{}, 0, true); err != nil {
			t.Fatalf("walk rejected %d allowed symlinks: %v", maxStoreSymlinkDepth+1-middle, err)
		}
		return w
	}
	// The chain from links[1] through the memoized links[middle] has
	// maxStoreSymlinkDepth allowed symlinks; the chain from links[0] has one
	// too many.
	if _, _, err := newWalker(t).walk(links[1], storePathAlias{}, 0, true); err != nil {
		t.Fatalf("walk rejected %d allowed symlinks through a memoized symlink: %v", maxStoreSymlinkDepth, err)
	}
	_, _, err := newWalker(t).walk(links[0], storePathAlias{}, 0, true)
	requireErrorContains(t, err, "too many levels of allowed OSCORE store symlinks", links[middle])
}

func TestValidateStoreDirectoryPathValidatesSymlinkReachedThroughTwoSymlinksOnce(t *testing.T) {
	root := privateTempDir(t)
	dir := filepath.Join(root, "dir")
	target := filepath.Join(root, "target")
	for _, d := range []string{dir, target} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	shared := filepath.Join(dir, "shared")
	if err := os.Symlink(target, shared); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	sharedInfo, lstatErr := os.Lstat(shared)
	if lstatErr != nil {
		t.Fatal(lstatErr)
	}
	sharedStat, ok := sharedInfo.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("unexpected stat type %T", sharedInfo.Sys())
	}
	first := filepath.Join(root, "first")
	second := filepath.Join(root, "second")
	for _, link := range []string{first, second} {
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
	}
	viaFirst := filepath.Join(first, "shared")
	viaSecond := filepath.Join(second, "shared")
	allowed := []string{first, second, viaFirst, viaSecond}
	w := &storeSymlinkWalker{allowed: allowed, validated: make(map[storeSymlinkID]validatedStoreSymlink)}
	if _, _, err := w.walk(viaFirst, storePathAlias{}, 0, true); err != nil {
		t.Fatal(err)
	}
	// A target that is no longer trusted shows whether the target of shared
	// is walked again when shared is reached through second.
	if err := os.Chmod(target, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.walk(viaSecond, storePathAlias{}, 0, true); err != nil {
		t.Fatalf("walk validated the shared symlink again: %v", err)
	}
	sharedEntries := 0
	for id := range w.validated {
		if id.dev == statDevice(sharedStat) && id.ino == sharedStat.Ino {
			sharedEntries++
		}
	}
	if sharedEntries != 1 {
		t.Fatalf("walk memoized the shared symlink %d times, want once: %v", sharedEntries, w.validated)
	}
	_, err := validateStoreDirectoryPath(viaSecond, allowed)
	requireErrorContains(t, err, "world-writable")
}

func TestNewHighWaterFileStoreRejectsCycleOfAllowedSymlinks(t *testing.T) {
	root := privateTempDir(t)
	first := filepath.Join(root, "first")
	second := filepath.Join(root, "second")
	if err := os.Symlink(second, first); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	if err := os.Symlink(first, second); err != nil {
		t.Fatal(err)
	}
	_, err := newTestStore(t,
		filepath.Join(first, "nested"), "cycle-of-allowed-symlinks", WithAllowedSymlinks(first, second),
	)
	requireErrorContains(t, err, "too many levels of allowed OSCORE store symlinks")
}

func TestHighWaterFileStoreRejectsReplacedDirectoryBeforeOperation(t *testing.T) {
	root := privateTempDir(t)
	dir := filepath.Join(root, "store")
	outside := filepath.Join(root, "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := NewHighWaterFileStore(dir, "rooted-directory-replacement")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := store.Close(); closeErr != nil {
			t.Errorf("close rooted store: %v", closeErr)
		}
	})
	if _, reserveErr := store.Reserve(); reserveErr != nil {
		t.Fatal(reserveErr)
	}

	moved := filepath.Join(root, "moved")
	if renameErr := os.Rename(dir, moved); renameErr != nil {
		t.Fatal(renameErr)
	}
	err = os.Symlink(outside, dir)
	if err != nil {
		t.Fatal(err)
	}
	err = store.SaveHighWater(1)
	if err == nil {
		t.Fatal("store operation succeeded after its directory was replaced")
	}
	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("replacement directory received store files: %v", entries)
	}
}

func TestRootedStoreDirectoryCreationIgnoresReplacedParent(t *testing.T) {
	rootDir := privateTempDir(t)
	parent := filepath.Join(rootDir, "parent")
	outside := filepath.Join(rootDir, "outside")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	moved := filepath.Join(rootDir, "moved")
	if err := os.Rename(parent, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, parent); err != nil {
		t.Fatal(err)
	}
	if err := createStoreDirectoryAt(root, parent, []string{filepath.Join(parent, "child")}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(moved, "child")); err != nil || !info.IsDir() {
		t.Fatalf("child under retained root = %v, %v", info, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "child")); !os.IsNotExist(err) {
		t.Fatalf("replacement parent received a child directory: %v", err)
	}
}

func TestHighWaterFileStoreCloseReleasesRoot(t *testing.T) {
	store, err := NewHighWaterFileStore(privateTempDir(t), "close-rooted-store")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reserve(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reserve(); err == nil {
		t.Fatal("closed store allowed another reservation")
	}
	if err := store.SaveHighWater(1); err == nil {
		t.Fatal("closed store allowed a high-water update")
	}
}

func TestNewHighWaterFileStoreRejectsConfiguredSymlinkToForeignOwner(t *testing.T) {
	root := privateTempDir(t)
	target := filepath.Join(root, "foreign")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	// 0o755 is trusted by mode, so only the owner can cause the rejection.
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Chown(target, os.Geteuid()+1, -1); err != nil {
		t.Skipf("cannot change directory owner for test: %v", err)
	}
	link := filepath.Join(root, "alias")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	_, err := newTestStore(t,
		filepath.Join(link, "nested"), "foreign-symlink", WithAllowedSymlinks(link),
	)
	requireErrorContains(t, err, resolvedPath(t, target), "not owned by the current user or root")
}

func TestHighWaterFileStoreRejectsSymlinkLock(t *testing.T) {
	dir := privateTempDir(t)
	store, storeErr := NewHighWaterFileStore(dir, "symlink-lock")
	if storeErr != nil {
		t.Fatal(storeErr)
	}
	target := filepath.Join(dir, "lock-target")
	if writeErr := os.WriteFile(target, []byte("unchanged"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if linkErr := os.Symlink(target, store.sequenceLock); linkErr != nil {
		t.Fatal(linkErr)
	}
	if _, reserveErr := store.Reserve(); reserveErr == nil {
		t.Fatal("Reserve followed a symlink lock")
	}
	got, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != "unchanged" {
		t.Fatalf("lock target contents = %q, want unchanged", got)
	}
}

func TestHighWaterFileStoreRejectsSymlinkStateFile(t *testing.T) {
	dir := privateTempDir(t)
	store, storeErr := NewHighWaterFileStore(dir, "symlink-state")
	if storeErr != nil {
		t.Fatal(storeErr)
	}
	target := filepath.Join(dir, "state-target")
	if writeErr := os.WriteFile(target, []byte(`{"version":1,"next":0}`), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if linkErr := os.Symlink(target, store.sequencePath); linkErr != nil {
		t.Fatal(linkErr)
	}
	if _, reserveErr := store.Reserve(); reserveErr == nil {
		t.Fatal("Reserve followed a symlink state file")
	}
}

func TestOpenFileAtRootRejectsSymlink(t *testing.T) {
	dir := privateTempDir(t)
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "state")); err != nil {
		t.Skipf("file symlinks are unavailable: %v", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, openErr := openFileAtRoot(root, "state", os.O_RDONLY, 0); openErr == nil {
		t.Fatal("openFileAtRoot followed a symlink")
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "unchanged" {
		t.Fatalf("symlink target contents = %q, want unchanged", got)
	}
}

func TestCheckTrustedDirectory(t *testing.T) {
	const euid, otherUID = 1000, 1001
	const egid, supplementaryGID, otherGID = 100, 200, 300
	creds := processCredentials{euid: euid, gids: []uint32{egid, supplementaryGID}}
	tests := []struct {
		name    string
		owner   fileOwner
		mode    os.FileMode
		wantErr string
	}{
		{name: "owned by current user", owner: fileOwner{uid: euid, gid: otherGID}, mode: 0o755},
		{name: "owned by root", owner: fileOwner{uid: 0, gid: 0}, mode: 0o755},
		{name: "owned by another user", owner: fileOwner{uid: otherUID, gid: egid}, mode: 0o755, wantErr: "not owned"},
		{name: "owned by another user and sticky", owner: fileOwner{uid: otherUID}, mode: 0o777 | os.ModeSticky, wantErr: "not owned"},
		{name: "sticky world-writable owned by root", owner: fileOwner{uid: 0, gid: otherGID}, mode: 0o777 | os.ModeSticky},
		{name: "sticky group-writable by another group", owner: fileOwner{uid: euid, gid: otherGID}, mode: 0o775 | os.ModeSticky},
		{name: "world-writable without sticky bit", owner: fileOwner{uid: 0, gid: egid}, mode: 0o777, wantErr: "world-writable"},
		{name: "world-writable only without sticky bit", owner: fileOwner{uid: euid, gid: egid}, mode: 0o757, wantErr: "world-writable"},
		{name: "group-writable by effective group", owner: fileOwner{uid: 0, gid: egid}, mode: 0o775},
		{name: "group-writable setgid by supplementary group", owner: fileOwner{uid: euid, gid: supplementaryGID}, mode: 0o775 | os.ModeSetgid},
		{name: "group-writable by another group", owner: fileOwner{uid: euid, gid: otherGID}, mode: 0o775, wantErr: "group-writable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkTrustedDirectory("/dir", tt.owner, os.ModeDir|tt.mode, creds)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("checkTrustedDirectory(%+v, %v) error = %v, want nil", tt.owner, tt.mode, err)
				}
				return
			}
			requireErrorContains(t, err, `"/dir"`, tt.wantErr)
		})
	}
}

// TestCheckTrustedDirectoryWithUnknownGroups checks that a failed lookup of
// the supplementary groups matters only for a directory whose trust depends
// on them.
func TestCheckTrustedDirectoryWithUnknownGroups(t *testing.T) {
	const euid, egid, otherGID = 1000, 100, 300
	groupsErr := errors.New("groups unavailable")
	creds := processCredentials{euid: euid, gids: []uint32{egid}, groupsErr: groupsErr}
	for _, tt := range []struct {
		name  string
		owner fileOwner
		mode  os.FileMode
	}{
		{name: "not group-writable", owner: fileOwner{uid: euid, gid: otherGID}, mode: 0o755},
		{name: "sticky", owner: fileOwner{uid: 0, gid: otherGID}, mode: 0o777 | os.ModeSticky},
		{name: "group-writable by effective group", owner: fileOwner{uid: euid, gid: egid}, mode: 0o775},
	} {
		if err := checkTrustedDirectory("/dir", tt.owner, os.ModeDir|tt.mode, creds); err != nil {
			t.Errorf("%s: checkTrustedDirectory error = %v, want nil", tt.name, err)
		}
	}
	err := checkTrustedDirectory("/dir", fileOwner{uid: euid, gid: otherGID}, os.ModeDir|0o775, creds)
	if !errors.Is(err, groupsErr) {
		t.Fatalf("checkTrustedDirectory error = %v, want %v", err, groupsErr)
	}
}

func TestCheckPrivateStoreDirectory(t *testing.T) {
	const euid, other = 1000, 1001
	tests := []struct {
		name    string
		uid     uint32
		mode    os.FileMode
		wantErr bool
	}{
		{name: "private", uid: euid, mode: 0o700},
		{name: "readable by others", uid: euid, mode: 0o755},
		{name: "owned by root", uid: 0, mode: 0o700, wantErr: true},
		{name: "owned by another user", uid: other, mode: 0o700, wantErr: true},
		{name: "group-writable", uid: euid, mode: 0o770, wantErr: true},
		{name: "sticky world-writable", uid: euid, mode: 0o777 | os.ModeSticky, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkPrivateStoreDirectory("/dir", tt.uid, os.ModeDir|tt.mode, euid)
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkPrivateStoreDirectory(uid %d, mode %v) error = %v, wantErr %v", tt.uid, tt.mode, err, tt.wantErr)
			}
		})
	}
}

// makeForeignDirectoryBelowSticky creates root/shared, a sticky world-writable
// directory, and root/shared/foreign, a directory with mode 0755 owned by
// another user, so only its owner makes it untrusted. It skips the test when
// it cannot change the owner.
func makeForeignDirectoryBelowSticky(t *testing.T, root string) (shared, foreign string) {
	t.Helper()
	shared = filepath.Join(root, "shared")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	foreign = filepath.Join(shared, "foreign")
	if err := os.Mkdir(foreign, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(foreign, os.Geteuid()+1, -1); err != nil {
		t.Skipf("cannot create a directory owned by another user: %v", err)
	}
	return shared, foreign
}

func TestNewHighWaterFileStoreRejectsForeignDirectoryBelowSticky(t *testing.T) {
	root := privateTempDir(t)
	_, foreign := makeForeignDirectoryBelowSticky(t, root)
	storeDir := filepath.Join(foreign, "a", "b")
	_, err := newTestStore(t, storeDir, "foreign-below-sticky")
	requireErrorContains(t, err, resolvedPath(t, foreign), "not owned by the current user or root")
	if _, statErr := os.Lstat(filepath.Join(foreign, "a")); !os.IsNotExist(statErr) {
		t.Fatalf("directory below an untrusted parent status = %v, want not exist", statErr)
	}
}

func TestNewHighWaterFileStoreRejectsForeignDirectoryBelowAllowedSymlink(t *testing.T) {
	root := privateTempDir(t)
	shared, foreign := makeForeignDirectoryBelowSticky(t, root)
	link := filepath.Join(root, "alias")
	if err := os.Symlink(shared, link); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	storeDir := filepath.Join(link, "foreign", "a", "b")
	_, err := newTestStore(t, storeDir, "foreign-below-symlink", WithAllowedSymlinks(link))
	requireErrorContains(t, err, resolvedPath(t, foreign), "not owned by the current user or root")
}

func TestNewHighWaterFileStoreRejectsAllowedSymlinkOwnedByAnotherUser(t *testing.T) {
	root := privateTempDir(t)
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "alias")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	if err := os.Lchown(link, os.Geteuid()+1, -1); err != nil {
		t.Skipf("cannot create a symlink owned by another user: %v", err)
	}
	_, err := newTestStore(t, filepath.Join(link, "nested"), "foreign-symlink-owner", WithAllowedSymlinks(link))
	requireErrorContains(t, err, link, "not owned by the current user or root")
}

func TestNewHighWaterFileStoreCreatesNothingBelowUntrustedParent(t *testing.T) {
	root := privateTempDir(t)
	parent := filepath.Join(root, "writable")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o777); err != nil {
		t.Fatal(err)
	}
	_, err := newTestStore(t, filepath.Join(parent, "a", "b"), "untrusted-parent")
	requireErrorContains(t, err, resolvedPath(t, parent), "world-writable without the sticky bit")
	if _, statErr := os.Lstat(filepath.Join(parent, "a")); !os.IsNotExist(statErr) {
		t.Fatalf("directory below an untrusted parent status = %v, want not exist", statErr)
	}
}

func TestNewHighWaterFileStoreAllowsGroupWritableAncestorOfProcessGroup(t *testing.T) {
	root := privateTempDir(t)
	shared := filepath.Join(root, "group-volume")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(shared, -1, os.Getegid()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o775|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	store, err := NewHighWaterFileStore(filepath.Join(shared, "store"), "group-volume")
	if err != nil {
		t.Fatalf("NewHighWaterFileStore rejected a group-writable ancestor of the process group: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestNewHighWaterFileStoreRejectsGroupWritableAncestorOfAnotherGroup(t *testing.T) {
	root := privateTempDir(t)
	shared := filepath.Join(root, "group-volume")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	creds := currentCredentials()
	otherGID := uint32(54321)
	for slices.Contains(creds.gids, otherGID) {
		otherGID++
	}
	if err := os.Chown(shared, -1, int(otherGID)); err != nil {
		t.Skipf("cannot change the group of a directory to one the process is not in: %v", err)
	}
	if err := os.Chmod(shared, 0o775); err != nil {
		t.Fatal(err)
	}
	_, err := newTestStore(t, filepath.Join(shared, "store"), "foreign-group-volume")
	requireErrorContains(t, err, resolvedPath(t, shared), "group-writable by a group the process is not in")
}

func TestValidateOpenedStoreDirectory(t *testing.T) {
	t.Run("private", func(t *testing.T) {
		dir := resolvedPath(t, privateTempDir(t))
		validated := validatedTestDirectory(t, dir)
		guard := openTestStoreDirectoryGuard(t, dir)
		if err := validateOpenedStoreDirectory(guard, validated); err != nil {
			t.Fatalf("validateOpenedStoreDirectory rejected a private directory: %v", err)
		}
	})
	t.Run("writable after opening", func(t *testing.T) {
		dir := resolvedPath(t, privateTempDir(t))
		validated := validatedTestDirectory(t, dir)
		guard := openTestStoreDirectoryGuard(t, dir)
		if err := os.Chmod(dir, 0o777); err != nil {
			t.Fatal(err)
		}
		requireErrorContains(t, validateOpenedStoreDirectory(guard, validated), "group- or world-writable")
	})
	t.Run("replaced after opening", func(t *testing.T) {
		root := resolvedPath(t, privateTempDir(t))
		dir := filepath.Join(root, "store")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		validated := validatedTestDirectory(t, dir)
		guard := openTestStoreDirectoryGuard(t, dir)
		// The replacement is private too: only the identity check rejects it.
		replaceTestDirectory(t, dir)
		requireErrorContains(t, validateOpenedStoreDirectory(guard, validated), "not the validated directory")
	})
	t.Run("replaced before opening", func(t *testing.T) {
		root := resolvedPath(t, privateTempDir(t))
		dir := filepath.Join(root, "store")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		validated := validatedTestDirectory(t, dir)
		replaceTestDirectory(t, dir)
		guard := openTestStoreDirectoryGuard(t, dir)
		requireErrorContains(t, validateOpenedStoreDirectory(guard, validated), "not the validated directory")
	})
}

func TestValidateOpenedStoreDirectoryParentRejectsReplacedParent(t *testing.T) {
	root := resolvedPath(t, privateTempDir(t))
	parent := filepath.Join(root, "parent")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	validated := validatedTestDirectory(t, parent)
	guard := openTestStoreDirectoryGuard(t, parent)
	if err := validateOpenedStoreDirectoryParent(guard, validated); err != nil {
		t.Fatalf("validateOpenedStoreDirectoryParent rejected a trusted parent: %v", err)
	}
	replaceTestDirectory(t, parent)
	requireErrorContains(t, validateOpenedStoreDirectoryParent(guard, validated), "not the validated directory")
}

func TestValidateOpenedStoreDirectoryParentRejectsParentReplacedBeforeOpening(t *testing.T) {
	root := resolvedPath(t, privateTempDir(t))
	parent := filepath.Join(root, "parent")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	validated := validatedTestDirectory(t, parent)
	replaceTestDirectory(t, parent)
	guard := openTestStoreDirectoryGuard(t, parent)
	requireErrorContains(t, validateOpenedStoreDirectoryParent(guard, validated), "not the validated directory")
}

// TestNewHighWaterFileStoreRejectsDirectoryReplacedBeforeOpening replaces the
// parent the store directory is created in, or the created store directory,
// with another private directory after it was validated and before its guard
// is opened.
func TestNewHighWaterFileStoreRejectsDirectoryReplacedBeforeOpening(t *testing.T) {
	tests := []struct {
		name     string
		replaced string
	}{
		{name: "parent", replaced: "parent"},
		{name: storeDirectoryCase, replaced: filepath.Join("parent", "store")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := resolvedPath(t, privateTempDir(t))
			if err := os.Mkdir(filepath.Join(root, "parent"), 0o700); err != nil {
				t.Fatal(err)
			}
			replaced := filepath.Join(root, tt.replaced)
			swapped := false
			setStoreDirectoryTestHook(t, func(stage storeDirectoryTestStage, path string) {
				if stage == beforeOpenStoreDirectory && path == replaced && !swapped {
					swapped = true
					replaceTestDirectory(t, path)
				}
			})
			_, err := newTestStore(t, filepath.Join(root, "parent", "store"), "replaced-before-opening")
			if !swapped {
				t.Fatalf("the guard of %q was never opened", replaced)
			}
			requireErrorContains(t, err, "not the validated directory")
		})
	}
}

// validatedTestDirectory records dir as validateStoreDirectory and
// validateStoreDirectoryParent do.
func validatedTestDirectory(t *testing.T, dir string) validatedStoreDirectory {
	t.Helper()
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	return validatedStoreDirectory{path: dir, info: info}
}

// replaceTestDirectory moves dir aside and creates another private directory
// at its path.
func replaceTestDirectory(t *testing.T, dir string) {
	t.Helper()
	if err := os.Rename(dir, dir+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
}

func openTestStoreDirectoryGuard(t *testing.T, dir string) storeDirectoryGuard {
	t.Helper()
	guard, err := newStoreDirectoryGuard(dir, validatedStoreDirectory{path: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeStoreDirectoryGuard(guard) })
	return guard
}

// TestNewHighWaterFileStoreRejectsSymlinkSwappedInAfterWalk replaces a
// directory of the store path with a symlink that is not allowed, to another
// private directory, after the path was walked and before the directory it
// names is validated: before the missing store directory is created in its
// parent, or before the existing store directory is opened.
func TestNewHighWaterFileStoreRejectsSymlinkSwappedInAfterWalk(t *testing.T) {
	tests := []struct {
		name        string
		storeExists bool
	}{
		{name: parentBeforeCreationCase},
		{name: storeDirectoryCase, storeExists: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := resolvedPath(t, privateTempDir(t))
			swappedDir := filepath.Join(root, "dir")
			other := filepath.Join(root, "other")
			storePath := filepath.Join(swappedDir, "store")
			for _, dir := range []string{swappedDir, other} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if !tt.storeExists {
					continue
				}
				if err := os.Mkdir(filepath.Join(dir, "store"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			hooked := storePath
			if !tt.storeExists {
				hooked = swappedDir
			}
			swapped := false
			setStoreDirectoryTestHook(t, func(stage storeDirectoryTestStage, configured string) {
				if stage != beforeValidateStoreDirectory || configured != hooked || swapped {
					return
				}
				swapped = true
				if err := os.Rename(swappedDir, swappedDir+".moved"); err != nil {
					t.Error(err)
				}
				if err := os.Symlink(other, swappedDir); err != nil {
					t.Error(err)
				}
			})
			_, err := newTestStore(t, storePath, "symlink-swapped-in-after-walk")
			if !swapped {
				t.Fatalf("%q was never validated", hooked)
			}
			requireErrorContains(t, err, "not to the walked directory")
			// Nothing may be created in the swapped-in directory.
			untouched := other
			if tt.storeExists {
				untouched = filepath.Join(other, "store")
			}
			entries, err := os.ReadDir(untouched)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Fatalf("swapped-in directory %q has entries %v, want none", untouched, entries)
			}
		})
	}
}

// newTestStore creates a store like NewHighWaterFileStore and closes it when
// the test ends.
func newTestStore(t *testing.T, dir, id string, options ...HighWaterFileStoreOption) (*HighWaterFileStore, error) {
	t.Helper()
	store, err := NewHighWaterFileStore(dir, id, options...)
	if err == nil {
		t.Cleanup(func() { _ = store.Close() })
	}
	return store, err
}

// Names of the subtests that change the store directory or the parent it is
// created in.
const (
	storeDirectoryCase       = "store directory"
	parentBeforeCreationCase = "parent before creation"
)

// dotDotData is a name that starts with ".." but is not "..".
const dotDotData = "..data"

func TestHasInnerParentComponent(t *testing.T) {
	tests := []struct {
		target string
		want   bool
	}{
		{target: "name"},
		{target: "../target"},
		{target: "../../target"},
		{target: "./../target"},
		{target: "/../target"},
		{target: dotDotData},
		{target: "a/..data"},
		{target: "a/..", want: true},
		{target: "a/./..", want: true},
		{target: "../a/../b", want: true},
		{target: "/a/../b", want: true},
	}
	for _, tt := range tests {
		if got := hasInnerParentComponent(tt.target); got != tt.want {
			t.Errorf("hasInnerParentComponent(%q) = %v, want %v", tt.target, got, tt.want)
		}
	}
}

func TestHasLeadingParentComponent(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{path: "..", want: true},
		{path: "../target", want: true},
		{path: "../../target", want: true},
		{path: dotDotData},
		{path: "target/.."},
		{path: "."},
		{path: "name"},
	}
	for _, tt := range tests {
		if got := hasLeadingParentComponent(tt.path); got != tt.want {
			t.Errorf("hasLeadingParentComponent(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}

func TestStorePathAliasOf(t *testing.T) {
	alias := storePathAlias{base: "/r/dir", spelling: "/r/hop"}
	tests := []struct {
		alias  storePathAlias
		path   string
		want   string
		wantOK bool
	}{
		{alias: alias, path: "/r/dir/shared", want: "/r/hop/shared", wantOK: true},
		{alias: alias, path: "/r/dir/a/b", want: "/r/hop/a/b", wantOK: true},
		{alias: alias, path: "/r/dir/..data", want: "/r/hop/..data", wantOK: true},
		{alias: alias, path: "/r/dir"},
		{alias: alias, path: "/r/dirx/shared"},
		{alias: alias, path: "/r/other"},
		{alias: storePathAlias{base: "/", spelling: "/r/hop"}, path: "/a", want: "/r/hop/a", wantOK: true},
		{path: "/r/dir/shared"},
	}
	for _, tt := range tests {
		got, ok := tt.alias.of(tt.path)
		if got != tt.want || ok != tt.wantOK {
			t.Errorf("%+v.of(%q) = %q, %v, want %q, %v", tt.alias, tt.path, got, ok, tt.want, tt.wantOK)
		}
	}
}

// TestNewHighWaterFileStoreResolvesHardLinkedSymlinkInItsOwnDirectory reaches
// one relative symlink through two hard links in different directories. The
// target of each is resolved in the directory of that hard link, also after
// the other hard link was validated.
func TestNewHighWaterFileStoreResolvesHardLinkedSymlinkInItsOwnDirectory(t *testing.T) {
	root := resolvedPath(t, privateTempDir(t))
	for _, dir := range []string{"d1/t", "d2/t"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	first := filepath.Join(root, "d1", "link")
	if err := os.Symlink("t", first); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	second := filepath.Join(root, "d2", "link")
	if err := os.Link(first, second); err != nil {
		t.Skipf("hard links are unavailable: %v", err)
	}
	if info, err := os.Lstat(second); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Skipf("the hard link does not link the symlink itself: %v", err)
	}
	via := filepath.Join(root, "d1", "t", "via")
	if err := os.Symlink(second, via); err != nil {
		t.Fatal(err)
	}
	if _, err := newTestStore(t,
		filepath.Join(first, "via", "store"), "hard-linked-symlink",
		WithAllowedSymlinks(first, filepath.Join(first, "via"), second),
	); err != nil {
		t.Fatalf("NewHighWaterFileStore rejected a hard-linked symlink: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "d2", "t", "store")); err != nil {
		t.Fatalf("store directory was not created in the target of the second hard link: %v", err)
	}
}

func TestNewHighWaterFileStoreSelfReferencingSymlink(t *testing.T) {
	t.Run("to its own directory", func(t *testing.T) {
		root := resolvedPath(t, privateTempDir(t))
		link := filepath.Join(root, "self")
		if err := os.Symlink(".", link); err != nil {
			t.Skipf("directory symlinks are unavailable: %v", err)
		}
		if _, err := newTestStore(t,
			filepath.Join(link, "store"), "symlink-to-own-directory", WithAllowedSymlinks(link),
		); err != nil {
			t.Fatalf("NewHighWaterFileStore rejected a symlink to its own directory: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "store")); err != nil {
			t.Fatalf("store directory was not created in the symlink target: %v", err)
		}
	})
	t.Run("to itself", func(t *testing.T) {
		root := resolvedPath(t, privateTempDir(t))
		link := filepath.Join(root, "loop")
		if err := os.Symlink("loop", link); err != nil {
			t.Skipf("directory symlinks are unavailable: %v", err)
		}
		_, err := newTestStore(t, filepath.Join(link, "store"), "symlink-to-itself", WithAllowedSymlinks(link))
		requireErrorContains(t, err, "too many levels of allowed OSCORE store symlinks")
	})
}

func TestNewHighWaterFileStoreRelativeDirectoryAndAllowedSymlinks(t *testing.T) {
	tests := []struct {
		name    string
		allowed func(root string) string
	}{
		{name: "relative allowed symlink", allowed: func(string) string { return "./link/" }},
		{name: "absolute allowed symlink", allowed: func(root string) string { return filepath.Join(root, "link") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := resolvedPath(t, privateTempDir(t))
			if err := os.Mkdir(filepath.Join(root, "target"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("target", filepath.Join(root, "link")); err != nil {
				t.Skipf("directory symlinks are unavailable: %v", err)
			}
			t.Chdir(root)
			if _, err := newTestStore(t,
				"link/store", "relative-directory", WithAllowedSymlinks(tt.allowed(root)),
			); err != nil {
				t.Fatalf("NewHighWaterFileStore rejected a relative store directory: %v", err)
			}
			if _, err := os.Stat(filepath.Join(root, "target", "store")); err != nil {
				t.Fatalf("store directory was not created in the symlink target: %v", err)
			}
		})
	}
}

// TestNewHighWaterFileStoreReopensExistingStore reopens a store whose
// directory exists: only the store directory itself is opened. A store
// directory that became group-writable, as a Kubernetes fsGroup volume with
// fsGroupChangePolicy Always makes it on every mount, is rejected.
func TestNewHighWaterFileStoreReopensExistingStore(t *testing.T) {
	dir := filepath.Join(resolvedPath(t, privateTempDir(t)), "store")
	store, err := NewHighWaterFileStore(dir, "reopen")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Reserve(); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	var opened []string
	setStoreDirectoryTestHook(t, func(stage storeDirectoryTestStage, path string) {
		if stage == beforeOpenStoreDirectory {
			opened = append(opened, path)
		}
	})
	if _, err = newTestStore(t, dir, "reopen"); err != nil {
		t.Fatalf("NewHighWaterFileStore rejected an existing store directory: %v", err)
	}
	if !slices.Equal(opened, []string{dir}) {
		t.Fatalf("opened directories = %q, want only the store directory %q", opened, dir)
	}
	// The group-writable mode alone makes the store directory invalid; a
	// setgid bit, which fsGroup also sets, is not needed for the check and
	// cannot be set portably below a directory of another group.
	if err = os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	_, err = newTestStore(t, dir, "reopen")
	requireErrorContains(t, err, dir, "group- or world-writable")
}

// setStoreDirectoryTestHook sets storeDirectoryTestHook until the test ends.
func setStoreDirectoryTestHook(t *testing.T, hook func(stage storeDirectoryTestStage, path string)) {
	t.Helper()
	storeDirectoryTestHook = hook
	t.Cleanup(func() { storeDirectoryTestHook = nil })
}

// TestNewHighWaterFileStoreRejectsPathRetargetedAfterOpening repoints an
// allowed symlink of the store path to another private store directory after
// the walk and before the guard opens the directory: the walk after opening
// no longer reaches the opened directory.
func TestNewHighWaterFileStoreRejectsPathRetargetedAfterOpening(t *testing.T) {
	root := resolvedPath(t, privateTempDir(t))
	for _, dir := range []string{filepath.Join(root, "a", "store"), filepath.Join(root, "b", "store")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(filepath.Join(root, "a"), link); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	retargeted := false
	setStoreDirectoryTestHook(t, func(stage storeDirectoryTestStage, _ string) {
		if stage != beforeOpenStoreDirectory || retargeted {
			return
		}
		retargeted = true
		if err := os.Remove(link); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(filepath.Join(root, "b"), link); err != nil {
			t.Error(err)
		}
	})
	_, err := newTestStore(t, filepath.Join(link, "store"), "retargeted-after-opening", WithAllowedSymlinks(link))
	if !retargeted {
		t.Fatal("the store directory was never opened")
	}
	requireErrorContains(t, err, "now resolves to", filepath.Join(root, "b", "store"), "not to the opened directory")
}

// TestNewHighWaterFileStoreRejectsUntrustedDirectoryCreatedConcurrently
// creates a missing directory of the store path, world-writable, after the
// parent was opened and before the store creates it: the store rejects it
// and creates nothing in it.
func TestNewHighWaterFileStoreRejectsUntrustedDirectoryCreatedConcurrently(t *testing.T) {
	root := resolvedPath(t, privateTempDir(t))
	intermediate := filepath.Join(root, "shared")
	created := false
	setStoreDirectoryTestHook(t, func(stage storeDirectoryTestStage, path string) {
		if stage != beforeOpenStoreDirectory || path != root || created {
			return
		}
		created = true
		if err := os.Mkdir(intermediate, 0o700); err != nil {
			t.Error(err)
		}
		if err := os.Chmod(intermediate, 0o777); err != nil {
			t.Error(err)
		}
	})
	_, err := newTestStore(t, filepath.Join(intermediate, "store"), "created-concurrently")
	if !created {
		t.Fatal("the parent was never opened")
	}
	requireErrorContains(t, err, intermediate, "check rooted OSCORE store directory", "world-writable without the sticky bit")
	if _, statErr := os.Lstat(filepath.Join(intermediate, "store")); !os.IsNotExist(statErr) {
		t.Fatalf("store directory status = %v, want not exist", statErr)
	}
}

// TestNewHighWaterFileStoreRejectsAncestorMadeWritableBeforeOpening makes an
// ancestor of the store directory, or of the parent it is created in,
// world-writable after validation and before the guard opens the directory.
func TestNewHighWaterFileStoreRejectsAncestorMadeWritableBeforeOpening(t *testing.T) {
	tests := []struct {
		name        string
		storeExists bool
	}{
		{name: parentBeforeCreationCase},
		{name: storeDirectoryCase, storeExists: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := resolvedPath(t, privateTempDir(t))
			ancestor := filepath.Join(root, "ancestor")
			parent := filepath.Join(ancestor, "parent")
			storePath := filepath.Join(parent, "store")
			if err := os.MkdirAll(parent, 0o700); err != nil {
				t.Fatal(err)
			}
			opened := parent
			if tt.storeExists {
				opened = storePath
				if err := os.Mkdir(storePath, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			changed := false
			setStoreDirectoryTestHook(t, func(stage storeDirectoryTestStage, path string) {
				if stage != beforeOpenStoreDirectory || path != opened || changed {
					return
				}
				changed = true
				if err := os.Chmod(ancestor, 0o777); err != nil {
					t.Error(err)
				}
			})
			_, err := newTestStore(t, storePath, "ancestor-made-writable")
			if !changed {
				t.Fatalf("%q was never opened", opened)
			}
			requireErrorContains(t, err, "validate opened directory", ancestor, "world-writable without the sticky bit")
			if !tt.storeExists {
				if _, statErr := os.Lstat(storePath); !os.IsNotExist(statErr) {
					t.Fatalf("store directory status = %v, want not exist", statErr)
				}
			}
		})
	}
}

// setSyncStorePathDirectory replaces syncStorePathDirectory until the test ends.
func setSyncStorePathDirectory(t *testing.T, syncDir func(path string) error) {
	t.Helper()
	original := syncStorePathDirectory
	syncStorePathDirectory = syncDir
	t.Cleanup(func() { syncStorePathDirectory = original })
}

func TestNewHighWaterFileStoreSyncsPath(t *testing.T) {
	for _, existing := range []bool{true, false} {
		t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
			root := resolvedPath(t, privateTempDir(t))
			lib, data := filepath.Join(root, "lib"), filepath.Join(root, "data")
			target := filepath.Join(data, "app")
			link := filepath.Join(lib, "alias")
			for _, dir := range []string{lib, target} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, link); err != nil {
				t.Skipf("directory symlinks are unavailable: %v", err)
			}
			if existing {
				if err := os.MkdirAll(filepath.Join(target, "state", "oscore"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			var synced []string
			setSyncStorePathDirectory(t, func(path string) error {
				synced = append(synced, path)
				return syncDirectory(path)
			})
			if _, err := newTestStore(t,
				filepath.Join(link, "state", "oscore"), "synced-path", WithAllowedSymlinks(link),
			); err != nil {
				t.Fatal(err)
			}
			want := []string{filepath.Join(target, "state")}
			for dir := target; ; dir = filepath.Dir(dir) {
				want = append(want, dir)
				if dir == filepath.Dir(dir) {
					break
				}
			}
			want = append(want, lib)
			slices.Sort(want)
			slices.Sort(synced)
			if !slices.Equal(synced, want) {
				t.Fatalf("synced %q, want %q", synced, want)
			}
		})
	}
}

func TestNewHighWaterFileStorePathSyncErrors(t *testing.T) {
	for _, tt := range []struct {
		err     error
		skipped bool
	}{
		{err: syscall.EACCES, skipped: true},
		{err: syscall.EPERM, skipped: true},
		{err: syscall.EINVAL, skipped: true},
		{err: syscall.ENOTSUP, skipped: true},
		{err: syscall.ENOSYS, skipped: true},
		{err: syscall.EROFS, skipped: true},
		{err: syscall.EIO},
		{err: syscall.ENOSPC},
	} {
		t.Run(tt.err.Error(), func(t *testing.T) {
			dir := resolvedPath(t, privateTempDir(t))
			parent := filepath.Dir(dir)
			parentSynced := false
			setSyncStorePathDirectory(t, func(path string) error {
				parentSynced = parentSynced || path == parent
				if path == parent && !tt.skipped || path == filepath.Dir(parent) && tt.skipped {
					return fmt.Errorf("sync: %w", tt.err)
				}
				return nil
			})
			_, err := newTestStore(t, dir, "path-sync-error")
			if !parentSynced {
				t.Error("the parent of the store directory was not synced")
			}
			if tt.skipped && err != nil {
				t.Fatalf("error = %v, want nil", err)
			}
			if !tt.skipped && !errors.Is(err, tt.err) {
				t.Fatalf("error = %v, want %v", err, tt.err)
			}
		})
	}
}

func TestNewHighWaterFileStoreAllowsUnreadableAncestor(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	ancestor := filepath.Join(privateTempDir(t), "ancestor")
	dir := filepath.Join(ancestor, "store")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ancestor, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ancestor, 0o700) })
	if _, err := newTestStore(t, dir, "unreadable-ancestor"); err != nil {
		t.Fatal(err)
	}
}

func TestNewHighWaterFileStoreRejectsMissingAllowedSymlink(t *testing.T) {
	link := filepath.Join(resolvedPath(t, privateTempDir(t)), "alias")
	_, err := newTestStore(t, filepath.Join(link, "oscore"), "missing-symlink", WithAllowedSymlinks(link))
	requireErrorContains(t, err, link, "does not exist")
	if _, err = os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("status of the symlink path = %v, want not exist", err)
	}
}

func TestCheckPrivateStoreLock(t *testing.T) {
	const euid, other = 1000, 1001
	for _, tt := range []struct {
		name    string
		uid     uint32
		mode    os.FileMode
		wantErr string
	}{
		{name: "private lock", uid: euid, mode: 0o600},
		{name: "lock of root", uid: 0, mode: 0o700},
		{name: "lock of another user", uid: other, mode: 0o600, wantErr: "is not owned by"},
		{name: "readable by group", uid: euid, mode: 0o640, wantErr: "0640"},
		{name: "readable by others", uid: euid, mode: 0o604, wantErr: "0604"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := checkPrivateStoreLock("/lock", tt.uid, tt.mode, euid)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("checkPrivateStoreLock(%d, %v) error = %v, want nil", tt.uid, tt.mode, err)
				}
				return
			}
			requireErrorContains(t, err, `"/lock"`, tt.wantErr)
		})
	}
}

// TestHighWaterFileStoreLockOnFileSystemThatIgnoresChmod uses lock files whose
// mode stays 0644 after a chmod that reports success, as on vfat.
func TestHighWaterFileStoreLockOnFileSystemThatIgnoresChmod(t *testing.T) {
	chmodStoreLock = func(file *os.File, _ os.FileMode) error { return file.Chmod(0o644) }
	t.Cleanup(func() { chmodStoreLock = (*os.File).Chmod })
	for _, tt := range []struct {
		name    string
		dirMode os.FileMode
		wantErr bool
	}{
		{name: "private directory", dirMode: 0o700},
		{name: "directory that others can only list", dirMode: 0o744},
		{name: "directory that the group can enter", dirMode: 0o710, wantErr: true},
		{name: "directory that others can enter", dirMode: 0o701, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := privateTempDir(t)
			if err := os.Chmod(dir, tt.dirMode); err != nil {
				t.Fatal(err)
			}
			store, err := NewHighWaterFileStore(dir, "lock-mode")
			if err != nil {
				t.Fatal(err)
			}
			_, sequenceErr := store.Reserve()
			_, _, replayErr := store.LoadHighWater()
			if !tt.wantErr {
				if sequenceErr != nil || replayErr != nil {
					t.Fatalf("Reserve error = %v, LoadHighWater error = %v, want nil", sequenceErr, replayErr)
				}
				return
			}
			requireErrorContains(t, sequenceErr, store.sequenceLock, "0644")
			requireErrorContains(t, replayErr, store.replayLock, "0644")
		})
	}
}
