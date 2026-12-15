package main

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 上游连接
// ---------------------------------------------------------------------------

// upstreamTransport 是全进程共享的上游 HTTP 连接池。
//
// 对应 Python 的 ConnectionPool：最多 10 条空闲连接、90s 空闲回收。
// 之所以包级共享而不是每个请求新建：qBittorrent WebUI 一次刷新要发几十个
// 请求，反复握手在远程链路上非常贵。
//
// DialContext 每次调用都重新取 gw.hostPort()：用户在 qBittorrent 里改端口后
// 代理必须立刻跟到新端口。net/http 的连接池以 addr（也就是 host:port）为 key，
// 端口一变 key 就变，旧端口的连接自然不会被复用，等价于 Python 的 ensure_port。
var upstreamTransport = &http.Transport{
	DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		target := addr
		if g != nil {
			target = g.hostPort()
		}
		// 与 Python 的 HTTPConnection(..., timeout=30) 对齐：拨号最多等 30s。
		d := net.Dialer{Timeout: 30 * time.Second}
		return d.DialContext(ctx, network, target)
	},
	// 关掉 Go 的自动解压与自动 Accept-Encoding：压缩/解压必须由我们决定。
	// HTML 要解压后改写，静态资源与流式响应则原样透传（头部也要自己过滤）。
	DisableCompression: true,
	// 上游是 qBittorrent，只跑明文 HTTP/1.1；禁掉 h2，避免协议升级带来的歧义。
	ForceAttemptHTTP2:   false,
	MaxIdleConns:        10,
	MaxIdleConnsPerHost: 10,
	IdleConnTimeout:     90 * time.Second,
	// Python 的连接有 30s socket 超时，后端卡住不回首部就会失败。
	// 这里只限制"等响应头"，不限制 body 读取，免得大文件下载被误杀。
	ResponseHeaderTimeout: 30 * time.Second,
}

// skipRequestHeaders 是转发给后端时要丢弃的请求头（Python L2365-2370）。
//
// host 由 req.Host 单独承载；connection/transfer-encoding 是 hop-by-hop；
// accept-encoding 我们自己声明；origin/referer 要改写成后端地址；
// date/server 会被本进程重新生成，透传过去会出现两个同名头。
//
// authorization / x-api-key 必须丢弃：网关替浏览器认证时用的是自己的 Web API
// Key（见 apiauth.go），浏览器送来的凭据既不该透传，也不能让它覆盖注入值。
var skipRequestHeaders = map[string]bool{
	"host":              true,
	"connection":        true,
	"transfer-encoding": true,
	"accept-encoding":   true,
	"origin":            true,
	"referer":           true,
	"date":              true,
	"server":            true,
	"authorization":     true,
	"x-api-key":         true,
}

// ---------------------------------------------------------------------------
// 入口
// ---------------------------------------------------------------------------

// ServeHTTP 是 http.Server 的 Handler 入口。
//
// 这里额外套一层 recover：反代路径上会碰到上游返回的任意畸形数据，
// 任何一个漏掉的切片越界都会让客户端收到一个空响应（Go 只杀当前 goroutine），
// 统一降级成 502 更可控。
func (gw *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hijacked := false
	defer func() {
		if rec := recover(); rec != nil {
			logf("panic while handling %s %s: %v", r.Method, r.URL.Path, rec)
			// 连接已被 WebSocket 隧道接管时不能再碰 ResponseWriter，
			// 否则 Go 会报 "response.Write on hijacked connection"。
			if !hijacked {
				http.Error(w, "Bad Gateway", http.StatusBadGateway)
			}
		}
	}()
	hijacked = gw.serveHTTP(w, r)
}

