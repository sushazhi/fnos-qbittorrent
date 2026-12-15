package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// wsHandshakeTimeout 与 Python 的 backend.settimeout(10) 对齐：拨号与
	// 读 101 响应都只给 10s。不设的话，后端"接了连接却不回话"会把
	// goroutine 永久挂住，几条这样的连接就能把代理拖垮。
	wsHandshakeTimeout = 10 * time.Second

	// wsKeepAliveIdle 对应 Python 的 TCP_KEEPIDLE=60。
	// WebSocket 可能长时间没有数据，不能设读超时，只能靠 TCP keepalive
	// 探测半开连接（客户端断网/手机待机后留下的死连接）。
	wsKeepAliveIdle = 60 * time.Second

	// wsMaxHeaderBytes 是上游握手响应的头部上限。Python 没设上限，
	// 但这里必须有：上游异常时无限 recv 会把内存吃光。
	wsMaxHeaderBytes = 64 << 10
)

// skipWSHeaders 是 WebSocket 握手时我们自己重写、不再透传的头（Python L2710）。
// cookie 也不透传：qBittorrent 的 WS 不靠 cookie 鉴权，少转发一个头更安全。
// authorization / x-api-key 同理：网关给 HTTP 注入的 Web API Key 只用于
// /api/v2 请求，WebSocket 握手不属于 API，带上去反而会被当成非法会话。
var skipWSHeaders = map[string]bool{
	"host":                   true,
	"connection":             true,
	"upgrade":                true,
	"sec-websocket-key":      true,
	"sec-websocket-version":  true,
	"sec-websocket-protocol": true,
	"origin":                 true,
	"cookie":                 true,
	"authorization":          true,
	"x-api-key":              true,
}

