//go:build !linux

package main

import "os"

// collectCheckDirDiag 的非 Linux 版本：本地（Windows/macOS）跑测试与开发时用，
// 只给进程身份，其余留空。真正的权限现场只在 fnOS（Linux）上有意义。
func collectCheckDirDiag(dir string) *checkDirDiag {
	d := &checkDirDiag{Euid: os.Geteuid(), Egid: os.Getegid()}
	if fi, err := os.Stat(dir); err == nil {
		d.Mode = fi.Mode().Perm().String()
	}
	return d
}
