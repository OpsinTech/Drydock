//go:build darwin

package runtime

import (
	"fmt"
	"os/exec"
	"strings"
)

// processStartTime returns the macOS process start timestamp so callers can
// detect PID reuse before signaling a process group.
func processStartTime(pid int) string {
	if pid <= 1 {
		return ""
	}
	out, err := exec.Command("ps", "-o", "lstart=", "-p", fmt.Sprintf("%d", pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