// serveHTTP 是真正的转发主流程，顺序严格照 Python do_request（L2317-2672）。
// 返回值表示连接是否已被 WebSocket 隧道接管（接管后就不能再写响应）。
func (gw *Gateway) serveHTTP(w http.ResponseWriter, r *http.Request) bool {
	raw := rawRequestTarget(r)

	// 1) /prefix 精确相等 → 301 到 /prefix/。
	if raw == appPrefix {
		// HTTP/1.1 下必须显式声明 body 长度，否则网关无法判定响应边界，
		// 会一直等下去（iframe 白屏/超时）。
		w.Header().Set("Location", appPrefix+"/")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusMovedPermanently)
		return false
	}

	// 2) WebSocket 升级：交给原始 TCP 隧道。
	if strings.ToLower(strings.TrimSpace(r.Header.Get("Upgrade"))) == "websocket" {
		gw.handleWebSocket(w, r)
		return true
	}

	// 3) 剥离外部前缀，得到交给后端的请求目标（含 query）。
	path := stripAppPrefix(raw)

	// 4) 代理自有 API（命中即已处理完毕）。
	if strings.HasPrefix(path, "/api/") && gw.handleAPI(w, r, path) {
		return false
	}

	// 4.5) fnOS 授权回调页：独立标签页里由 window.open 打开 /app-auth/... 授权，
	//      系统授权完成后跳回这里，再由回调页把结果 postMessage 回原窗口。
	//      必须在代理转发之前处理：qBittorrent 本身没有这个页面。
	if pathOnly(path) == pickCallbackPath {
		gw.servePickCallback(w, r)
		return false
	}

	// 5) VueTorrent 健康检查。
	if path == "/backend/ping" {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "version": "pong"})
		return false
	}

	// 5.4) 免登录模式下替用户接管 qBittorrent 的登录/注销。
	//
	// 网关已经用 Web API Key 完成鉴权，浏览器的「登录状态」在这个模式下没有
	// 意义。但 VueTorrent 点「注销」后会弹登录框，点右上角 ×关闭也会发一次
	// POST auth/login；一旦转发，qBittorrent 会按失败登录计一次（默认 5 次
	// 就封 IP，连回环地址一起封），用户点几下就把自己锁在门外。
	// 所以只要 Key 可用，这两个端点就地处理，绝不转给 qBittorrent。
	if r.Method == http.MethodPost {
		// 必须只按路径判定：VueTorrent 把 username/password 放在 query 里，
		// 直接用 path 比对会因 "?username=..." 后缀失配，拦截形同不存在。
		if p := pathOnly(path); p == qbtLoginPath || p == qbtLogoutPath {
			if gw.usableWebAPIKey() != "" {
				if p == qbtLoginPath {
					logf("免登录模式下接管 POST %s：不转发，避免被记为一次失败登录", p)
					writeTokenLoginOK(w)
				} else {
					logf("免登录模式下接管 POST %s：只清前端状态，不转发", p)
					writeTokenLogoutNoop(w)
				}
				return false
			}
			// 走到这里说明 Key 不可用（缺失/被拒/熔断中）。此时必须先让用户能用密码
			// 登进来，转发是正确的；但 p 这条会明确告诉排障者「失败计数不是网关代答失败」。
			logf("Web API Key 当前不可用，%s 仍转给 qBittorrent（本次登录若失败会计入封禁次数）", p)
		}
	}

	// 6) 分类：长缓存资源、HEAD、可缓存静态资源、首页。
	longCache := isHashedAsset(path)
	isHead := r.Method == http.MethodHead
	cacheable := gw.isStaticCacheable(r.Method, path)
	isHome := gw.isHomePath(path)
	cacheKey := r.Method + ":" + path
	// 首页缓存的 key 带 UI 签名：用户在 WebUI 里切换备用 UI 后不会命中旧页面。
	htmlKey := ""
	if isHome {
		htmlKey = path + "|" + gw.uiSignature()
	}

	// 7) 静态资源缓存命中。
	if cacheable {
		if cached, ok := gw.static.Get(cacheKey); ok {
			h := w.Header()
			for k, vs := range cached.Header {
				for _, v := range vs {
					h.Add(k, v)
				}
			}
			if longCache {
				// 内容哈希资源：丢掉后端原来的 no-store，统一写长缓存。
				h.Set("Cache-Control", longCacheValue)
			}
			h.Set("Content-Length", strconv.Itoa(len(cached.Body)))
			w.WriteHeader(cached.Status)
			if !isHead {
				_, _ = w.Write(cached.Body)
			}
			return false
		}
	}

	// 8) 首页（注入后的完整 HTML）缓存命中。
	if isHome {
		if cached := gw.htmlLookup(htmlKey); cached != nil {
			h := w.Header()
			h.Set("Content-Type", "text/html; charset=utf-8")
			h.Set("Content-Security-Policy", homeCSP)
			h.Set("Cache-Control", "no-cache")
			h.Set("Content-Length", strconv.Itoa(len(cached)))
			w.WriteHeader(http.StatusOK)
			if !isHead {
				_, _ = w.Write(cached)
			}
			return false
		}
	}

	// 8.5) 设置页保存的兼容处理：VueTorrent 提交整份 preferences，里面带着
	//      5.3 已改名的旧键与这个版本不认识的键。转发前统一收拾（键名互补 +
	//      剔除未知键 + 同步配置文件），不改用户提交的值。
	if r.Method == http.MethodPost && pathOnly(path) == "/api/v2/app/setPreferences" {
		gw.patchSetPreferences(r)
	}

	// 9) 请求体：超限直接 413，块编码整读后转发，其余按已知长度透传。
	// 缓存命中在上面已经返回，所以命中时不会白读一遍 body。
	idempotent := r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions
	var (
		replay []byte        // 非 nil：已读入内存，可重放（幂等请求体或块编码请求体）
		stream io.ReadCloser // 非 nil：不可重放，直接透传 r.Body
		reqLen int64
	)
	if r.ContentLength > maxBodyBytes {
		// 不读 body 就直接回复，必须断开连接：剩下的字节会被当成下一个请求解析。
		w.Header().Set("Connection", "close")
		writeProxyJSONError(w, http.StatusRequestEntityTooLarge, "请求体过大或长度非法")
		return false
	}
	switch {
	case r.ContentLength < 0:
		// 块编码请求体：Go 已经解块，这里整体读入后以 Content-Length 转发，
		// 与 Python 行为一致（否则要自己重写 chunk 头）。
		data, tooBig, err := readBodyLimited(r.Body, maxBodyBytes)
		if err != nil {
			logf("read chunked request body failed: %s %s -> %v", r.Method, path, err)
			writeProxyJSONError(w, http.StatusBadRequest, "请求体不完整")
			return false
		}
		if tooBig {
			w.Header().Set("Connection", "close")
			writeProxyJSONError(w, http.StatusRequestEntityTooLarge, "请求体过大或长度非法")
			return false
		}
		replay, reqLen = data, int64(len(data))
	case r.ContentLength > 0 && idempotent:
		// 幂等方法可能要在连接池失效后重试一次，请求体必须留在内存里才能重放。
		data, tooBig, err := readBodyLimited(r.Body, maxBodyBytes)
		if err != nil {
			logf("read request body failed: %s %s -> %v", r.Method, path, err)
			writeProxyJSONError(w, http.StatusBadRequest, "请求体不完整")
			return false
		}
		if tooBig {
			w.Header().Set("Connection", "close")
			writeProxyJSONError(w, http.StatusRequestEntityTooLarge, "请求体过大或长度非法")
			return false
		}
		replay, reqLen = data, int64(len(data))
	case r.ContentLength > 0:
		// 非幂等方法（上传 .torrent、改配置）没有重试语义，直接流式透传。
		stream, reqLen = r.Body, r.ContentLength
	}

	// 10) 构造上游请求。build 要能被调用两次（失败重试），所以每次新建 body。
	//     apiKey 为空表示这次不注入（静态文件、auth/*、或 Key 探测失败退回原行为）。
	apiKey := gw.browserAuthKey(path)
	hdr := gw.forwardHeaders(r, apiKey)
	build := func() *http.Request {
		var body io.ReadCloser
		switch {
		case replay != nil:
			body = io.NopCloser(bytes.NewReader(replay))
		case stream != nil:
			body = stream
		}
		return gw.newUpstreamRequest(r.Method, path, hdr, body, reqLen)
	}

	// 11) 用 RoundTrip 而不是 Client.Do：后者会自动跟随上游 3xx，而 qBittorrent
	// 的登录跳转/相对重定向必须原样交给浏览器处理。
	resp, rtErr := upstreamTransport.RoundTrip(build())
	if rtErr != nil {
		if !idempotent {
			// POST 重放会重复添加任务/重复改配置，绝不能重试。
			logf("request failed on non-idempotent method, not retrying: %s %s -> %v", r.Method, path, rtErr)
			writeProxyJSONError(w, http.StatusBadGateway, "后端连接中断，请重试")
			return false
		}
		logf("request failed, retry with fresh connection: %s %s -> %v", r.Method, path, rtErr)
		// 池里可能躺着已被后端半关闭的空闲连接，清掉后重试一次。
		upstreamTransport.CloseIdleConnections()
		resp, rtErr = upstreamTransport.RoundTrip(build())
		if rtErr != nil {
			logf("request failed (after retry): %s %s -> %v", r.Method, path, rtErr)
			http.Error(w, rtErr.Error(), http.StatusBadGateway)
			return false
		}
	}
	// 任何分支都必须关闭：没读完的 body 关闭时 Go 会顺手丢弃这条连接，
	// 不会把脏连接放回池里（与 Python 的 body_done 判断等价）。
	defer resp.Body.Close()

	// 11.5) 注入的 Key 被上游否掉：立刻进入静默期并退回原行为。
	// 单纯记日志不够——配置文件里躺着一个 qBittorrent 不认的 Key（例如旧版本
	// 生成的、格式不是 qbt_ 前缀的）时，不熔断会让每个 API 请求都 403，
	// 比注入前更糟。
	if apiKey != "" && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
		gw.rejectAPIKey(apiKey)
	}

	// 12) 判定响应类型。
	isHTML := false
	for _, v := range resp.Header.Values("Content-Type") {
		if strings.Contains(v, "text/html") {
			isHTML = true
			break
		}
	}
	// Python 取第一个 Content-Encoding，并且按字符串全等判断 gzip/deflate。
	contentEncoding := resp.Header.Get("Content-Encoding")
	if resp.StatusCode >= 400 {
		logf("upstream HTTP %d for %s %s", resp.StatusCode, r.Method, path)
	}

	// 13) 回写响应头（过滤规则见 copyUpstreamHeaders）。
	h := w.Header()
	copyUpstreamHeaders(h, resp.Header, isHTML, longCache)
	if longCache {
		h.Set("Cache-Control", longCacheValue)
	}

	// 14) HTML：整读 → 解压 → 注入改写。
	// 304/204 按规范没有响应体：不能往里注入，也不能写 Content-Length，
	// 否则客户端会等一个永远不会来的 body。
	if isHTML && (resp.StatusCode == http.StatusNotModified || resp.StatusCode == http.StatusNoContent) {
		w.WriteHeader(resp.StatusCode)
		return false
	}
	if isHTML {
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			logf("read upstream html failed: %s %s -> %v", r.Method, path, err)
			// 还没写过任何响应头，可以安全地降级成 502。
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
			return false
		}
		stillEncoded := ""
		if contentEncoding != "" {
			if raw, ok := decompressBody(data, contentEncoding); ok {
				data = raw
			} else {
				// 解压失败：body 仍是压缩态，头部必须补回去，
				// 否则浏览器会把压缩流当明文渲染（页面乱码）。
				stillEncoded = contentEncoding
				logf("decompress(%s) failed for %s %s", contentEncoding, r.Method, path)
			}
		}
		if stillEncoded == "" {
			data = gw.rewriteHTML(data)
			// 只缓存真正改写过的 HTML：压缩态 body 一旦入缓存，
			// 之后命中时会缺 Content-Encoding，页面必然乱码。
			if isHome && resp.StatusCode >= 200 && resp.StatusCode < 300 {
				gw.htmlStore(htmlKey, data)
			}
		}
		if stillEncoded != "" {
			h.Set("Content-Encoding", stillEncoded)
		}
		// 用注入端自己的 CSP 换掉后端的，避免两个 CSP 取交集导致过严。
		h.Set("Content-Security-Policy", homeCSP)
		h.Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(resp.StatusCode)
		if !isHead {
			_, _ = w.Write(data)
		}
		return false
	}

	// 14.5) GET /api/v2/app/preferences：补齐前端在用的旧键名。
	// qBittorrent 5.3 把 export_dir / export_dir_fin 改名成
	// torrent_files_backup_dir(_fin)，不再返回旧键；VueTorrent 的
	// 「将 .torrent 文件复制到」因此永远是空框，看着就是「选完又变空」。
	if r.Method == http.MethodGet && pathOnly(path) == "/api/v2/app/preferences" && resp.StatusCode == http.StatusOK {
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			logf("read upstream preferences failed: %v", err)
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
			return false
		}
		plain := data
		if contentEncoding != "" {
			if raw, ok := decompressBody(data, contentEncoding); ok {
				plain = raw
				h.Del("Content-Encoding")
			}
		}
		out := aliasPreferences(plain)
		h.Set("Content-Length", strconv.Itoa(len(out)))
		w.WriteHeader(resp.StatusCode)
		if !isHead {
			_, _ = w.Write(out)
		}
		return false
	}

	// 15) 可缓存的静态资源：整读 → 入缓存 → 回写。
	// 只缓存 200：206 是 Range 片段，缓存键里没有 Range，缓存下来会把
	// 半截内容当成完整文件反复发给别人。
	if cacheable && resp.StatusCode == http.StatusOK {
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			logf("read upstream static failed: %s %s -> %v", r.Method, path, err)
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
			return false
		}
		// 缓存里的头不能带 hop-by-hop、长度（长度按 body 重算）与 set-cookie
		// （cookie 是每次响应独有的，缓存下来会串号）。
		cacheHeader := make(http.Header, len(resp.Header))
		for k, vs := range resp.Header {
			lk := strings.ToLower(k)
			switch {
			case lk == "transfer-encoding", lk == "connection",
				lk == "content-length", lk == "set-cookie",
				// 与实时转发保持一致：缓存命中时不重放这些头，否则会重新
				// 出现"X-Frame-Options 只在缓存路径上拦截 iframe"的老问题。
				lk == "x-frame-options", lk == "server", lk == "date":
				continue
			case longCache && lk == "cache-control":
				continue
			}
			for _, v := range vs {
				cacheHeader.Add(k, v)
			}
		}
		gw.static.Set(cacheKey, &CachedEntry{
			Status: resp.StatusCode,
			Header: cacheHeader,
			Body:   data,
		})
		h.Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(resp.StatusCode)
		if !isHead {
			_, _ = w.Write(data)
		}
		return false
	}

	// 16) 其余响应（动态 API / 下载 / SSE）：流式转发，不整读进内存。
	buf := make([]byte, 64<<10)
	if !isHead {
		if cl := resp.Header.Get("Content-Length"); cl != "" {
			h.Set("Content-Length", cl)
			w.WriteHeader(resp.StatusCode)
			if err := streamCopy(w, resp.Body, buf); err != nil {
				// 客户端断开是常态（用户关页面/取消下载），记一条就够。
				logf("stream copy failed: %s %s -> %v", r.Method, path, err)
			}
			return false
		}
		// 无长度信息：不写 Content-Length，先 Flush 一次逼 Go 用 chunked
		// 发送响应头——等价于 Python 显式写 Transfer-Encoding: chunked，
		// 也避免 Go 在 body 很小时自作主张补一个 Content-Length。
		// 千万不要手写 chunk 头，那是 ResponseWriter 的职责。
		w.WriteHeader(resp.StatusCode)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if err := streamCopy(w, resp.Body, buf); err != nil {
			logf("stream copy (chunked) failed: %s %s -> %v", r.Method, path, err)
		}
		return false
	}
	// HEAD：只回头不给 body。长度优先透传上游，缺失时给 0，
	// 否则网关无法判定响应边界，会一直等 body。
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		h.Set("Content-Length", cl)
	} else {
		h.Set("Content-Length", "0")
	}
	w.WriteHeader(resp.StatusCode)
	return false
}

