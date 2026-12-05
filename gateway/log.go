package main

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// logf 是进程统一日志出口。
//
// 格式与 Python 版 logging.basicConfig(format="[%(asctime)s] %(message)s",
// datefmt="%Y-%m-%d %H:%M:%S", stream=sys.stderr) 完全一致，因此 cmd/main 里
// 现有的日志收集方式不需要改动。HTTP handler goroutine 与 MCP 生命周期回调
// 会并发写日志，用互斥量串行化，避免多行日志互相穿插。
func logf(format string, args ...any) {
	msg := format
	if len(args) > 0 {
		// 只有带参数时才 Sprintf：Python 的 logging 在无参数时不会对 message
		// 做 % 格式化，这样日志里出现裸 % 也不会变成 RuntimeError/%!s(MISSING)。
		msg = fmt.Sprintf(format, args...)
	}
	line := "[" + time.Now().Format("2006-01-02 15:04:05") + "] " + msg + "\n"

	logMu.Lock()
	defer logMu.Unlock()
	// stderr 写失败（例如日志管道已关闭）没法再报错，忽略即可，不能因此中断服务。
	_, _ = os.Stderr.WriteString(line)
}

var logMu sync.Mutex
