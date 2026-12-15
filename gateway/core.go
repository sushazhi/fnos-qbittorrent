// Package main 实现 fnOS 统一网关的 qBittorrent WebUI 反向代理。
//
// 进程模型：由 cmd/main 以 `qbittorrent-gateway run <sock> <host> <port> [config]`
// 拉起，监听应用目录下的 Unix socket，把请求转发到 127.0.0.1:<WebUI 端口>。
// 该文件只放「跨模块共享」的常量、Gateway 聚合结构与少量公共方法，
// 具体实现分散在 proxy.go / inject.go / api.go 等文件里。
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// appPrefix 是 fnOS 统一网关为应用分配的外部路径前缀。
	appPrefix = "/app/qBittorrent-VueTorrent"

	// maxBodyBytes 与 Python 版保持一致：JSON / 表单 / .torrent 上传都远小于此值。
	maxBodyBytes = 64 << 20

	// longCacheValue 用于 /assets/ 下内容哈希命名的静态资源（文件名变即内容变）。
	longCacheValue = "public, max-age=31536000, immutable"

	// homeCSP 由代理自己下发，避免后端 CSP 与 frame-ancestors 冲突导致 iframe 打不开。
	homeCSP = "default-src 'self' 'unsafe-inline' 'unsafe-eval' data: blob:; " +
		"frame-ancestors *; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline';"

	// trimSocketPath 是 fnOS 后端开放 API 的 Unix socket。
	trimSocketPath = "/var/run/trim_open_gateway_apiscope.socket"
)

// appName 是 manifest 的包标识，从统一网关路径前缀推导，避免重复维护。
var appName = path.Base(appPrefix)

// Gateway 聚合代理进程的全部运行期状态。
//
// 并发约定：Gateway 会被多个连接 goroutine 同时访问，所有可变字段必须由
// 各自的互斥量保护；只读字段（sockPath/targetHost/configPath/apiToken）在
// 构造后不再修改。
type Gateway struct {
	sockPath   string
	targetHost string
	configPath string

	// 动态端口发现：qBittorrent 在 WebUI 里改端口后无需重启代理。
	curPort  int
	portMu   sync.Mutex
	portSeen time.Time

	// 静态资源 LRU 缓存（按总字节数控制）。
	static *StaticCache

	// 注入后的首页 HTML 缓存（key 带 UI 签名）。
	htmlMu    sync.Mutex
	htmlCache map[string][]byte

	// UI 签名（AlternativeUIEnabled|RootFolder），按配置文件 mtime 缓存。
	uiSigMu sync.Mutex
	uiSig   string
	uiSigAt time.Time
	uiSigOK bool

	// 代理自有 /api 端点的调用凭证，每次进程启动随机生成并随页面下发。
	apiToken string

	mcp  *MCPSupervisor
	trim *TrimClient

	// 注入脚本缓存：首次请求时构建，之后只读。
	injectMu sync.Mutex
	injectJS []byte

	// 系统语言：环境变量优先，其次 fnOS 开放 API（只查一次，含失败结果）。
	sysLangMu   sync.Mutex
	sysLangDone bool
	sysLangRaw  string

	// 直连 qBittorrent WebUI API 的鉴权状态。LocalHostAuth=false 时裸请求
	// 就能通；一旦用户（或旧配置）把本地免认证关掉、或开着 CSRF 校验，
	// 裸请求会被 403 掉——那正是「网关写不进去、路径看起来被重置」的来源。
	// 这里缓存一次协商结果（Web API Key / 登录 Cookie），后续请求直接复用。
	//
	// 用 atomic.Value 存不可变快照：doQbtAPI 一次读出 mode+token 的完整组合，
	// 不会出现「读到 mode=bearer、再去取 token 时已被协商逻辑清空」的错位。
	qbtAuth atomic.Value // 存 qbtAuthState（值，非指针）
	// 协商合流：401 并发到来时只让一个请求去协商，其余等它结果。
	qbtNegotiateMu sync.Mutex
	qbtNegotiateIn bool

	// Web API Key 缓存（按 qBittorrent.conf 的 mtime）。转发路径每个 /api/v2
	// 请求都要问一次 Key，不能每次都读盘；mtime 一变（面板里轮换、手工改）
	// 立刻重读，见 config.go 的 webAPIKey。
	apiKeyMu  sync.Mutex
	apiKeyVal string
	apiKeyAt  time.Time

	// 「网关替浏览器完成鉴权」的探测状态，见 apiauth.go。
	keyAuth keyAuthState

	// 当前 qBittorrent 真正认识的 preferences 键集合（30 秒缓存）。
	// 前端（VueTorrent）总是把整份 preferences 发回来，里面难免带着这个版本
	// 已经不认识的键；qBittorrent 对未知键的处理并不保证「只忽略它」，
	// 严重时会整份丢弃，表现为「点保存什么都没变」。有了这份集合就能先剔掉。
	prefKeysMu sync.Mutex
	prefKeys   map[string]bool
	prefKeysAt time.Time
	// 刷新合流：缓存过期时只让一个请求去拉，其余等它写回（close 通知）。
	prefKeysRefreshing bool
	prefKeysDone       chan struct{}
}

