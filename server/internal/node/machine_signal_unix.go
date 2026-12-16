//go:build linux || darwin

package node

import "syscall"

func osSendProcessSignal(pid int, sig string) error {
	switch sig {
	case "SIGTERM":
		return syscall.Kill(pid, syscall.SIGTERM)
	case "SIGKILL":
		return syscall.Kill(pid, syscall.SIGKILL)
	default:
		return syscall.EINVAL
	}
}
