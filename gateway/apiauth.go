package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 本文件实现「网关替浏览器完成 qBittorrent 鉴权」。
//
// 为什么需要：fnOS 统一网关只解决「谁在访问这个应用」，过了反代这一层，
// qBittorrent 看不到任何上游身份 —— 它只认自己 WebUI 的会话。此前的免登录
// 完全依赖 WebUI\LocalHostAuth=false（界面上的「对本地主机上的客户端跳过
// 身份验证」）：用户一旦取消勾选，从桌面进来的请求立刻回到登录页，而 SSO
// 模式下密码是安装时随机生成的，没人知道，等于把自己锁在门外。
//
// 这里改用 qBittorrent 的 Web API Key（5.2+）：网关从 qBittorrent.conf 读到
// Key 后，转发 /api/v2/* 时注入 Authorization: Bearer <Key>。WebUI 的静态
// 文件本身不需要会话，前端只有在 API 被 401/403 时才弹登录页，所以注入之后
// 登录页自然不再出现，与那个复选框勾不勾完全无关。
//
// 安全边界（与注入前保持一致，甚至更严）：
//   - Key 只存在于 qBittorrent.conf 与网关进程内存里，网关不会把它塞进页面、
//     cookie 或响应头（qBittorrent 自己会在 WebUI 设置里展示它，所以要按密码
//     对待）；浏览器自带的 Authorization / X-API-Key 一律丢弃（见
//     skipRequestHeaders），既不能覆盖网关的凭据，也探不到 Key。
//   - 只注入 /api/v2/*，且跳过 /api/v2/auth/*：登录、登出、轮换 API Key 这些
//     改鉴权配置的端点是 qBittorrent 自己就禁止 Bearer 会话调用的，保持原样。
//   - 静态文件不注入：qBittorrent 对带 Bearer 的非 API 请求直接 404。
//   - Key 存在与否只影响「是否代认证」，不影响反代本身；探测失败时完全退回
//     原行为（本地免认证或登录页），不会把可用的场景弄坏。
//   - 注入发生在本进程服务 Unix socket 的路径上，socket 权限仍是 0660；
//     局域网/公网直连 8080 的请求不经过这里，仍然需要用户名密码。

const (
	// keyAuthTTL 是「Key 已验证可用」的缓存时长。过期后重新探测一次：
	// 面板里轮换 Key 只会改配置文件，qBittorrent 侧要重启才生效，2 分钟的
	// 静默期足够跨过这段不一致，又不至于把失效凭据一直用到用户重启应用。
	keyAuthTTL = 10 * time.Minute

	// keyAuthCooldown 是「Key 刚被上游拒绝」后的静默期。这段时间内不注入，
	// 直接退回原有行为，避免一次配置漂移把所有 API 请求刷成 403。
	keyAuthCooldown = 2 * time.Minute

	// keyAuthProbePath 是探测用的只读端点：便宜、无副作用，能证明 Key 被
	// 当前 qBittorrent 接受。注意 Key 格式不合法（不是 qbt_ + 28 位）时
	// qBittorrent 会直接忽略这个配置项，探测就会失败 —— 这正是我们要的答案。
	keyAuthProbePath = "/api/v2/app/webapiVersion"

	// keyAuthProbeTimeout 比常规 API 调用短得多：探测挡在用户第一个请求前面，
	// 后端不健康时要尽快放弃并退回原行为。
	keyAuthProbeTimeout = 3 * time.Second
)

// 免登录模式下由网关自己接管的两个鉴权端点（见 proxy.go 5.4）。
const (
	qbtLoginPath  = "/api/v2/auth/login"
	qbtLogoutPath = "/api/v2/auth/logout"
)

// writeTokenLoginOK 直接回答「登录成功」。
//
// 刻意不发 Set-Cookie：网关给 /api/v2/* 注入的是 Bearer，前端不需要 qBittorrent
// 的 SID；伪造一个假 SID 反而会让 qBittorrent 拿它去比对，把本来能过的请求
// 变成 403。qBittorrent 成功登录的响应就是 200 + 纯文本 Ok.。
func writeTokenLoginOK(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=UTF-8")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "Ok.")
}

// maxLoginCredentialBody 是判定「登录表单是否带凭据」时最多读取的 body 字节数。
// 登录表单只有 username/password 两个字段，64 KiB 对正常请求绰绰有余；超过上限
// 的请求不做本地接管，原样转发给 qBittorrent，避免误伤或把大 body 读进内存。
const maxLoginCredentialBody = 64 << 10