// rawRequestTarget 复刻 Python 的 self.path：浏览器发来的原始请求目标（含 query）。
//
// 优先用 net/http 保留的 RequestURI——它才是逐字节原文；EscapedPath + RawQuery
// 重建会先把转义规范化一遍，和 Python 转发的字节不完全一致。
// RequestURI 为空（HTTP/2 或手工构造的请求）时才退回重建。
func rawRequestTarget(r *http.Request) string {
	if r.RequestURI != "" {
		return r.RequestURI
	}
	raw := r.URL.EscapedPath()
	if raw == "" {
		raw = "/"
	}
	if r.URL.RawQuery != "" {
		raw += "?" + r.URL.RawQuery
	}
	return raw
}

// stripAppPrefix 复刻 Python 的 _strip_prefix。
//
// "/app/<appname>?x=1" 会剥成 "?x=1"，必须补回 "/" 再交给后端，
// 否则上游会收到一个以 ? 开头的畸形请求目标。
func stripAppPrefix(target string) string {
	if !strings.HasPrefix(target, appPrefix) {
		return target
	}
	rest := target[len(appPrefix):]
	switch {
	case strings.HasPrefix(rest, "/"):
		return rest
	case strings.HasPrefix(rest, "?"):
		return "/" + rest
	default:
		return "/"
	}
}

