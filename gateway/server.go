package main

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// staleDialTimeout 是判断残留 socket 是否还有实例在服务的最长等待时间。
// 直接"文件存在就删"会让两个并发启动的实例互相踩掉对方的 socket；
// 这里先用 300ms 连一下，能连上就说明另有实例在监听，直接拒绝启动。
const staleDialTimeout = 300 * time.Millisecond

// runGateway 是本进程的主循环：建 Gateway、处理残留 socket、监听 Unix socket、
// 起 HTTP 服务，收到 SIGTERM/SIGINT 或服务退出时完成清理后返回。
//
// 调用方（main）负责把返回的 error 写日志并转成退出码；返回 nil 表示正常停止。
func runGateway(sockPath, host string, port int, configPath string) error {
	if sockPath == "" {
		return errors.New("empty socket path")
	}

	// newGateway 已经在 core.go 里装配好 static/trim/mcp，这里只发布实例
	gw := newGateway(sockPath, host, port, configPath)
	g = gw
	logf("gateway 启动：包版本=%s upstream=%s:%d config=%s", gatewayVersion, host, port, configPath)

	if err := clearStaleSocket(sockPath); err != nil {
		return err
	}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", sockPath, err)
	}
	// fnOS 统一网关以非 root 身份连这个 socket，必须放开到 0660 才能被代理进程访问。
	// chmod 失败不阻止启动：socket 已经可用，只是可能连不上，记日志比整进程退出更好排查。
	if cerr := os.Chmod(sockPath, 0o660); cerr != nil {
		logf("chmod %s 0660 failed: %v", sockPath, cerr)
	}

	srv := &http.Server{
		Handler: gw,
		// 只限制读头与空闲连接，避免慢速连接长期占住 handler；
		// 刻意不设 WriteTimeout——SSE、大文件下载和 WebSocket 隧道都会被写超时误杀。
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// 清理只允许执行一次：信号路径和 Serve 返回路径都可能触发
	var stopOnce sync.Once
	shutdown := func() {
		stopOnce.Do(func() {
			// 先停 MCP：它由本进程托管，代理退出后留着会变孤儿并占住端口
			gw.mcp.Stop()
			_ = srv.Close()
			if rerr := os.Remove(sockPath); rerr != nil && !os.IsNotExist(rerr) {
				logf("remove socket %s failed: %v", sockPath, rerr)
			}
		})
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	logf("gateway started: %s -> %s:%d", sockPath, host, port)

	// 预热系统语言：环境变量缺失时会走开放 API 的 Unix socket 往返，
	// 放到后台避免第一次页面请求同步阻塞在 socket 往返上
	go gw.rawSystemLanguage()
	// MCP 由本进程按 mcp.conf 拉起/热重启，启动即 Ensure 一次
	gw.mcp.Ensure()

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.Serve(ln)
	}()

	select {
	case sig := <-sigCh:
		logf("received signal %v, shutting down", sig)
		shutdown()
		return nil
	case err := <-serveErr:
		shutdown()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve: %w", err)
		}
		return nil
	}
}

// clearStaleSocket 处理上次异常退出留下的 socket 文件。
//
// 必须先探测再删除：如果 socket 还能连上，说明另一个实例仍在服务，删掉它的 socket
// 会让它变成"活着但连不上"的僵尸，正确做法是拒绝启动并给出明确错误。
func clearStaleSocket(sockPath string) error {
	if _, err := os.Lstat(sockPath); err != nil {
		// 没有残留文件（stat 报权限等其他错误也交给 net.Listen 报真实原因）
		return nil
	}
	if conn, err := net.DialTimeout("unix", sockPath, staleDialTimeout); err == nil {
		_ = conn.Close()
		return fmt.Errorf("another gateway is already listening on %s", sockPath)
	}
	if err := os.Remove(sockPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale socket %s: %w", sockPath, err)
	}
	logf("removed stale socket %s", sockPath)
	return nil
}