// loginRequestHasCredentials 判断这次 POST /api/v2/auth/login 是否携带了
// 非空的 username 与 password。
//
// 原生 qBittorrent WebUI 的登录页（src/webui/www/public/scripts/login.js）和
// VueTorrent 2.40 都通过 application/x-www-form-urlencoded 的 body 提交凭据；
// 旧版 VueTorrent 也出现过把凭据放在 query 的写法，所以两处都要看。
//
// 读取 body 后必须原样放回 r.Body（并修正 ContentLength），后续转发才能把表单
// 完整送到 qBittorrent。调用方只在「API Key 可用且路径是 auth/login」时调用。
func loginRequestHasCredentials(r *http.Request) bool {
	if r == nil {
		return false
	}
	if q := r.URL.Query(); q.Get("username") != "" && q.Get("password") != "" {
		return true
	}
	if r.Body == nil {
		return false
	}
	orig := r.Body
	data, err := io.ReadAll(io.LimitReader(orig, maxLoginCredentialBody+1))
	// 无论是否命中，都把读到的前缀和剩余流拼回去，保证请求体不丢字节。
	r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(data), orig))
	if len(data) > maxLoginCredentialBody {
		// 超大 body：不试图解析，保持原长度语义，交给上游自行处理。
		return false
	}
	r.ContentLength = int64(len(data))
	if err != nil && len(data) == 0 {
		return false
	}
	vals, err := url.ParseQuery(string(data))
	if err != nil {
		return false
	}
	return vals.Get("username") != "" && vals.Get("password") != ""
}

