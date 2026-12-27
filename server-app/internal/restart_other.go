//go:build !linux && !darwin

package main

import "errors"

// replaceServerProcess 对尚不支持原地重启的平台返回明确错误。
func replaceServerProcess(executable string) error {
	return errors.New("in-place server restart is not supported on this platform")
}
