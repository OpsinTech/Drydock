package runtime

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"
)

func WorkspaceContentSHA(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// Edits use a content hash; a new file requires the explicit "missing" version. Reject every symlink
// component and use os.Root so replacement cannot escape the workspace.
func WriteWorkspaceFile(root, path, content, expected string) (string, error) {
	if len(content) > 1<<20 || !utf8.ValidString(content) || strings.ContainsRune(content, 0) {
		return "", fmt.Errorf("只支持 1 MB 以内的文本文件")
	}
	base, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer base.Close()
	rel, err := resolveWorkspaceEditPath(root, path, expected)
	if err != nil {
		return "", err
	}
	// Resolve the parent directory once through a symlink-checked walk, then
	// perform every subsequent Lstat/Open/Rename relative to that Root handle so
	// a concurrent symlink swap cannot redirect the operation inside the
	// workspace (e.g. into .git/hooks or .agentflow).
	dirRoot, name, err := openWorkspaceEditDir(base, rel, expected == "missing")
	if err != nil {
		if os.IsNotExist(err) && expected == "missing" {
			return "", fmt.Errorf("目录 %s 不存在：先在终端里 mkdir -p 创建目录，再新建文件", filepath.ToSlash(filepath.Dir(rel)))
		}
		return "", err
	}
	if dirRoot != base {
		defer dirRoot.Close()
	}
	info, err := dirRoot.Lstat(name)
	if os.IsNotExist(err) && expected == "missing" {
		if err := createWorkspaceFile(dirRoot, name, content); err != nil {
			return "", err
		}
		return WorkspaceContentSHA(content), nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("符号链接不可编辑")
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return "", fmt.Errorf("不是可编辑文本文件")
	}
	file, err := dirRoot.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	openedInfo, err := file.Stat()
	if err != nil {
		file.Close()
		return "", err
	}
	if !openedInfo.Mode().IsRegular() || openedInfo.Size() > 1<<20 {
		file.Close()
		return "", fmt.Errorf("不是可编辑文本文件")
	}
	previous, err := io.ReadAll(io.LimitReader(file, (1<<20)+1))
	closeErr := file.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if len(previous) > 1<<20 {
		return "", fmt.Errorf("不是可编辑文本文件")
	}
	if expected == "" || WorkspaceContentSHA(string(previous)) != expected {
		return "", fmt.Errorf("文件内容已变化，请重新读取后再保存")
	}
	if !utf8.Valid(previous) || strings.ContainsRune(string(previous), 0) {
		return "", fmt.Errorf("二进制文件不可编辑")
	}
	if err := replaceWorkspaceFile(dirRoot, name, content, openedInfo.Mode().Perm()); err != nil {
		return "", err
	}
	return WorkspaceContentSHA(content), nil
}

// replaceWorkspaceFile atomically overwrites an existing file: content is
// written and synced to a temporary file beside rel within base with the given
// permissions, then renamed over rel inside base. The temporary file is always
// cleaned up.
func replaceWorkspaceFile(base *os.Root, rel, content string, perm os.FileMode) error {
	dir := filepath.Dir(rel)
	var f *os.File
	var tempRel string
	var err error
	for attempt := 0; attempt < 16; attempt++ {
		var randBytes [8]byte
		if _, randErr := rand.Read(randBytes[:]); randErr != nil {
			return randErr
		}
		name := ".agentflow-edit-" + hex.EncodeToString(randBytes[:])
		if dir == "." || dir == "" {
			tempRel = name
		} else {
			tempRel = filepath.Join(dir, name)
		}
		f, err = base.OpenFile(tempRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, perm)
		if err == nil {
			break
		}
		if !os.IsExist(err) {
			return err
		}
	}
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = base.Remove(tempRel)
		}
	}()
	if err = f.Chmod(perm); err == nil {
		_, err = f.WriteString(content)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = base.Rename(tempRel, rel); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// openWorkspaceEditDir opens the directory containing rel inside base, verifying
// every path component with Lstat as it descends so a symlink swapped in by a
// concurrent workspace process can never redirect the operation elsewhere
// inside the workspace (e.g. into .git or .agentflow). The returned Root must
// be closed by the caller. When allowMissingFinal is true, only the final
// component may be absent (used when creating new entries).
func openWorkspaceEditDir(base *os.Root, rel string, allowMissingFinal bool) (*os.Root, string, error) {
	dir := filepath.Dir(rel)
	name := filepath.Base(rel)
	if dir == "." || dir == "" {
		return base, name, nil
	}
	cur := base
	parts := strings.Split(filepath.ToSlash(dir), "/")
	owned := false
	closeCur := func() {
		if owned {
			_ = cur.Close()
		}
	}
	for i, part := range parts {
		if part == "" || part == "." {
			continue
		}
		info, err := cur.Lstat(part)
		if err != nil {
			closeCur()
			if os.IsNotExist(err) && allowMissingFinal && i == len(parts)-1 {
				// Final parent does not exist yet; callers report a clear mkdir -p hint.
				return nil, "", err
			}
			return nil, "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			closeCur()
			return nil, "", fmt.Errorf("符号链接不可编辑")
		}
		if !info.IsDir() {
			closeCur()
			return nil, "", fmt.Errorf("路径 %s 不是目录", strings.Join(parts[:i+1], "/"))
		}
		if i == len(parts)-1 {
			next, openErr := cur.OpenRoot(part)
			if openErr != nil {
				closeCur()
				return nil, "", openErr
			}
			if owned {
				_ = cur.Close()
			}
			return next, name, nil
		}
		next, err := cur.OpenRoot(part)
		if err != nil {
			closeCur()
			return nil, "", err
		}
		if owned {
			_ = cur.Close()
		}
		cur = next
		owned = true
	}
	// All parts were "." or empty (should not happen after Clean).
	closeCur()
	return nil, "", fmt.Errorf("invalid workspace path")
}

// resolveWorkspaceEditPath cleans path into a workspace-relative path and rejects
// absolute or escaping paths, hidden components, and any symlink component. With
// expected == "missing" only the final component may be absent.
func resolveWorkspaceEditPath(root, path, expected string) (string, error) {
	rel := filepath.Clean(filepath.FromSlash(path))
	if rel == "." || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid workspace path")
	}
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if strings.HasPrefix(part, ".") {
			return "", fmt.Errorf("隐藏文件不可编辑")
		}
	}
	base, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer base.Close()
	// Walk each component through base (with Lstat before descending) instead of
	// os.Lstat(filepath.Join(root, ...)) so a symlinked ancestor is rejected
	// without following it.
	cur := base
	defer func() {
		if cur != base {
			_ = cur.Close()
		}
	}()
	parts := strings.Split(filepath.ToSlash(rel), "/")
	// Walk each existing directory component under base with Lstat before
	// descending. Only the final component may be absent when expected == "missing";
	// a missing intermediate directory reports the mkdir -p hint.
	for i, part := range parts {
		isLast := i == len(parts)-1
		info, err := cur.Lstat(part)
		if isLast {
			if os.IsNotExist(err) && expected == "missing" {
				break
			}
			if os.IsNotExist(err) {
				return "", fmt.Errorf("文件 %s 不存在：新建文件时 expectedSha256 传 \"missing\"", filepath.ToSlash(rel))
			}
			if err != nil {
				return "", err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("符号链接不可编辑")
			}
			break
		}
		if os.IsNotExist(err) {
			return "", fmt.Errorf("目录 %s 不存在：先在终端里 mkdir -p 创建目录，再新建文件", strings.Join(parts[:i+1], "/"))
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("符号链接不可编辑")
		}
		if !info.IsDir() {
			return "", fmt.Errorf("路径 %s 不是目录", strings.Join(parts[:i+1], "/"))
		}
		next, openErr := cur.OpenRoot(part)
		if cur != base {
			_ = cur.Close()
		}
		if openErr != nil {
			return "", openErr
		}
		cur = next
	}
	if cur != base {
		_ = cur.Close()
	}
	return rel, nil
}

