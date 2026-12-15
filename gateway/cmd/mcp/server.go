package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/sushazhi/fnos-qbittorrent/gateway/internal/qbtconf"
)

// Server 是 MCP 的 HTTP 入口。
//
// 并发模型与 Python 版一致：最多同时处理 maxWorkers 个请求，超限直接 503，
// 而不是无限接受连接（默认 http.Server 没有上限，几条慢连接就能把
// 内存与文件描述符打满）。请求本身很短，信号量只需覆盖 handler 时长。
type Server struct {
	sem  chan struct{}
	http *http.Server
	ln   net.Listener
}

// newServer 在 0.0.0.0:port 上监听并返回服务器。
func newServer(port int) (*Server, error) {
	ln, err := net.Listen("tcp", listenAddr(port))
	if err != nil {
		return nil, err
	}
	return newServerWithListener(ln), nil
}

// newServerWithListener 供测试注入随机端口（便于并发/HTTP 层用例）。
func newServerWithListener(ln net.Listener) *Server {
	s := &Server{
		sem: make(chan struct{}, maxWorkers),
		ln:  ln,
	}
	s.http = &http.Server{
		Handler: s,
		// 只发 Content-Length 不发 body 的连接必须被及时断开
		ReadHeaderTimeout: readTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	return s
}

// serve 阻塞到 ctx 取消（SIGTERM/SIGINT）或服务器出错。
func (s *Server) serve(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { _ = s.http.Close() })
	defer stop()
	return s.http.Serve(s.ln)
}

// ServeHTTP 实现并发上限 + CORS + 方法路由。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	default:
		// 与 Python 版逐字节一致：空 body + Connection: close
		w.Header().Set("Connection", "close")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}

	// MCP 客户端可能来自任意页面（浏览器直连），统一放开跨域；
	// 真正的保护是 API Key 鉴权。
	w.Header().Set("Access-Control-Allow-Origin", "*")

	switch r.Method {
	case http.MethodOptions:
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Api-Key, Mcp-Session-Id")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet, http.MethodHead:
		s.handleGet(w, r)
	case http.MethodPost:
		s.handlePost(w, r)
	case http.MethodDelete:
		// 本服务不签发 Mcp-Session-Id，没有会话可终止。规范要求「不支持会话管理」
		// 时回 405；早先回 501，个别客户端会当成服务端故障而不是「无会话」。
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusMethodNotAllowed)
	default:
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusNotImplemented)
	}
}

// isMcpPath 判断请求是否打到 /mcp（容忍客户端把地址写成 /mcp/）。
func isMcpPath(p string) bool {
	return strings.TrimRight(p, "/") == "/mcp"
}

// handleGet：Streamable HTTP 下服务端不主动推送（无 SSE），GET 一律 405。
func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	if isMcpPath(r.URL.Path) {
		s.rpcError(w, http.StatusMethodNotAllowed, -32000,
			"本服务仅支持 POST /mcp（Streamable HTTP，无 SSE 推送；OpenClaw 等客户端请显式指定 streamable-http 传输）")
		return
	}
	s.sendJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
}