// forwardHeaders 复刻 Python 的请求头规则（L2365-2386）。
//
// apiKey 非空时额外注入 Authorization: Bearer <Key>，让 qBittorrent 把这次
// 转发当成已认证的 API 会话（调用方见 apiauth.go 的 browserAuthKey：只对
// /api/v2/* 注入，静态文件和 auth/* 一律不注入）。
func (gw *Gateway) forwardHeaders(r *http.Request, apiKey string) http.Header {
	h := make(http.Header, len(r.Header)+6)
	for k, vs := range r.Header {
		if skipRequestHeaders[strings.ToLower(k)] {
			continue
		}
		for _, v := range vs {
			h.Add(k, v)
		}
	}
	// 浏览器没带 UA 时不要凭空补 "Go-http-client/1.1"：
	// net/http 只要看到 Header 里存在 User-Agent 键就不会写默认值，
	// 空值正好表达"没有这个头"（Header.Clone 会保留 nil 值）。
	if _, ok := r.Header["User-Agent"]; !ok {
		h["User-Agent"] = nil
	}
	// Host 实际由 req.Host 承载（net/http 不从 Header 读 Host），这里放一份只为语义完整。
	h.Set("Host", gw.hostPort())
	h.Set("Origin", gw.backendURL())
	if ref := r.Header.Get("Referer"); ref != "" {
		h.Set("Referer", rewriteReferer(ref, gw.backendURL()))
	}
	h.Set("Accept-Encoding", "gzip, deflate")
	// Cookie 透传（qBittorrent 可能关掉了 LocalHostAuth）。
	if ck := r.Header.Get("Cookie"); ck != "" {
		h.Set("Cookie", ck)
	}
	// 网关自己的凭据放在最后设置，确保不会残留浏览器送来的 Authorization。
	if apiKey != "" {
		h.Set("Authorization", "Bearer "+apiKey)
	}
	return h
}

