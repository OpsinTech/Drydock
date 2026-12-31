//go:build !darwin

package gitwork

import "os"

func probeReflinkFile(srcPath, dstPath string) bool {
	cmd := reflinkCopyCommand(srcPath, dstPath, true)
	if cmd == nil {
		return false
	}
	if err := cmd.Run(); err != nil {
		return false
	}
	_, err := os.Stat(dstPath)
	return err == nil
}