// qbtAuthState 记录与 qBittorrent 协商出来的鉴权方式。
// mode 为空表示还没协商出可用方式（仍按裸请求处理）。
type qbtAuthState struct {
	mode   string // "bearer" | "cookie" | ""
	token  string // bearer 模式下的 Web API Key
	cookie string // cookie 模式下的 Cookie 头
}

// g 是进程内唯一实例，供各文件的 handler 使用。
var g *Gateway

func newGateway(sockPath, targetHost string, port int, configPath string) *Gateway {
	gw := &Gateway{
		sockPath:   sockPath,
		targetHost: targetHost,
		configPath: configPath,
		curPort:    port,
		static:     newStaticCache(16 << 20),
		htmlCache:  make(map[string][]byte),
		apiToken:   newAPIToken(),
	}
	gw.trim = newTrimClient()
	gw.mcp = newMCPSupervisor(gw)
	return gw
}

// newAPIToken 生成 32 字符的 URL-safe token（与 Python 的 token_urlsafe(24) 等长）。
func newAPIToken() string {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand 失败极罕见；退化为时间戳，保证进程仍能启动。
		return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

// hostPort 返回当前后端地址（端口每 5s 从配置文件重读一次）。
func (gw *Gateway) hostPort() string {
	return fmt.Sprintf("%s:%d", gw.targetHost, gw.targetPort())
}

// targetPort 返回当前 qBittorrent WebUI 端口。
//
// 不做无条件读文件：WebUI 请求很密，按 5s 节流即可满足"改端口后自动跟随"，
// 又不会把配置文件读成热点。
func (gw *Gateway) targetPort() int {
	gw.portMu.Lock()
	defer gw.portMu.Unlock()
	if gw.configPath != "" && time.Since(gw.portSeen) > 5*time.Second {
		gw.portSeen = time.Now()
		if txt, err := os.ReadFile(gw.configPath); err == nil {
			if p, ok := parseConfigPort(string(txt)); ok {
				gw.curPort = p
			}
		}
	}
	return gw.curPort
}

// backendURL 是转发给 qBittorrent 时使用的 Origin 值。
func (gw *Gateway) backendURL() string {
	return "http://" + gw.hostPort()
}

// writeJSON 是代理自有 API 的统一响应出口。
// 与 Python 版一致：UTF-8、不转义 HTML 字符、显式 Content-Length。
func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := jsonMarshalNoEscape(v)
	if err != nil {
		http.Error(w, `{"success":false,"error":"encode failed"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// jsonMarshalNoEscape 序列化 JSON 且不转义 <>&（前端会把这些字符串直接塞进 DOM）。
func jsonMarshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	// Encode 会追加换行，去掉以保持与 Python json.dumps 一致的字节长度。
	out := buf.Bytes()
	if n := len(out); n > 0 && out[n-1] == '\n' {
		out = out[:n-1]
	}
	return out, nil
}
