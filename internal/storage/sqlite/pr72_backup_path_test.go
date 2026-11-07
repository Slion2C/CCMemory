package sqlite

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// makeSymlink creates a directory symbolic link. Windows needs SeCreateSymbolicLinkPrivilege, which
// Developer Mode or an elevated shell grants, so the test is skipped when the link cannot be made.
func makeSymlink(t *testing.T, link, target string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("cannot create a symbolic link (Windows needs SeCreateSymbolicLinkPrivilege: Developer Mode or an elevated shell): %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(link) })
}

// makeJunction creates a Windows junction with cmd's mklink /J, which needs no extra privilege but
// needs an NTFS volume. Junctions do not exist on other platforms, so those tests are skipped.
func makeJunction(t *testing.T, link, target string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skipf("junctions are a Windows reparse point; this platform is %s", runtime.GOOS)
	}
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Skipf("cannot create a junction (mklink /J needs an NTFS volume): %v: %s", err, out)
	}
	// os.Remove deletes the junction itself, not its target. Register it before TempDir cleanup runs.
	t.Cleanup(func() { _ = os.Remove(link) })
}

type aliasKind struct {
	name string
	make func(t *testing.T, link, target string)
}

// aliasKinds covers every link type an ancestor of a backup path can be on this platform.
var aliasKinds = []aliasKind{
	{"symlink", makeSymlink},
	{"junction", makeJunction},
}

// dataWithObjects creates a data directory with an existing content store and returns both paths.
func dataWithObjects(t *testing.T) (dataDir, objects string) {
	t.Helper()
	dataDir = t.TempDir()
	objects = filepath.Join(dataDir, "hub", "objects")
	if err := os.MkdirAll(objects, 0o700); err != nil {
		t.Fatal(err)
	}
	return dataDir, objects
}

func requireRefused(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s was accepted", what)
	}
}

func TestBackupPathThroughAliasIntoContentStoreIsRefused(t *testing.T) {
	for _, k := range aliasKinds {
		t.Run(k.name, func(t *testing.T) {
			dataDir, objects := dataWithObjects(t)
			alias := filepath.Join(t.TempDir(), "alias")
			k.make(t, alias, objects)
			backup := filepath.Join(alias, "bk")
			requireRefused(t, validateBackupPath(dataDir, backup), "backup through "+k.name+" into the content store")
			if _, err := os.Lstat(filepath.Join(objects, "bk")); err == nil {
				t.Fatal("refused backup still created a directory in the content store")
			}
		})
	}
}

func TestBackupPathThroughAliasIntoDataDirIsRefused(t *testing.T) {
	for _, k := range aliasKinds {
		t.Run(k.name, func(t *testing.T) {
			dataDir, _ := dataWithObjects(t)
			alias := filepath.Join(t.TempDir(), "alias")
			k.make(t, alias, dataDir)
			requireRefused(t, validateBackupPath(dataDir, filepath.Join(alias, "bk")), "backup through "+k.name+" into the data directory")
		})
	}
}

// The data directory is given through an alias, and the backup is named with the real path.
func TestBackupInsideDataDirReachedThroughAliasIsRefused(t *testing.T) {
	for _, k := range aliasKinds {
		t.Run(k.name, func(t *testing.T) {
			dataDir, _ := dataWithObjects(t)
			alias := filepath.Join(t.TempDir(), "data-alias")
			k.make(t, alias, dataDir)
			requireRefused(t, validateBackupPath(alias, filepath.Join(dataDir, "bk")), "backup inside the real data directory when the data dir is an alias")
		})
	}
}

// A dangling link is refused, because a mkdir through it would create the link's target in the
// content store. Only symbolic links are tested here, because mklink /J to a missing target fails on
// some Windows setups.
func TestBackupThroughDanglingLinkIntoContentStoreIsRefused(t *testing.T) {
	dataDir, objects := dataWithObjects(t)
	alias := filepath.Join(t.TempDir(), "dangling")
	makeSymlink(t, alias, filepath.Join(objects, "ghost"))
	requireRefused(t, validateBackupPath(dataDir, filepath.Join(alias, "bk")), "backup through a dangling link into the content store")
	if _, err := os.Lstat(filepath.Join(objects, "ghost")); err == nil {
		t.Fatal("validation created the dangling link's target")
	}
}

// A link that leads outside the data tree is an ordinary location and must stay allowed.
func TestBackupThroughAliasOutsideDataIsAccepted(t *testing.T) {
	for _, k := range aliasKinds {
		t.Run(k.name, func(t *testing.T) {
			dataDir, _ := dataWithObjects(t)
			elsewhere := t.TempDir()
			alias := filepath.Join(t.TempDir(), "alias")
			k.make(t, alias, elsewhere)
			if err := validateBackupPath(dataDir, filepath.Join(alias, "bk")); err != nil {
				t.Fatalf("backup through %s to a location outside the data tree was refused: %v", k.name, err)
			}
		})
	}
}

