//go:build !linux && !darwin

package runtime

func processStartTime(pid int) string { return "" }