// writeTokenLogoutNoop 吞掉「注销」：转给 qBittorrent 只会清掉会话并让前端
// 退回登录页，而这条会话本来就不是它发的，清与不清不影响 Bearer 鉴权。
func writeTokenLogoutNoop(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

// keyProbeClient 用于探测 Key，独立于 qbtAPIClient（后者 15s 超时太长）。
var keyProbeClient = &http.Client{
	Timeout: keyAuthProbeTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// keyAuthState 记录 Key 的探测结果。用两个互斥量分开「读状态」和「去探测」：
// 探测要发网络请求，不能占着状态锁阻塞其它 goroutine 的快速判断。
type keyAuthState struct {
	mu    sync.Mutex
	probe sync.Mutex

	verified   string
	verifiedAt time.Time

	rejected   string
	rejectedAt time.Time
}

// browserAuthKey 返回本次请求应注入的 Web API Key；空串表示不注入。
func (gw *Gateway) browserAuthKey(path string) string {
	if !strings.HasPrefix(path, "/api/v2/") {
		// 静态资源/首页/WebSocket：带 Bearer 会被 qBittorrent 直接 404。
		return ""
	}
	if strings.HasPrefix(path, "/api/v2/auth/") {
		// qBittorrent 对 Bearer 会话封禁 auth/*，且这些端点本就该由用户自己控制。
		return ""
	}
	return gw.usableWebAPIKey()
}

// usableWebAPIKey 返回「配置里有、且当前可用」的 Web API Key。
//
// 与 browserAuthKey 的区别：这里不排除 auth/* ——「是否接管登录页」和
// 「能否替用户认证」是两件事，前者恰恰需要 auth/ 路径上的答案。
func (gw *Gateway) usableWebAPIKey() string {
	key := gw.webAPIKey()
	if key == "" {
		return ""
	}
	if !gw.keyAuthUsable(key) {
		return ""
	}
	return key
}

// rejectAPIKey 在上游用 401/403 否掉注入的 Key 时调用：立刻停止注入并进入静默期。
func (gw *Gateway) rejectAPIKey(key string) {
	ka := &gw.keyAuth
	ka.mu.Lock()
	defer ka.mu.Unlock()
	ka.rejected = key
	ka.rejectedAt = time.Now()
	if ka.verified == key {
		ka.verified = ""
	}
	logf("qBittorrent 拒绝了网关注入的 Web API Key，%s 内退回原鉴权行为", keyAuthCooldown)
}

// keyAuthUsable 判断 Key 当前是否可用（带 TTL 缓存与单飞探测）。
func (gw *Gateway) keyAuthUsable(key string) bool {
	ka := &gw.keyAuth
	now := time.Now()

	ka.mu.Lock()
	if ka.rejected == key && now.Sub(ka.rejectedAt) < keyAuthCooldown {
		ka.mu.Unlock()
		return false
	}
	if ka.verified == key && now.Sub(ka.verifiedAt) < keyAuthTTL {
		ka.mu.Unlock()
		return true
	}
	ka.mu.Unlock()

	// 只让一个请求去探测，其余在 probe 锁上排队；等锁期间先复查一次状态，
	// 避免并发请求重复探测同一次结果。
	ka.probe.Lock()
	defer ka.probe.Unlock()

	now = time.Now()
	ka.mu.Lock()
	if ka.rejected == key && now.Sub(ka.rejectedAt) < keyAuthCooldown {
		ka.mu.Unlock()
		return false
	}
	if ka.verified == key && now.Sub(ka.verifiedAt) < keyAuthTTL {
		ka.mu.Unlock()
		return true
	}
	ka.mu.Unlock()

	if gw.probeAPIKey(key) {
		ka.mu.Lock()
		ka.verified, ka.verifiedAt = key, time.Now()
		if ka.rejected == key {
			ka.rejected = ""
		}
		ka.mu.Unlock()
		logf("Web API Key 可用：网关将替浏览器完成 qBittorrent API 鉴权")
		return true
	}

	ka.mu.Lock()
	ka.rejected, ka.rejectedAt, ka.verified = key, time.Now(), ""
	ka.mu.Unlock()
	logf("Web API Key 不可用，浏览器侧退回原鉴权行为（本地免认证或登录页）")
	return false
}

// probeAPIKey 用一个只读请求确认 qBittorrent 接受这个 Key。
func (gw *Gateway) probeAPIKey(key string) bool {
	return probeAPIKeyOnPort(gw.targetPort(), key) == verifyOK
}

// verifyResult 是 verify-api-key 的三态结论。
type verifyResult int

const (
	verifyUnreachable verifyResult = iota // 连不上/意外状态：不能据此改配置
	verifyOK                              // Key 被接受
	verifyRejected                        // Key 明确被拒（401/403）
)

// probeAPIKeyOnPort 探测指定端口的 qBittorrent 是否接受这个 Key。
func probeAPIKeyOnPort(port int, key string) verifyResult {
	base := "http://127.0.0.1:" + strconv.Itoa(port)
	req, err := http.NewRequest(http.MethodGet, base+keyAuthProbePath, nil)
	if err != nil {
		return verifyUnreachable
	}
	req.Header.Set("Authorization", "Bearer "+key)
	// 与 doQbtAPI 一致：满足开了 CSRF 校验时的同源判断（Bearer 本身会跳过
	// CSRF，但带上这两个头没有副作用，也省得以后改回 Cookie 时漏掉）。
	req.Header.Set("Origin", base)
	req.Header.Set("Referer", base+"/")
	resp, err := keyProbeClient.Do(req)
	if err != nil {
		return verifyUnreachable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return verifyOK
	case http.StatusUnauthorized, http.StatusForbidden:
		// 401/403 才是「Key 不被接受」的确证；5xx 之类只说明后端没准备好。
		return verifyRejected
	default:
		return verifyUnreachable
	}
}

// cmdVerifyAPIKey 供 cmd/main 做启动自检。
// 退出码：0=Key 可用，2=明确被拒，1=无法判断（连不上/参数错误）。
// 把 1 和 2 分开是为了让自检只在「确证失效」时才降级，
// 后端偶发慢启动不会把用户的配置改掉。
func cmdVerifyAPIKey(args []string) int {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "用法: qbittorrent-gateway verify-api-key <port> <key>")
		return 1
	}
	port, err := strconv.Atoi(strings.TrimSpace(args[0]))
	if err != nil || port <= 0 || port > 65535 {
		fmt.Fprintf(os.Stderr, "无效端口: %s\n", args[0])
		return 1
	}
	key := strings.TrimSpace(args[1])
	if key == "" {
		return 2
	}
	switch probeAPIKeyOnPort(port, key) {
	case verifyOK:
		fmt.Println("OK")
		return 0
	case verifyRejected:
		fmt.Println("REJECTED")
		return 2
	default:
		fmt.Println("UNREACHABLE")
		return 1
	}
}