func TestBackupInSeparateLocationIsAccepted(t *testing.T) {
	dataDir, _ := dataWithObjects(t)
	backup := filepath.Join(t.TempDir(), "missing", "parents", "bk")
	if err := validateBackupPath(dataDir, backup); err != nil {
		t.Fatalf("ordinary backup path refused: %v", err)
	}
}

// On Windows the same path can be spelled in a different case. Paths are compared case-insensitively
// there. On other platforms the upper-cased path is a different directory, so the test is skipped.
func TestBackupPathCaseVariantOfDataDirIsRefusedOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skipf("case-insensitive path names apply on Windows only; this platform is %s", runtime.GOOS)
	}
	dataDir, _ := dataWithObjects(t)
	upper := strings.ToUpper(dataDir)
	requireRefused(t, validateBackupPath(dataDir, filepath.Join(upper, "bk")), "upper-cased backup path inside the data directory")
}

// The swap happens after createBackupDir checked the path and before os.Mkdir. The ancestor is
// replaced with a link into the content store, so the new component lands there. The post-create
// check must find it and remove it.
func TestCreateBackupDirUndoesSwapBeforeMkdir(t *testing.T) {
	for _, k := range aliasKinds {
		t.Run(k.name, func(t *testing.T) {
			dataDir, objects := dataWithObjects(t)
			base := filepath.Join(t.TempDir(), "base")
			if err := os.Mkdir(base, 0o700); err != nil {
				t.Fatal(err)
			}
			mid := filepath.Join(base, "mid")
			backup := filepath.Join(mid, "bk")
			protected := protectedTrees(dataDir)

			pr72BeforeMkdir = func(dir string) {
				if dir != mid {
					return
				}
				pr72BeforeMkdir = nil
				// Replace base with an alias into the content store.
				if err := os.Rename(base, base+".orig"); err != nil {
					t.Fatalf("swap rename: %v", err)
				}
				k.make(t, base, objects)
			}
			t.Cleanup(func() { pr72BeforeMkdir = nil })

			err := createBackupDir(backup, protected)
			if err == nil {
				t.Fatal("component created through a swapped ancestor was accepted")
			}
			if _, lerr := os.Lstat(filepath.Join(objects, "mid")); !errors.Is(lerr, os.ErrNotExist) {
				t.Fatalf("component landed in the content store and was not removed: %v", lerr)
			}
		})
	}
}

func TestCreateBackupDirRefusesAliasBeforeAnyMkdir(t *testing.T) {
	for _, k := range aliasKinds {
		t.Run(k.name, func(t *testing.T) {
			dataDir, objects := dataWithObjects(t)
			alias := filepath.Join(t.TempDir(), "alias")
			k.make(t, alias, objects)
			err := createBackupDir(filepath.Join(alias, "bk"), protectedTrees(dataDir))
			requireRefused(t, err, "backup directory creation through an alias")
			entries, rerr := os.ReadDir(objects)
			if rerr != nil {
				t.Fatal(rerr)
			}
			if len(entries) != 0 {
				t.Fatalf("content store changed: %d entries", len(entries))
			}
		})
	}
}

// End to end: a backup aimed through a link into the content store is refused before anything is
// written. The source database bytes and the content store listing must stay the same.
func TestMigratePR72RefusesAliasedBackupWithoutWriting(t *testing.T) {
	for _, k := range aliasKinds {
		t.Run(k.name, func(t *testing.T) {
			dataDir := t.TempDir()
			buildPR72RC(t, dataDir, true)
			objects := filepath.Join(dataDir, "hub", "objects")
			if err := os.MkdirAll(objects, 0o700); err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(t.TempDir(), "alias")
			k.make(t, alias, objects)
			dbBefore := fileBytes(t, pr72DBPath(dataDir))
			rowsBefore := rowsOf(t, pr72DBPath(dataDir))

			_, err := MigratePR72(context.Background(), dataDir, filepath.Join(alias, "bk"))
			requireRefused(t, err, "aliased backup")
			if _, serr := os.Lstat(filepath.Join(objects, "bk")); serr == nil {
				t.Fatal("refused backup created a directory in the content store")
			}
			if string(dbBefore) != string(fileBytes(t, pr72DBPath(dataDir))) {
				t.Fatal("database bytes changed after a refused backup")
			}
			if len(rowsOf(t, pr72DBPath(dataDir))) != len(rowsBefore) {
				t.Fatal("migration rows changed after a refused backup")
			}
		})
	}
}
