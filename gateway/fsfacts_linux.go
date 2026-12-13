//go:build linux

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// access(2) 的 mode 位：Go 的 syscall 包没有导出 R_OK/W_OK/X_OK，按 Linux 取值。
const (
	accessExec  = 0x1
	accessWrite = 0x2
)

// collectCheckDirDiag 采集「应用里授权了、进程仍写不进去」的现场。
//
// 为什么需要它：fnOS 的授权最终要落到「应用进程的身份」上才算数。常见三种
// 表面一样、修法完全不同的情况：
//   - 授权给了别的身份（ACL 里没有本进程的 uid / 组），
//   - 目标目录本身有权限，但某一级上级目录对应用不可穿越（授权只覆盖子目录），
//   - ACL 条目在、但 mask 把权限全掐掉了。
//
// 光看一个 eacces 分不出来，所以把 uid/gid/属主/各级可达性/getfacl 一起带回去。
func collectCheckDirDiag(dir string) *checkDirDiag {
	d := &checkDirDiag{Euid: os.Geteuid(), Egid: os.Getegid()}
	if groups, err := os.Getgroups(); err == nil {
		d.Groups = groups
	}
	if fi, err := os.Stat(dir); err == nil {
		d.Mode = fi.Mode().Perm().String()
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			d.OwnerUID = int(st.Uid)
			d.OwnerGID = int(st.Gid)
		}
	}
	d.CanWrite = syscall.Access(dir, accessWrite) == nil
	d.CanExec = syscall.Access(dir, accessExec) == nil
	d.BlockedAt = firstUntraversable(dir)
	d.ACL = readACL(dir)
	return d
}

// firstUntraversable 从根往下找第一个当前进程进不去的上级目录。
// 全都能进时返回空串 —— 说明问题就在目标目录自己身上，而不是路径链。
func firstUntraversable(dir string) string {
	clean := filepath.Clean(dir)
	parent := filepath.Dir(clean)
	if parent == clean {
		return ""
	}
	chain := make([]string, 0, 8)
	for p := parent; ; p = filepath.Dir(p) {
		chain = append(chain, p)
		if p == "/" || filepath.Dir(p) == p {
			break
		}
	}
	// chain 是自下而上的，检查要自上而下
	for i := len(chain) - 1; i >= 0; i-- {
		if err := syscall.Access(chain[i], accessExec); err != nil {
			return chain[i]
		}
	}
	return ""
}

// readACL 取 getfacl 原文（没有该命令或超时就返回空串）。
// 只用于诊断，不参与权限判定，所以失败一律静默。
func readACL(dir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "getfacl", "-p", "--absolute-names", dir).Output()
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(out))
	if len(s) > 2000 {
		s = s[:2000] + "…"
	}
	return s
}