// handlePost：鉴权 → 请求体校验 → JSON-RPC 分发。
func (s *Server) handlePost(w http.ResponseWriter, r *http.Request) {
	if !isMcpPath(r.URL.Path) {
		s.sendJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}

	// 鉴权先于读 body：失败时必须断开连接，否则未读的请求体会被
	// 当成下一个请求解析（HTTP/1.1 连接复用失配）。
	if msg := checkAuth(r); msg != "" {
		w.Header().Set("Connection", "close")
		s.sendJSON(w, http.StatusUnauthorized, map[string]any{"error": msg})
		return
	}

	// 请求体读取。ContentLength < 0 表示分块传输（chunked，无 Content-Length），
	// 不能当成空 body 丢掉：curl --data-binary @-、fetch(ReadableStream) 这类
	// 流式发 JSON 的客户端全靠这条路径，早先会直接 400 Parse error 连不上。
	var raw []byte
	switch {
	case r.ContentLength > maxBodyBytes:
		w.Header().Set("Connection", "close")
		s.sendJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "请求体过大"})
		return
	case r.ContentLength > 0:
		raw = make([]byte, r.ContentLength)
		if _, err := io.ReadFull(r.Body, raw); err != nil {
			// 客户端中途断开：已完成部分读取也不能当完整请求处理
			w.Header().Set("Connection", "close")
			s.rpcError(w, http.StatusBadRequest, -32700, "Parse error: 请求体不是合法 JSON")
			return
		}
	case r.ContentLength == 0:
		w.Header().Set("Connection", "close")
		s.rpcError(w, http.StatusBadRequest, -32700, "Parse error: 请求体不是合法 JSON")
		return
	default: // 分块：读完为止（封顶 maxBodyBytes+1 用于判定超限）
		var err error
		raw, err = io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
		if err != nil || len(raw) == 0 {
			w.Header().Set("Connection", "close")
			s.rpcError(w, http.StatusBadRequest, -32700, "Parse error: 请求体不是合法 JSON")
			return
		}
		if len(raw) > maxBodyBytes {
			w.Header().Set("Connection", "close")
			s.sendJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "请求体过大"})
			return
		}
	}

	var probe any
	if err := json.Unmarshal(raw, &probe); err != nil {
		s.rpcError(w, http.StatusBadRequest, -32700, "Parse error: 请求体不是合法 JSON")
		return
	}

	if _, isArray := probe.([]any); isArray {
		s.handleBatch(w, raw)
		return
	}

	obj, isObject := probe.(map[string]any)
	if !isObject {
		s.rpcError(w, http.StatusBadRequest, -32600, "Invalid Request: 缺少 jsonrpc 字段或格式错误")
		return
	}
	if v, _ := obj["jsonrpc"].(string); v != "2.0" {
		s.rpcError(w, http.StatusBadRequest, -32600, "Invalid Request: 缺少 jsonrpc 字段或格式错误")
		return
	}

	resp, ok := dispatch(obj)
	if !ok {
		// 纯通知（notifications/* 等）：202 空 body
		s.sendEmpty(w, http.StatusAccepted)
		return
	}
	s.sendJSON(w, http.StatusOK, resp)
}

// handleBatch 处理 JSON-RPC 批量消息。
//
// 与 Python 版一致：数组里非对象的元素静默跳过；全部是通知时回 202。
func (s *Server) handleBatch(w http.ResponseWriter, raw []byte) {
	var items []any
	if err := json.Unmarshal(raw, &items); err != nil {
		s.rpcError(w, http.StatusBadRequest, -32700, "Parse error: 请求体不是合法 JSON")
		return
	}
	responses := make([]any, 0, len(items))
	for _, item := range items {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if resp, has := dispatch(obj); has {
			responses = append(responses, resp)
		}
	}
	if len(responses) == 0 {
		s.sendEmpty(w, http.StatusAccepted)
		return
	}
	s.sendJSON(w, http.StatusOK, responses)
}

// checkAuth 校验请求来源；返回空串表示通过。
//
// 两条通道：配置了 Web API Key 时必须精确匹配（常量时间比较，避免按字节
// 早退泄露前缀）；未配置 Key 时只放行本机回环地址（MCP 对局域网可达，
// 不能让任意主机无凭据调用）。
func checkAuth(r *http.Request) string {
	key := apiKey()
	got := r.Header.Get("X-Api-Key")
	if auth := r.Header.Get("Authorization"); len(auth) >= 7 && strings.EqualFold(auth[:7], "bearer ") {
		if got == "" {
			got = strings.TrimSpace(auth[7:])
		}
	}
	if key != "" {
		if got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(key)) == 1 {
			return ""
		}
		return "未授权：请携带 qBittorrent 的 Web API Key（Authorization: Bearer <key> 或 X-Api-Key）。"
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && (host == "127.0.0.1" || host == "::1") {
		return ""
	}
	return "未授权：qBittorrent 尚未生成 Web API Key，请先在 VueTorrent（设置→WebUI→Web API Key）生成后重试。"
}

// apiKey 实时读取 Web API Key（按配置文件 mtime 缓存，轮换后无需重启）。
var apiKeyCache struct {
	mu    sync.Mutex
	key   string
	mtime time.Time
	valid bool
}

func apiKey() string {
	if configPath == "" {
		return ""
	}
	info, err := os.Stat(configPath)
	if err != nil {
		return ""
	}
	apiKeyCache.mu.Lock()
	defer apiKeyCache.mu.Unlock()
	if apiKeyCache.valid && info.ModTime().Equal(apiKeyCache.mtime) {
		return apiKeyCache.key
	}
	key := ""
	if b, err := os.ReadFile(configPath); err == nil {
		key = qbtconf.ParseAPIKey(string(b))
	}
	apiKeyCache.key, apiKeyCache.mtime, apiKeyCache.valid = key, info.ModTime(), true
	return key
}

// sendJSON 写 JSON 响应（显式 Content-Length，便于客户端判定边界）。
func (s *Server) sendJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		body = []byte(`{"error":"internal error"}`)
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// sendEmpty 写空 body 响应（202/204 用）。
func (s *Server) sendEmpty(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(status)
}
