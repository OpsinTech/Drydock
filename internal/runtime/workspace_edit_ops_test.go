package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspaceDirCreateDeleteRename(t *testing.T) {
	root := t.TempDir()
	if err := CreateWorkspaceDir(root, "a/b"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(root, "a/b")); err != nil || !info.IsDir() {
		t.Fatalf("mkdir: %v %v", info, err)
	}
	if err := os.WriteFile(filepath.Join(root, "a/b/note.txt"), []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := RenameWorkspacePath(root, "a/b/note.txt", "a/renamed.txt", false); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(root, "a/renamed.txt")); err != nil || string(body) != "hello" {
		t.Fatalf("rename: %q %v", body, err)
	}
	if err := os.WriteFile(filepath.Join(root, "a/b/note.txt"), []byte("other"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := RenameWorkspacePath(root, "a/renamed.txt", "a/b/note.txt", false); err == nil {
		t.Fatal("rename overwrote without permission")
	}
	if err := RenameWorkspacePath(root, "a/renamed.txt", "missing/new.txt", false); err == nil || !strings.Contains(err.Error(), "mkdir -p") {
		t.Fatalf("rename to missing parent: %v", err)
	}
	if err := DeleteWorkspacePath(root, "a/b", false); err == nil {
		t.Fatal("non-recursive delete removed a non-empty directory")
	}
	if err := DeleteWorkspacePath(root, "a/b", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "a/b")); !os.IsNotExist(err) {
		t.Fatalf("recursive delete left directory: %v", err)
	}
}

func TestWorkspaceOperationsRejectEscapingAndSymlinkPaths(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"../escape", "/etc/passwd", ".hidden", "link/new"} {
		if err := CreateWorkspaceDir(root, path); err == nil {
			t.Fatalf("mkdir accepted unsafe path %q", path)
		}
		if err := DeleteWorkspacePath(root, path, true); err == nil {
			t.Fatalf("delete accepted unsafe path %q", path)
		}
	}
	if err := RenameWorkspacePath(root, "note.txt", "link/escape", false); err == nil {
		t.Fatal("rename accepted symlink destination")
	}
	if body, _ := os.ReadFile(filepath.Join(outside, "secret")); string(body) != "secret" {
		t.Fatal("outside file was modified")
	}
}

func TestRenameRefusesToOverwriteNonEmptyDirectoryWithFile(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "src.txt"), []byte("payload"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "targetdir/inner"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "targetdir/inner/stale.txt"), []byte("stale"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := RenameWorkspacePath(root, "src.txt", "targetdir", true); err == nil {
		t.Fatal("expected rename of file over non-empty directory to fail")
	}
	if body, err := os.ReadFile(filepath.Join(root, "targetdir/inner/stale.txt")); err != nil || string(body) != "stale" {
		t.Fatalf("target directory contents changed: %q, %v", body, err)
	}
	if body, err := os.ReadFile(filepath.Join(root, "src.txt")); err != nil || string(body) != "payload" {
		t.Fatalf("source file changed: %q, %v", body, err)
	}
}

func TestRenameFileOverEmptyDirectoryWithOverwrite(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "src.txt"), []byte("payload"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "emptydir"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := RenameWorkspacePath(root, "src.txt", "emptydir", true); err != nil {
		t.Fatalf("rename over empty directory: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(root, "emptydir"))
	if err != nil || string(body) != "payload" {
		t.Fatalf("destination contents = %q, %v", body, err)
	}
}

func TestRecursiveDeleteDoesNotFollowSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "dir"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "dir/link")); err != nil {
		t.Fatal(err)
	}
	if err := DeleteWorkspacePath(root, "dir", true); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(outside, "secret")); err != nil || string(body) != "secret" {
		t.Fatalf("symlink target was followed: %q %v", body, err)
	}
}
