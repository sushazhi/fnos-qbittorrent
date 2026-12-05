// Command qbittorrent-mcp 是 qBittorrent 的 MCP 服务（Streamable HTTP 传输）。
//
//	AI 客户端 --HTTP POST /mcp (JSON-RPC 2.0)--> 本服务 --HTTP--> qBittorrent WebUI API (127.0.0.1)
//
// 鉴权用 qBittorrent 的「Web API Key」：请求头 Authorization: Bearer <key> 或
// X-Api-Key: <key>，Key 每次请求实时从 qBittorrent.conf 读取（轮换即生效）；
// 未配置 Key 时仅放行本机回环地址。
//
// 由网关代理（qbittorrent-gateway）按 mcp.conf 拉起与热重启，通常不需要手工运行。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const (
	serverName    = "qbittorrent-mcp"
	serverVersion = "1.0.0"

	// maxBodyBytes 与 Python 版一致：MCP 请求都是小 JSON，1MB 足够，
	// 防止构造超大 body 吃内存。
	maxBodyBytes = 1 << 20
	// maxWorkers 是并发上限：默认 http.Server 不限制并发，几条慢连接
	// 就能把内存/文件描述符打满；超限直接 503。
	maxWorkers = 32
	// readTimeout 与 Python 的 socket 超时一致：只发 Content-Length 不发
	// body 的连接必须被及时断开。
	readTimeout = 15 * time.Second
)

var usage = `用法: qbittorrent-mcp --port <端口> --config <qBittorrent.conf> [--webui-port 8080] [--allow-dangerous]

  --port             MCP 服务监听端口（建议 WebUI 端口 +1）
  --config           qBittorrent.conf 路径（读取 Web API Key）
  --webui-port       qBittorrent WebUI 端口（默认 8080）
  --allow-dangerous  允许高危操作（删除/启停任务），默认禁用
`

// 进程级配置：由 main 解析命令行后填充，工具实现与鉴权直接读取。
var (
	webuiPort      = 8080
	configPath     string
	allowDangerous bool
)

func main() {
	var (
		port     int
		cfgPath  string
		webuiArg int
		danger   bool
	)
	flag.IntVar(&port, "port", 0, "MCP 服务监听端口")
	flag.StringVar(&cfgPath, "config", "", "qBittorrent.conf 路径")
	flag.IntVar(&webuiArg, "webui-port", 8080, "qBittorrent WebUI 端口")
	flag.BoolVar(&danger, "allow-dangerous", false, "允许高危操作")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()

	if port <= 0 || port > 65535 || cfgPath == "" {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	webuiPort = webuiArg
	configPath = cfgPath
	allowDangerous = danger

	srv, err := newServer(port)
	if err != nil {
		logf("listen %d failed: %v", port, err)
		os.Exit(1)
	}
	logf("started: http://0.0.0.0:%d/mcp (webui=%d, config=%s, allow_dangerous=%v)",
		port, webuiPort, configPath, allowDangerous)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := srv.serve(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logf("server error: %v", err)
		os.Exit(1)
	}
}

// logf 写 stderr：MCP 作为网关子进程运行，stdout/stderr 都被重定向到应用日志。
func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[mcp] "+format+"\n", args...)
}

// listenAddr 返回监听地址；单独抽出来便于测试用固定地址。
func listenAddr(port int) string {
	return net.JoinHostPort("0.0.0.0", fmt.Sprint(port))
}
