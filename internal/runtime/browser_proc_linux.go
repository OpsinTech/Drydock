//go:build linux

package runtime

import (
	"fmt"
	"os"
	"strings"
)

// processStartTime returns the kernel start-time token (/proc/<pid>/stat
// field 22) so callers can detect PID reuse before signaling a process group.
func processStartTime(pid int) string {
	if pid <= 1 {
		return ""
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return ""
	}
	text := string(raw)
	end := strings.LastIndex(text, ")")
	if end < 0 || end+2 >= len(text) {
		return ""
	}
	fields := strings.Fields(text[end+2:])
	// fields[0] is field 3 (state); field 22 is index 19.
	if len(fields) <= 19 {
		return ""
	}
	return fields[19]
}