// createWorkspaceFile writes content to a new file that must not exist yet,
// removing the partial file when the write fails.
func createWorkspaceFile(base *os.Root, rel, content string) error {
	f, err := base.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		base.Remove(rel)
		return err
	}
	return nil
}

// CreateWorkspaceDir creates a directory inside root. The path follows the
// same rules as WriteWorkspaceFile: clean relative paths, no hidden or symlink
// components, and all actual operations stay on an os.Root.
func CreateWorkspaceDir(root, path string) error {
	rel, err := resolveWorkspaceCreatePath(root, path)
	if err != nil {
		return err
	}
	base, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer base.Close()
	// Walk every segment from base, verifying each existing component is a real
	// directory (not a symlink) and creating missing ones one at a time so a
	// concurrent symlink swap cannot redirect mkdir outside the checked root.
	cur := base
	defer func() {
		if cur != base {
			_ = cur.Close()
		}
	}()
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i, part := range parts {
		isLast := i == len(parts)-1
		if info, statErr := cur.Lstat(part); statErr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("符号链接不可编辑")
			}
			if !info.IsDir() {
				if isLast {
					return fmt.Errorf("目标已存在且不是目录")
				}
				return fmt.Errorf("路径 %s 不是目录", strings.Join(parts[:i+1], "/"))
			}
			if isLast {
				if cur != base {
					_ = cur.Close()
				}
				return nil
			}
		} else if os.IsNotExist(statErr) {
			if err := cur.Mkdir(part, 0755); err != nil {
				if cur != base {
					_ = cur.Close()
				}
				return err
			}
			if isLast {
				if cur != base {
					_ = cur.Close()
				}
				return nil
			}
		} else {
			if cur != base {
				_ = cur.Close()
			}
			return statErr
		}
		next, openErr := cur.OpenRoot(part)
		if cur != base {
			_ = cur.Close()
		}
		if openErr != nil {
			cur = base
			return openErr
		}
		cur = next
	}
	if cur != base {
		_ = cur.Close()
	}
	return nil
}