// handleWebSocket 用原始 TCP 隧道转发 WebSocket（Python L2674-2775）。
//
// 不用 http.ReverseProxy 之类的现成实现：qBittorrent 的 `/api/v2/sync/maindata`
// 之外的 WS 只需要字节直通，中间不做任何解析（不改帧、不做 ping/pong、不做掩码），
// 交给上层自己协商。101 之后两端就是一条透明的 TCP 管道。
func (gw *Gateway) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	target := stripAppPrefix(rawRequestTarget(r))
	backendAddr := gw.hostPort()

	// 先拨后端再劫持客户端：这样后端连不上/拒绝升级时还能用正常的
	// ResponseWriter 回 502，客户端拿到的是一份合法的 HTTP 错误响应。
	dialer := net.Dialer{Timeout: wsHandshakeTimeout}
	backend, err := dialer.Dial("tcp", backendAddr)
	if err != nil {
		logf("ws dial %s failed: %v", backendAddr, err)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	}
	// 隧道负责正常关闭；这里的 defer 只兜住中途失败的路径（重复 Close 无害）。
	defer func() { _ = backend.Close() }()

	// 握手响应头必须在限定时间内读完。
	_ = backend.SetDeadline(time.Now().Add(wsHandshakeTimeout))

	var sb strings.Builder
	sb.WriteString("GET ")
	sb.WriteString(target)
	sb.WriteString(" HTTP/1.1\r\n")
	fmt.Fprintf(&sb, "Host: %s\r\n", backendAddr)
	sb.WriteString("Upgrade: websocket\r\n")
	sb.WriteString("Connection: Upgrade\r\n")
	if key := r.Header.Get("Sec-WebSocket-Key"); key != "" {
		fmt.Fprintf(&sb, "Sec-WebSocket-Key: %s\r\n", key)
	}
	ver := r.Header.Get("Sec-WebSocket-Version")
	if ver == "" {
		ver = "13"
	}
	fmt.Fprintf(&sb, "Sec-WebSocket-Version: %s\r\n", ver)
	if proto := r.Header.Get("Sec-WebSocket-Protocol"); proto != "" {
		fmt.Fprintf(&sb, "Sec-WebSocket-Protocol: %s\r\n", proto)
	}
	fmt.Fprintf(&sb, "Origin: %s\r\n", gw.backendURL())
	for k, vs := range r.Header {
		if skipWSHeaders[strings.ToLower(k)] {
			continue
		}
		// 头值里的 CR/LF 已经被 net/http 的请求解析拦掉了，这里不会再被注入。
		for _, v := range vs {
			fmt.Fprintf(&sb, "%s: %s\r\n", k, v)
		}
	}
	sb.WriteString("\r\n")

	if _, err := io.WriteString(backend, sb.String()); err != nil {
		logf("ws send handshake to %s failed: %v", backendAddr, err)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	}

	// 逐行读到空行：必须保留原始字节，101 的头要"原样"回给浏览器。
	br := bufio.NewReaderSize(backend, 4096)
	var head []byte
	for !bytes.HasSuffix(head, []byte("\r\n\r\n")) {
		line, err := br.ReadBytes('\n')
		head = append(head, line...)
		if err != nil {
			logf("ws read handshake response failed: %v", err)
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
			return
		}
		if len(head) > wsMaxHeaderBytes {
			logf("ws handshake response too large from %s", backendAddr)
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
			return
		}
	}

	hdrEnd := bytes.Index(head, []byte("\r\n\r\n"))
	if hdrEnd < 0 {
		logf("ws malformed handshake response from %s", backendAddr)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	}
	hdrRaw := head[:hdrEnd]
	// 后端有可能把第一帧和响应头一起发过来，这截字节必须原样转给客户端。
	remaining := head[hdrEnd+4:]

	// 状态行取第二段；解析不出来时按 Python 的默认值 101 处理。
	status := http.StatusSwitchingProtocols
	lineEnd := bytes.IndexByte(hdrRaw, '\n')
	if lineEnd < 0 {
		lineEnd = len(hdrRaw)
	}
	statusLine := strings.TrimRight(string(hdrRaw[:lineEnd]), "\r")
	if parts := strings.SplitN(statusLine, " ", 3); len(parts) >= 2 {
		if code, err := strconv.Atoi(parts[1]); err == nil {
			status = code
		}
	}
	if status != http.StatusSwitchingProtocols {
		// 后端拒绝升级（401/403/404 等）：按契约统一回 502，
		// 不把上游的状态码和 body 隧道给客户端。
		logf("ws upgrade refused by backend: %d %s", status, target)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	}

	// 握手完成，取消截止时间：长连接不该被任何超时杀掉。
	_ = backend.SetDeadline(time.Time{})

	hj, ok := w.(http.Hijacker)
	if !ok {
		logf("ws hijack unsupported for %s", target)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	}
	clientConn, brw, err := hj.Hijack()
	if err != nil {
		logf("ws hijack failed: %v", err)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	}
	defer func() { _ = clientConn.Close() }()

	// 状态行 + 响应头原样写回，补上被我们切掉的结尾 CRLFCRLF。
	if brw.Writer.Buffered() > 0 {
		_ = brw.Writer.Flush()
	}
	if _, err := clientConn.Write(hdrRaw); err != nil {
		return
	}
	if _, err := clientConn.Write([]byte("\r\n\r\n")); err != nil {
		return
	}
	if len(remaining) > 0 {
		if _, err := clientConn.Write(remaining); err != nil {
			return
		}
	}

	// 劫持返回的 bufio.Reader 里可能已经缓冲了客户端提前发来的字节
	// （有些客户端不等 101 就发首帧）。这些字节必须补发给后端，否则会丢帧。
	// 只读 Buffered() 这么多字节，不会触发新的系统调用；读空之后
	// 直接对原始连接做 io.Copy 才不会和缓冲竞争。
	if n := brw.Reader.Buffered(); n > 0 {
		buffered := make([]byte, n)
		if _, err := io.ReadFull(brw.Reader, buffered); err == nil {
			if _, err := backend.Write(buffered); err != nil {
				return
			}
		}
	}

	tcpKeepAlive(clientConn)
	tcpKeepAlive(backend)

	tunnelBidirectional(clientConn, backend)
}

// tunnelBidirectional 把客户端与后端两条连接双向打通（Python _tunnel_sock）。
//
// 与 Python 一致：任意一端读到 EOF/出错就立刻关掉两端，让另一个方向的
// io.Copy 也马上返回。只关单向的话，另一边会一直阻塞在 Read 上，
// goroutine 和 fd 都泄漏。
func tunnelBidirectional(client, backend net.Conn) {
	var once sync.Once
	closeBoth := func() {
		once.Do(func() {
			_ = client.Close()
			_ = backend.Close()
		})
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(backend, client)
		closeBoth()
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(client, backend)
		closeBoth()
	}()
	wg.Wait()
}

// tcpKeepAlive 开启 TCP keepalive。
//
// 只对 *net.TCPConn 生效；劫持出来的连接与后端连接都是 TCP，
// 但类型断言失败时静默跳过（不影响隧道功能，只是少了半开检测）。
func tcpKeepAlive(c net.Conn) {
	tc, ok := c.(*net.TCPConn)
	if !ok {
		return
	}
	_ = tc.SetKeepAlive(true)
	_ = tc.SetKeepAlivePeriod(wsKeepAliveIdle)
}