// rewriteReferer 复刻 Python 的 _RE_REFERER.sub(backend_url, referer)：
// 只把开头的 scheme://host 换成本地后端地址，路径部分保持原样。
//
// 手写而不编译正则，是为了和 Python 的边界完全一致（`[^/]+` 要求 host
// 至少 1 个字符，所以裸 "http://" 或 "http:///x" 都算不匹配，必须原样保留）。
func rewriteReferer(ref, backend string) string {
	var rest int
	switch {
	case strings.HasPrefix(ref, "http://"):
		rest = len("http://")
	case strings.HasPrefix(ref, "https://"):
		rest = len("https://")
	default:
		return ref
	}
	tail := ref[rest:]
	if tail == "" || tail[0] == '/' {
		return ref
	}
	if i := strings.IndexByte(tail, '/'); i >= 0 {
		return backend + tail[i:]
	}
	return backend
}

// newUpstreamRequest 组装发往后端的请求。
//
// URL 用 Path + RawPath 表达，让 RoundTrip 原样写出浏览器发来的编码：
// 用 url.Parse 拼字符串会把 '#' 之后当 fragment 截掉，'%xx' 被重新编码。
// 请求体长度自己给（不用 NewRequest 的推断），块编码请求体已经解块，
// 所以后端收到的永远是 Content-Length 形式。
func (gw *Gateway) newUpstreamRequest(method, target string, hdr http.Header, body io.ReadCloser, length int64) *http.Request {
	host := gw.hostPort()
	u := &url.URL{Scheme: "http", Host: host}
	rawPath := target
	if i := strings.IndexByte(target, '?'); i >= 0 {
		rawPath = target[:i]
		u.RawQuery = target[i+1:]
	}
	if decoded, err := url.PathUnescape(rawPath); err == nil {
		u.Path = decoded
		// RawPath 与 Path 必须能互相还原，否则 EscapedPath 会忽略 RawPath。
		u.RawPath = rawPath
	} else {
		// 畸形转义：退回未解码的值，交给 net/http 重新转义（不能 panic，也不能 502）。
		u.Path = rawPath
	}
	if length <= 0 {
		// ContentLength 为 0 且 body 非 nil 时 net/http 会当成"长度未知"用 chunked，
		// 所以空 body 必须显式置 nil。
		body = nil
		length = 0
	}
	return &http.Request{
		Method:        method,
		URL:           u,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        hdr.Clone(),
		Host:          host,
		Body:          body,
		ContentLength: length,
	}
}

