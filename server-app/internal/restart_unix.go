//go:build linux || darwin

package main

import (
	"os"
	"syscall"
)

// replaceServerProcess execs the new binary in place so systemd continues tracking the same main PID.
func replaceServerProcess(executable string) error {
	return syscall.Exec(executable, append([]string{executable}, os.Args[1:]...), os.Environ())
}
