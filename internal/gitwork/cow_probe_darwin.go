//go:build darwin

package gitwork

import "golang.org/x/sys/unix"

func probeReflinkFile(srcPath, dstPath string) bool {
	return unix.Clonefile(srcPath, dstPath, 0) == nil
}