// copyUpstreamHeaders 把上游响应头过滤后写进客户端响应头（Python L2543-2570）。
func copyUpstreamHeaders(dst, src http.Header, isHTML, longCache bool) {
	for k, vs := range src {
		switch strings.ToLower(k) {
		case "x-frame-options":
			// 仅移除会阻止 iframe 嵌入的头（X-Frame-Options: DENY 会让页面白屏）。
			continue
		case "server", "date":
			// date/server 由本进程自己发，透传上游的会出现两个同名响应头。
			continue
		case "transfer-encoding", "connection", "content-length":
			// hop-by-hop 与长度：长度由我们自己按 body 情况写。
			continue
		case "set-cookie":
			// Cookie 必须逐条透传，合并成一条会丢掉属性/串号。
			for _, v := range vs {
				dst.Add(k, v)
			}
			continue
		case "content-encoding", "content-security-policy":
			// HTML 时由我们自己处理编码、用注入端的 CSP 替换后端的。
			if isHTML {
				continue
			}
		case "cache-control":
			// 内容哈希资源：丢弃后端的 no-store，稍后统一写长缓存。
			if longCache {
				continue
			}
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// writeProxyJSONError 写代理自己的 JSON 错误体。
//
// 用匿名结构体而不是 map：字段顺序固定成 {"success":..,"error":..}，
// 与 Python json.dumps 的字节顺序一致；同时避免与其他文件里的错误类型重名。
func writeProxyJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
	}{false, msg})
}

