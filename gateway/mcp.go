package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// mcpShutdownGrace 与 Python 版一致：SIGTERM 后给它 5s 收尾，再 SIGKILL。
// 必须等进程真正退出：不回收会留下僵尸，旧进程还占着端口，
// 紧接着拉起的新实例会 EADDRINUSE。
const mcpShutdownGrace = 5 * time.Second

// errMCPConfUnknown 在代理没有按约定参数启动（拿不到 CONFIG_PATH）时返回，
// 让接口能给出可读文案而不是 panic（Python 版这里会抛异常）。
var errMCPConfUnknown = errors.New("配置文件路径未知，无法写入 MCP 配置")

// mcpConf 是 mcp.conf 的解析结果。
type mcpConf struct {
	enabled        bool
	port           int
	allowDangerous bool
}

// mcpProc 包住一次 MCP 子进程，并保证 cmd.Wait 只被调用一次。
//
// 为什么单独包一层：Wait 既负责回收僵尸，也是 Stop 判断「已经退出」的唯一信号。
// 若 Stop 自己 Wait、后台又没人 Wait，进程自然退出后就变僵尸；反之两处都 Wait
// 会返回 "wait already called"。因此进程一启动就派一个 goroutine Wait，Stop 只等
// done 通道。
type mcpProc struct {
	cmd  *exec.Cmd
	done chan struct{}
}

// MCPSupervisor 按 mcp.conf 托管 qbittorrent-mcp 子进程（热重启）。
type MCPSupervisor struct {
	gw   *Gateway
	mu   sync.Mutex
	proc *mcpProc
}

func newMCPSupervisor(gw *Gateway) *MCPSupervisor {
	return &MCPSupervisor{gw: gw}
}

// mcpConfPath 返回 MCP 配置文件路径：与 qBittorrent.conf 同目录，
// 独立存放避免被 qB 重写配置时丢弃。CONFIG_PATH 未知时返回空串。
func (gw *Gateway) mcpConfPath() string {
	if gw.configPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(gw.configPath), "mcp.conf")
}

// readMCPConf 解析 mcp.conf；文件缺失/不可读/单行非法都退回默认值，
// 因为这是「是否启动一个可选服务」的开关，读失败应当表现为关闭而不是报错。
func (gw *Gateway) readMCPConf() mcpConf {
	var cfg mcpConf
	conf := gw.mcpConfPath()
	if conf == "" {
		return cfg
	}
	f, err := os.Open(conf)
	if err != nil {
		return cfg
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, _ := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		switch strings.TrimSpace(k) {
		case "MCP_ENABLED":
			cfg.enabled = strings.ToLower(strings.TrimSpace(v)) == "true"
		case "MCP_PORT":
			if p, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				cfg.port = p
			}
		case "MCP_ALLOW_DANGEROUS":
			cfg.allowDangerous = strings.ToLower(strings.TrimSpace(v)) == "true"
		}
	}
	return cfg
}

// writeMCPConf 覆盖写入 mcp.conf（三行定长格式，与 Python 版字节一致）。
func (gw *Gateway) writeMCPConf(enabled bool, port int, allowDangerous bool) error {
	conf := gw.mcpConfPath()
	if conf == "" {
		return errMCPConfUnknown
	}
	if dir := filepath.Dir(conf); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	text := fmt.Sprintf("MCP_ENABLED=%s\nMCP_PORT=%d\nMCP_ALLOW_DANGEROUS=%s\n",
		mcpBoolText(enabled), port, mcpBoolText(allowDangerous))
	return os.WriteFile(conf, []byte(text), 0o644)
}

func mcpBoolText(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// Ensure 按 mcp.conf 拉起/停止 MCP 子进程（代理启动与配置变更时调用）。
//
// 顺序固定为「先停旧、再起新」：同一端口只能有一个监听者，先起新会必然
// EADDRINUSE；停止失败也必须继续（进程可能已经自己退出）。
func (s *MCPSupervisor) Ensure() {
	s.mu.Lock()
	defer s.mu.Unlock()

	cfg := s.gw.readMCPConf()
	s.stopLocked()
	if !cfg.enabled {
		logf("mcp server disabled, skip spawn")
		return
	}
	// MCP 服务与网关同为架构相关的静态二进制，按本进程架构选文件名。
	binary := ""
	if exe, err := os.Executable(); err == nil {
		binary = filepath.Join(filepath.Dir(exe), "qbittorrent-mcp-"+mcpArch())
	}
	if binary == "" {
		logf("qbittorrent-mcp binary not found, skip spawn")
		return
	}
	if _, err := os.Stat(binary); err != nil {
		logf("qbittorrent-mcp binary not found, skip spawn")
		return
	}

	webuiPort := s.gw.targetPort()
	port := cfg.port
	if port == 0 {
		// 缺省 MCP 端口 = WebUI 端口 + 1，与文档和设置面板默认值一致
		port = webuiPort + 1
	}
	args := []string{
		"--port", strconv.Itoa(port),
		"--config", s.gw.configPath,
		"--webui-port", strconv.Itoa(webuiPort),
	}
	if cfg.allowDangerous {
		args = append(args, "--allow-dangerous")
	}
	cmd := exec.Command(binary, args...)
	// stdout/stderr 直接继承到本进程的 stderr，MCP 日志才会出现在网关日志里
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		logf("spawn mcp server failed: %v", err)
		return
	}
	proc := &mcpProc{cmd: cmd, done: make(chan struct{})}
	go func() {
		// 唯一的 Wait：进程自己退出时也要被回收，避免僵尸；
		// 顺手清掉 s.proc，让 Running() 能如实报告「未运行」。
		_ = cmd.Wait()
		close(proc.done)
		s.mu.Lock()
		if s.proc == proc {
			s.proc = nil
		}
		s.mu.Unlock()
	}()
	s.proc = proc
	logf("mcp server spawned (pid %d, port %d, allow_dangerous=%v)", cmd.Process.Pid, port, cfg.allowDangerous)
}

// Running 报告 MCP 子进程当前是否存活（供 /api/mcp/config 的 running 字段使用）。
// 不能只看 s.proc 非空：进程自然退出后 done 已关闭但字段可能还没被清理。
func (s *MCPSupervisor) Running() bool {
	s.mu.Lock()
	proc := s.proc
	s.mu.Unlock()
	if proc == nil {
		return false
	}
	select {
	case <-proc.done:
		return false
	default:
		return true
	}
}

// mcpArch 返回 MCP 二进制文件名里的架构后缀（与 build.py / CI 的命名一致）。
func mcpArch() string {
	if runtime.GOARCH == "arm64" {
		return "arm64"
	}
	return "amd64"
}

// Stop 终止并等待 MCP 子进程退出（代理退出时调用）。
func (s *MCPSupervisor) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopLocked()
}

// stopLocked 是 Stop 的无锁实现，调用方必须已持有 s.mu。
func (s *MCPSupervisor) stopLocked() {
	proc := s.proc
	s.proc = nil
	if proc == nil || proc.cmd.Process == nil {
		return
	}
	pid := proc.cmd.Process.Pid
	_ = proc.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-proc.done:
	case <-time.After(mcpShutdownGrace):
		_ = proc.cmd.Process.Kill()
		select {
		case <-proc.done:
		case <-time.After(mcpShutdownGrace):
			// 极端情况（不可中断的进程）也只能放弃，否则代理无法退出
			logf("mcp server pid %d did not exit after SIGKILL", pid)
			return
		}
	}
	logf("mcp server terminated (pid %d)", pid)
}
