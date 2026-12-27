//go:build !linux && !darwin

package main

import "errors"

// replaceServerProcess returns an explicit error on platforms without in-place restart support.
func replaceServerProcess(executable string) error {
	return errors.New("in-place server restart is not supported on this platform")
}