// readBodyLimited 读取整个请求体，超过 limit 字节时返回 tooBig=true。
//
// 多读 1 字节用来区分"刚好等于上限"和"确实超限"，避免把别人塞爆内存。
func readBodyLimited(body io.Reader, limit int64) (data []byte, tooBig bool, err error) {
	data, err = io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > limit {
		return nil, true, nil
	}
	return data, false, nil
}

// streamCopy 分块转发响应 body，每块写完立刻 Flush。
//
// Python 的 wfile 是无缓冲的（wbufsize=0），_stream_copy 读一块发一块；
// Go 的 ResponseWriter 默认有 4KB 缓冲，不 Flush 的话 SSE/进度类响应
// 会慢半拍，大文件下载的进度条也会卡顿。
func streamCopy(w http.ResponseWriter, body io.Reader, buf []byte) error {
	flusher, canFlush := w.(http.Flusher)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return werr
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// decompressBody 复刻 Python 的 decompress()：只认 gzip 与 deflate。
//
// 我们向上游只声明 "gzip, deflate"，所以其他编码（例如 br）一律视为解压失败，
// 由调用方把 Content-Encoding 原样补回去，让浏览器自己处理。
// deflate 与 Python 一样按 zlib 包装解（zlib.decompress 的语义）。
func decompressBody(data []byte, encoding string) ([]byte, bool) {
	switch encoding {
	case "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, false
		}
		defer zr.Close()
		out, err := io.ReadAll(zr)
		if err != nil {
			return nil, false
		}
		return out, true
	case "deflate":
		zr, err := zlib.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, false
		}
		defer zr.Close()
		out, err := io.ReadAll(zr)
		if err != nil {
			return nil, false
		}
		return out, true
	}
	return nil, false
}

