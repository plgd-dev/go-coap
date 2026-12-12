//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package store

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestNewHighWaterFileStoreRejectsWritableDirectory(t *testing.T) {
	dir := privateTempDir(t)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := NewHighWaterFileStore(dir, "writable-directory"); err == nil {
		t.Fatal("NewHighWaterFileStore accepted a group/world-writable directory")
	}
}

func TestNewHighWaterFileStoreRejectsSymlinkDirectoryComponent(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "alias")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	storePath := filepath.Join(link, "nested")
	if _, err := NewHighWaterFileStore(storePath, "symlink-component"); err == nil {
		t.Fatal("NewHighWaterFileStore accepted a directory path containing a symlink")
	}
	if _, err := os.Lstat(filepath.Join(target, "nested")); !os.IsNotExist(err) {
		t.Fatalf("symlink target child status = %v, want not exist", err)
	}
}

// skipUnlessTrustedTempAncestors skips the test when an ancestor of root
// cannot hold a trusted symlink target: it is owned by another user than the
// current one or root, or it is group- or world-writable without the sticky
// bit, for example when TMPDIR points below such a directory. The check is
// independent of validateTrustedStoreDirectory, so a regression in that
// function fails the tests instead of skipping them.
func skipUnlessTrustedTempAncestors(t *testing.T, root string) {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	for dir := filepath.Dir(resolved); ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatalf("cannot determine owner of %q", dir)
		}
		if int(stat.Uid) != os.Geteuid() && stat.Uid != 0 {
			t.Skipf("temporary directory ancestor %q is owned by another user", dir)
		}
		if info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0 {
			t.Skipf("temporary directory ancestor %q is group- or world-writable without the sticky bit", dir)
		}
		if filepath.Dir(dir) == dir {
			return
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
		{name: "regular file", path: file, wantErr: true},
		{name: "symlink to trusted directory", path: link, wantErr: true},
		{name: "missing", path: filepath.Join(root, "missing"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateTrustedStoreDirectory(tt.path)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateTrustedStoreDirectory(%q) error = %v, wantErr %v", tt.path, err, tt.wantErr)
			}
		})
	}
}

func TestNewHighWaterFileStoreAllowsConfiguredTrustedSymlink(t *testing.T) {
	root := privateTempDir(t)
	skipUnlessTrustedTempAncestors(t, root)
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "alias")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	store, err := NewHighWaterFileStore(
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
	skipUnlessTrustedTempAncestors(t, root)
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
	if _, err := NewHighWaterFileStore(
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
	if _, err := NewHighWaterFileStore(
		filepath.Join(link, "nested"), "writable-symlink-parent", WithAllowedSymlinks(link),
	); err == nil {
		t.Fatal("NewHighWaterFileStore accepted an allowed symlink with a foreign-writable parent")
	}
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
	root := t.TempDir()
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
	if _, err := NewHighWaterFileStore(
		filepath.Join(link, "nested"), "foreign-symlink", WithAllowedSymlinks(link),
	); err == nil {
		t.Fatal("NewHighWaterFileStore accepted a configured symlink to a foreign-owned directory")
	}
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
	const euid, other = 1000, 1001
	tests := []struct {
		name    string
		uid     uint32
		mode    os.FileMode
		wantErr bool
	}{
		{name: "owned by current user", uid: euid, mode: 0o755},
		{name: "owned by root", uid: 0, mode: 0o755},
		{name: "owned by another user", uid: other, mode: 0o755, wantErr: true},
		{name: "owned by another user and sticky", uid: other, mode: 0o777 | os.ModeSticky, wantErr: true},
		{name: "sticky world-writable owned by root", uid: 0, mode: 0o777 | os.ModeSticky},
		{name: "sticky group-writable owned by current user", uid: euid, mode: 0o775 | os.ModeSticky},
		{name: "world-writable without sticky bit", uid: 0, mode: 0o777, wantErr: true},
		{name: "group-writable without sticky bit", uid: euid, mode: 0o775, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkTrustedDirectory("/dir", tt.uid, os.ModeDir|tt.mode, euid)
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkTrustedDirectory(uid %d, mode %v) error = %v, wantErr %v", tt.uid, tt.mode, err, tt.wantErr)
			}
		})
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
// directory, and root/shared/foreign, a world-writable directory owned by
// another user. It skips the test when it cannot change the owner.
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
	if err := os.Chmod(foreign, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Chown(foreign, os.Geteuid()+1, -1); err != nil {
		t.Skipf("cannot create a directory owned by another user: %v", err)
	}
	return shared, foreign
}

func TestNewHighWaterFileStoreRejectsForeignDirectoryBelowSticky(t *testing.T) {
	root := privateTempDir(t)
	skipUnlessTrustedTempAncestors(t, root)
	_, foreign := makeForeignDirectoryBelowSticky(t, root)
	storeDir := filepath.Join(foreign, "a", "b")
	if _, err := NewHighWaterFileStore(storeDir, "foreign-below-sticky"); err == nil {
		t.Fatal("NewHighWaterFileStore accepted a store below a directory owned by another user")
	}
}

func TestNewHighWaterFileStoreRejectsForeignDirectoryBelowAllowedSymlink(t *testing.T) {
	root := privateTempDir(t)
	skipUnlessTrustedTempAncestors(t, root)
	shared, _ := makeForeignDirectoryBelowSticky(t, root)
	link := filepath.Join(root, "alias")
	if err := os.Symlink(shared, link); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
	storeDir := filepath.Join(link, "foreign", "a", "b")
	if _, err := NewHighWaterFileStore(
		storeDir, "foreign-below-symlink", WithAllowedSymlinks(link),
	); err == nil {
		t.Fatal("NewHighWaterFileStore accepted a store below a directory owned by another user")
	}
}

func TestValidateOpenedStoreDirectoryRejectsWritableRoot(t *testing.T) {
	dir := privateTempDir(t)
	guard, err := newStoreDirectoryGuard(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeStoreDirectoryGuard(guard) })
	if err := validateOpenedStoreDirectory(guard, dir); err != nil {
		t.Fatalf("validateOpenedStoreDirectory rejected a private directory: %v", err)
	}
	// Swap the directory after it was opened: the check must use the open
	// directory, not the path.
	moved := dir + ".moved"
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(moved) })
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(moved, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := validateOpenedStoreDirectory(guard, dir); err == nil {
		t.Fatal("validateOpenedStoreDirectory accepted a writable opened directory")
	}
}