// DeleteWorkspacePath removes a file or an empty directory. Recursive deletes
// walk with Lstat and call Root.Remove on every entry, so a symlink is only
// unlinked and never traversed.
func DeleteWorkspacePath(root, path string, recursive bool) error {
	rel, err := resolveWorkspacePathForEdit(root, path, "missing")
	if err != nil {
		return err
	}
	base, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer base.Close()
	dirRoot, name, err := openWorkspaceEditDir(base, rel, true)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("目录 %s 不存在", filepath.ToSlash(filepath.Dir(rel)))
		}
		return err
	}
	if dirRoot != base {
		defer dirRoot.Close()
	}
	info, err := dirRoot.Lstat(name)
	if err != nil {
		return err
	}
	if !recursive && info.IsDir() {
		entries, readErr := dirRoot.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if readErr != nil {
			return readErr
		}
		dirInfo, statErr := entries.Stat()
		if statErr != nil {
			entries.Close()
			return statErr
		}
		if !dirInfo.IsDir() {
			entries.Close()
			return fmt.Errorf("目标不是目录")
		}
		names, readErr := entries.ReadDir(-1)
		closeErr := entries.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		if len(names) != 0 {
			return fmt.Errorf("目录不为空，请使用递归删除")
		}
	}
	if !recursive {
		return dirRoot.Remove(name)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return dirRoot.Remove(name)
	}
	return removeWorkspaceTree(dirRoot, name)
}