// htmlLookup / htmlStore 访问首页注入结果缓存。
// key 里带 UI 签名，所以切换 UI 后自然换 key，不需要主动清理旧条目。
func (gw *Gateway) htmlLookup(key string) []byte {
	gw.htmlMu.Lock()
	defer gw.htmlMu.Unlock()
	return gw.htmlCache[key]
}

func (gw *Gateway) htmlStore(key string, data []byte) {
	gw.htmlMu.Lock()
	gw.htmlCache[key] = data
	gw.htmlMu.Unlock()
}

// ---------------------------------------------------------------------------
// 内容哈希资源判定
// ---------------------------------------------------------------------------

// isHashedAsset 等价于 Python 的 _RE_HASHED_ASSET：
//
//	^/assets/.+-(?=[A-Za-z0-9_-]*[0-9A-Z])[A-Za-z0-9_-]{8,}\.[A-Za-z0-9]{2,5}$
//
// Go 的 RE2 不支持前瞻断言，所以手写：先按扩展名过滤，再从右往左依次尝试
// 每个 '-'（对应正则里 `.+` 的贪婪回溯），找到第一个满足"哈希段 ≥8 个
// base64url 字符且含大写或数字"的分隔点。
//
// 为什么要求含大写/数字：Vite 的哈希是 base64url 字符集，全小写纯字母的
// 概率极低；而误判的代价不对称——少判成"可长缓存"只是少一次缓存，
// 误判成"可长缓存"会让可变文件被浏览器永久留在本地。
func isHashedAsset(target string) bool {
	if !strings.HasPrefix(target, "/assets/") {
		return false
	}
	rest := target[len("/assets/"):]
	// 扩展名取最后一个 '.' 之后（正则里的 `\.` 字面量 + `$` 锚定）。
	dot := strings.LastIndexByte(rest, '.')
	if dot < 0 {
		return false
	}
	ext := rest[dot+1:]
	if len(ext) < 2 || len(ext) > 5 || !isAlnumBytes(ext) {
		return false
	}
	prefixPart := rest[:dot]
	// 从右往左试分隔点；i 必须 >= 1，因为正则的 `.+` 至少要有 1 个字符。
	for i := len(prefixPart) - 1; i >= 1; i-- {
		if prefixPart[i] != '-' {
			continue
		}
		run := prefixPart[i+1:]
		if !isHashRun(run) {
			// 这个分隔点之后出现了非 base64url 字符；更靠左的分隔点只会得到
			// 它的超集，同样非法，到此为止。
			break
		}
		if len(run) < 8 {
			// 哈希段不够长，但更靠左的分隔点哈希段更长，继续回溯。
			continue
		}
		if hasUpperOrDigit(run) {
			return true
		}
	}
	return false
}

// isAlnumBytes 判断 s 是否全为 [A-Za-z0-9]。
func isAlnumBytes(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}

// isHashRun 判断 s 是否全为 [A-Za-z0-9_-]。
func isHashRun(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// hasUpperOrDigit 判断 s 中是否含 [0-9A-Z]（正则前瞻断言的核心条件）。
func hasUpperOrDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' {
			return true
		}
	}
	return false
}
