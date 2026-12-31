package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Renaming a path onto itself with overwrite set must be a no-op. The
// overwrite branch used to treat the (empty) target directory as something to
// remove first, deleting the source before the rename.
func TestRenameSamePathOverwriteEmptyDirIsNoOp(t *testing.T) {
	root := t.TempDir()
	if err := CreateWorkspaceDir(root, "empty"); err != nil {
		t.Fatal(err)
	}
	if err := RenameWorkspacePath(root, "empty", "empty", true); err != nil {
		t.Fatalf("self rename of a directory: %v", err)
	}
	if info, err := os.Stat(filepath.Join(root, "empty")); err != nil || !info.IsDir() {
		t.Fatalf("self rename removed the directory: %v %v", info, err)
	}

	if err := os.WriteFile(filepath.Join(root, "note.txt"), []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := RenameWorkspacePath(root, "note.txt", "note.txt", true); err != nil {
		t.Fatalf("self rename of a file: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(root, "note.txt")); err != nil || string(body) != "hello" {
		t.Fatalf("self rename changed the file: %q %v", body, err)
	}
}

// Moving a directory into one of its own subdirectories can never succeed. The
// overwrite branch used to clear the (empty) target directory first, so the
// operation failed *after* deleting part of the tree it was asked to move.
func TestRenameDirIntoOwnEmptySubdirPreservesSubdir(t *testing.T) {
	root := t.TempDir()
	if err := CreateWorkspaceDir(root, "a/b"); err != nil {
		t.Fatal(err)
	}
	err := RenameWorkspacePath(root, "a", "a/b", true)
	if err == nil {
		t.Fatal("moving a directory into its own subdirectory must fail")
	}
	if info, statErr := os.Stat(filepath.Join(root, "a", "b")); statErr != nil || !info.IsDir() {
		t.Fatalf("the subdirectory was deleted by the failed rename: %v %v", info, statErr)
	}
	if info, statErr := os.Stat(filepath.Join(root, "a")); statErr != nil || !info.IsDir() {
		t.Fatalf("the source directory was deleted by the failed rename: %v %v", info, statErr)
	}
}

func isCaseInsensitiveFS(t *testing.T, root string) bool {
	t.Helper()
	probe := filepath.Join(root, "case_probe.tmp")
	if err := os.WriteFile(probe, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(probe)
	_, err := os.Stat(filepath.Join(root, "CASE_PROBE.TMP"))
	return err == nil
}

func TestRenameCaseOnlyFileAndDir(t *testing.T) {
	root := t.TempDir()
	if !isCaseInsensitiveFS(t, root) {
		t.Skip("filesystem is case-sensitive")
	}
	if err := os.WriteFile(filepath.Join(root, "note.txt"), []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, overwrite := range []bool{false, true} {
		target := "Note.txt"
		if overwrite {
			target = "note.txt"
		}
		from := "note.txt"
		if !overwrite {
			from = "note.txt"
		} else if _, err := os.Stat(filepath.Join(root, "Note.txt")); err == nil {
			from = "Note.txt"
			target = "note.txt"
		}
		if err := RenameWorkspacePath(root, from, target, overwrite); err != nil {
			t.Fatalf("case-only file rename overwrite=%v: %v", overwrite, err)
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range entries {
			if e.Name() == target {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected entry %q after rename overwrite=%v, got %v", target, overwrite, entries)
		}
		if body, err := os.ReadFile(filepath.Join(root, target)); err != nil || string(body) != "hello" {
			t.Fatalf("file contents corrupted: %q %v", body, err)
		}
	}

	if err := CreateWorkspaceDir(root, "Voice/Sub"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Voice", "Sub", "a.txt"), []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := RenameWorkspacePath(root, "Voice", "voice", false); err != nil {
		t.Fatalf("case-only dir rename: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(root, "voice", "Sub", "a.txt")); err != nil || string(body) != "keep" {
		t.Fatalf("dir contents lost after case-only rename: %q %v", body, err)
	}
}

func TestRenameDirIntoSelfCaseInsensitiveSubdirFails(t *testing.T) {
	root := t.TempDir()
	if !isCaseInsensitiveFS(t, root) {
		t.Skip("filesystem is case-sensitive")
	}
	if err := CreateWorkspaceDir(root, "Src/Sub"); err != nil {
		t.Fatal(err)
	}
	err := RenameWorkspacePath(root, "Src", "src/Sub", true)
	if err == nil {
		t.Fatal("case-insensitive self-subdir rename must fail")
	}
	if info, statErr := os.Stat(filepath.Join(root, "Src", "Sub")); statErr != nil || !info.IsDir() {
		t.Fatalf("subdir was removed by failed case-insensitive self-subdir rename: %v %v", info, statErr)
	}
}

func TestRenameCrossDirectoryHardlinkOverwriteBehavior(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"a", "b"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	srcPath := filepath.Join(root, "a", "f.txt")
	dstPath := filepath.Join(root, "b", "f.txt")
	if err := os.WriteFile(srcPath, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(srcPath, dstPath); err != nil {
		t.Skipf("hardlink unsupported: %v", err)
	}
	err := RenameWorkspacePath(root, "a/f.txt", "b/f.txt", false)
	if err == nil || !strings.Contains(err.Error(), "目标已存在") {
		t.Fatalf("overwrite=false hardlink rename err = %v, want 目标已存在", err)
	}
	if _, err := os.Stat(srcPath); err != nil {
		t.Fatalf("source removed on failed rename: %v", err)
	}
	if _, err := os.Stat(dstPath); err != nil {
		t.Fatalf("destination removed on failed rename: %v", err)
	}
	if err := RenameWorkspacePath(root, "a/f.txt", "b/f.txt", true); err != nil {
		t.Fatalf("overwrite=true hardlink rename: %v", err)
	}
	if _, err := os.Stat(srcPath); !os.IsNotExist(err) {
		t.Fatalf("source still exists after overwrite rename: %v", err)
	}
	body, err := os.ReadFile(dstPath)
	if err != nil || string(body) != "payload" {
		t.Fatalf("destination content = %q, err=%v", body, err)
	}
}
