//go:build !linux && !darwin

package node

import "errors"

func osSendProcessSignal(int, string) error {
	return errors.New("process termination is supported on Linux and macOS")
}
