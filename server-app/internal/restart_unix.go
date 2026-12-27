//go:build linux || darwin

package main

import (
	"os"
	"syscall"
)

// replaceServerProcess 原地执行新程序，使 systemd 继续追踪原主进程。
func replaceServerProcess(executable string) error {
	return syscall.Exec(executable, append([]string{executable}, os.Args[1:]...), os.Environ())
}
