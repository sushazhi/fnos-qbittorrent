package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// gatewayUsage 同时列出新子命令形式与旧的 Python 位置参数形式。
// cmd/main 目前仍在用旧形式拉起进程，切换二进制时不能要求脚本同步改动。
// gatewayVersion 是 fpk 包版本（x.y.z-N），由 build.py 通过 -ldflags "-X main.gatewayVersion=..." 注入。
// 启动日志和页面 window.__qbPkgVersion 都输出它，便于确认设备上实际生效的是哪一次构建。
var gatewayVersion = "dev"

const gatewayUsage = `用法:
  qbittorrent-gateway run <socket> <host> <port> [config]
  qbittorrent-gateway password-hash [<password>]
  qbittorrent-gateway password-check <password> <hash>
  qbittorrent-gateway probe-port <addr> <port>
  qbittorrent-gateway verify-api-key <port> <key>
  qbittorrent-gateway -h | --help

兼容旧的位置参数形式（argv[1] 不是已知子命令时按 run 处理）:
  qbittorrent-gateway <socket> <host> <port> [config]

password-hash 不带参数时从 stdin 读取口令（只去掉行尾 CR/LF，口令里的前后空格有效），
输出形如 @ByteArray(base64(salt):base64(dk)) 的单行结果。
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, gatewayUsage)
		os.Exit(1)
	}

	cmd := os.Args[1]
	rest := os.Args[2:]
	switch cmd {
	case "run":
		os.Exit(cmdRun(rest))
	case "password-hash":
		os.Exit(cmdPasswordHash(rest))
	case "password-check":
		os.Exit(cmdPasswordCheck(rest))
	case "probe-port":
		os.Exit(cmdProbePort(rest))
	case "verify-api-key":
		os.Exit(cmdVerifyAPIKey(rest))
	case "-h", "--help":
		fmt.Fprint(os.Stdout, gatewayUsage)
		os.Exit(0)
	}

	// 落到这里说明 argv[1] 不是已知子命令：按旧的位置参数形式当作 run 参数。
	// 旧形式里 argv[1] 是 socket 路径，不可能与上面的子命令名撞车。
	os.Exit(cmdRun(os.Args[1:]))
}

// cmdRun 解析 <sock> <host> <port> [config] 并阻塞在网关主循环里。
// 返回进程退出码：0 正常停止，1 参数或运行期错误（与旧 Python 进程的语义一致）。
func cmdRun(args []string) int {
	if len(args) < 3 {
		fmt.Fprint(os.Stderr, gatewayUsage)
		return 1
	}
	sockPath := args[0]
	if sockPath == "" {
		// 空 socket 路径按用法错误处理，退出 1
		fmt.Fprint(os.Stderr, gatewayUsage)
		return 1
	}
	host := args[1]
	port, err := strconv.Atoi(strings.TrimSpace(args[2]))
	if err != nil {
		logf("invalid port %q: %v", args[2], err)
		return 1
	}
	configPath := ""
	if len(args) > 3 {
		configPath = args[3]
	}

	if err := runGateway(sockPath, host, port, configPath); err != nil {
		logf("gateway exit: %v", err)
		return 1
	}
	return 0
}

// cmdPasswordHash 生成 qBittorrent 兼容的口令哈希。
// 口令可来自 argv[2]，也可从 stdin 管道读入（不进 ps，更安全）。
func cmdPasswordHash(args []string) int {
	password := ""
	if len(args) > 0 {
		if args[0] == "-h" || args[0] == "--help" {
			fmt.Fprint(os.Stdout, gatewayUsage)
			return 0
		}
		password = args[0]
	} else {
		// 交互终端且没给参数时不读 stdin：否则命令会静默挂住等回车。
		// 与 qBittorrent 安装脚本的历史约定一致：没有参数且 stdin 是终端时不读 stdin。
		if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			fmt.Fprint(os.Stderr, gatewayUsage)
			os.Exit(1)
		}
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			logf("read password from stdin: %v", err)
			return 1
		}
		// 只去行尾 CR/LF：TrimSpace 会吞掉用户口令里有意的前后空格与制表符
		password = strings.TrimRight(string(data), "\r\n")
	}

	if password == "" {
		fmt.Fprint(os.Stderr, gatewayUsage)
		return 1
	}
	fmt.Println(generatePasswordHash(password))
	return 0
}

// cmdPasswordCheck 校验口令，输出与历史脚本约定一致（OK / MISMATCH）：
// 匹配打印 OK 退出 0，不匹配打印 MISMATCH 退出 1。
func cmdPasswordCheck(args []string) int {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "用法: qbittorrent-gateway password-check <password> <hash>")
		return 1
	}
	if verifyPasswordHash(args[0], args[1]) {
		fmt.Println("OK")
		return 0
	}
	fmt.Println("MISMATCH")
	return 1
}

// cmdProbePort 把 probePort 的结果直接当退出码：
// 0 可用、1 被占用、2 地址不可用（cmd/main 会把 2 当成"非占用"继续找下一个端口）。
func cmdProbePort(args []string) int {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "用法: qbittorrent-gateway probe-port <addr> <port>")
		return 2
	}
	port, err := strconv.Atoi(strings.TrimSpace(args[1]))
	if err != nil {
		logf("invalid port %q: %v", args[1], err)
		return 2
	}
	return probePort(args[0], port)
}