// RenameWorkspacePath moves a file or directory inside root. Both endpoints
// are validated, the old path must exist, and the new parent must already be
// present. An existing destination is only replaced when overwrite is true.
func RenameWorkspacePath(root, oldPath, newPath string, overwrite bool) error {
	oldRel, err := resolveWorkspacePathForEdit(root, oldPath, "missing")
	if err != nil {
		return err
	}
	newRel, err := resolveWorkspacePathForEdit(root, newPath, "missing")
	if err != nil {
		return err
	}
	base, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer base.Close()
	oldDir, oldName, err := openWorkspaceEditDir(base, oldRel, true)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("目录 %s 不存在", filepath.ToSlash(filepath.Dir(oldRel)))
		}
		return err
	}
	if oldDir != base {
		defer oldDir.Close()
	}
	var newDir *os.Root
	var newName string
	if filepath.Dir(oldRel) == filepath.Dir(newRel) {
		newDir, newName = oldDir, filepath.Base(newRel)
	} else {
		newDir, newName, err = openWorkspaceEditDir(base, newRel, true)
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("目录 %s 不存在：先在终端里 mkdir -p 创建目录，再移动文件", filepath.ToSlash(filepath.Dir(newRel)))
			}
			return err
		}
		if newDir != base {
			defer newDir.Close()
		}
	}
	sameParent := oldDir == newDir
	if !sameParent {
		if oldParentInfo, err1 := oldDir.Stat("."); err1 == nil {
			if newParentInfo, err2 := newDir.Stat("."); err2 == nil && os.SameFile(oldParentInfo, newParentInfo) {
				sameParent = true
			}
		}
	}
	oldInfo, err := oldDir.Lstat(oldName)
	if err != nil {
		return err
	}
	// 源与目标同一路径：overwrite 的语义是「覆盖已存在的目标」，此时目标就是
	// 源本身，不能把（空）目录当目标删掉再 rename 一个已不存在的源。
	if oldRel == newRel {
		return nil
	}
	// 目录不能移动进自己的子目录：下面的「目标已存在」分支会先删掉目标目录
	// （空目录时），随后 Rename 必然失败，等于把子目录删了却没报出原因。
	if oldInfo.IsDir() {
		if strings.HasPrefix(newRel, oldRel+string(filepath.Separator)) {
			return fmt.Errorf("不能把目录 %s 移动到它自己的子目录中", filepath.ToSlash(oldRel))
		}
		// On case-insensitive filesystems (macOS APFS/HFS+), `a/Src` and `a/src`
		// designate the same directory even though the path prefix check above
		// sees different strings. Walk existing ancestors of newRel's parent and
		// detect self-subdirectories via SameFile.
		for cur := filepath.Dir(newRel); cur != "." && cur != "" && cur != string(filepath.Separator); cur = filepath.Dir(cur) {
			ancInfo, ancErr := base.Lstat(cur)
			if ancErr == nil && os.SameFile(oldInfo, ancInfo) {
				return fmt.Errorf("不能把目录 %s 移动到它自己的子目录中", filepath.ToSlash(oldRel))
			}
			if ancErr != nil && !os.IsNotExist(ancErr) {
				return ancErr
			}
		}
	}
	if info, statErr := newDir.Lstat(newName); statErr == nil {
		if os.SameFile(oldInfo, info) {
			// Same inode (case-only rename on a case-insensitive filesystem, or
			// NFC/NFD equivalent names on APFS; or a cross-directory hardlink).
			// Never remove a same-parent destination: it IS the source. Rename
			// the directory entry only.
			if sameParent {
				if oldName != newName {
					return oldDir.Rename(oldName, newName)
				}
				return nil
			}
			if !overwrite {
				return fmt.Errorf("目标已存在")
			}
			if err := newDir.Remove(newName); err != nil {
				return err
			}
			return base.Rename(oldRel, newRel)
		}
		if !overwrite {
			return fmt.Errorf("目标已存在")
		}
		if info.IsDir() && !oldInfo.IsDir() {
			// 禁止用文件覆盖非空目录（此前会 removeWorkspaceTree 递归清空目标，
			// 且若后续 Rename 失败数据不可恢复）。
			entries, openErr := newDir.OpenFile(newName, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
			if openErr != nil {
				return openErr
			}
			names, readErr := entries.ReadDir(-1)
			closeErr := entries.Close()
			if readErr != nil {
				return readErr
			}
			if closeErr != nil {
				return closeErr
			}
			if len(names) != 0 {
				return fmt.Errorf("目标目录不为空，不能用文件覆盖")
			}
			if err := newDir.Remove(newName); err != nil {
				return err
			}
		} else if oldInfo.IsDir() && !info.IsDir() {
			return fmt.Errorf("目标已存在且不是目录")
		} else if oldInfo.IsDir() && info.IsDir() {
			entries, openErr := newDir.OpenFile(newName, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
			if openErr != nil {
				return openErr
			}
			dirInfo, statErr := entries.Stat()
			if statErr != nil {
				entries.Close()
				return statErr
			}
			if !dirInfo.IsDir() {
				entries.Close()
				return fmt.Errorf("目标已存在且不是目录")
			}
			names, readErr := entries.ReadDir(-1)
			closeErr := entries.Close()
			if readErr != nil {
				return readErr
			}
			if closeErr != nil {
				return closeErr
			}
			if len(names) != 0 {
				return fmt.Errorf("目标目录不为空")
			}
			if err := newDir.Remove(newName); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(statErr) {
		return statErr
	}
	if oldDir == newDir {
		return oldDir.Rename(oldName, newName)
	}
	return base.Rename(oldRel, newRel)
}

func removeWorkspaceTree(base *os.Root, rel string) error {
	dir, err := base.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	dirInfo, statErr := dir.Stat()
	if statErr != nil {
		dir.Close()
		return statErr
	}
	if !dirInfo.IsDir() {
		dir.Close()
		return fmt.Errorf("目标不是目录")
	}
	names, readErr := dir.ReadDir(-1)
	closeErr := dir.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil {
		return closeErr
	}
	for _, name := range names {
		child := filepath.Join(rel, name.Name())
		info, err := base.Lstat(child)
		if err != nil {
			return err
		}
		if info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			if err := removeWorkspaceTree(base, child); err != nil {
				return err
			}
			continue
		}
		if err := base.Remove(child); err != nil {
			return err
		}
	}
	return base.Remove(rel)
}

// resolveWorkspaceCreatePath validates a path whose trailing components may
// not exist yet (mkdir -p). Every existing component is still checked with
// Lstat so a symlink anywhere on the way is refused.
func resolveWorkspaceCreatePath(root, path string) (string, error) {
	rel := filepath.Clean(filepath.FromSlash(path))
	if rel == "." || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid workspace path")
	}
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if strings.HasPrefix(part, ".") {
			return "", fmt.Errorf("隐藏文件不可编辑")
		}
	}
	base, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer base.Close()
	cur := base
	defer func() {
		if cur != base {
			_ = cur.Close()
		}
	}()
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i, part := range parts {
		info, statErr := cur.Lstat(part)
		if os.IsNotExist(statErr) {
			break
		}
		if statErr != nil {
			if cur != base {
				_ = cur.Close()
			}
			return "", statErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if cur != base {
				_ = cur.Close()
			}
			return "", fmt.Errorf("符号链接不可编辑")
		}
		if i == len(parts)-1 {
			break
		}
		if !info.IsDir() {
			if cur != base {
				_ = cur.Close()
			}
			return "", fmt.Errorf("路径 %s 不是目录", strings.Join(parts[:i+1], "/"))
		}
		next, openErr := cur.OpenRoot(part)
		if cur != base {
			_ = cur.Close()
		}
		if openErr != nil {
			return "", openErr
		}
		cur = next
	}
	if cur != base {
		_ = cur.Close()
	}
	return rel, nil
}

// resolveWorkspacePathForEdit centralises path validation for create/delete/
// rename. expected == "missing" allows only the last component to be absent;
// unlike file edits a directory may be created there.
func resolveWorkspacePathForEdit(root, path, expected string) (string, error) {
	return resolveWorkspaceEditPath(root, path, expected)
}
