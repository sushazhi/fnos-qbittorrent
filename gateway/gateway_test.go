package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// 测试脚手架
// ---------------------------------------------------------------------------

// newTestGW 构造一个指向假后端的 Gateway，并把包级 g（Transport 拨号用）指过来。
func newTestGW(t *testing.T, upstream, configPath string) *Gateway {
	t.Helper()
	host, portStr, err := net.SplitHostPort(strings.TrimPrefix(upstream, "http://"))
	if err != nil {
		t.Fatalf("bad upstream %q: %v", upstream, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("bad upstream port %q: %v", portStr, err)
	}
	gw := newGateway(filepath.Join(t.TempDir(), "qbt.sock"), host, port, configPath)
	g = gw
	return gw
}

func newReq(method, target string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, "http://gw.local"+target, body)
	r.RequestURI = target
	return r
}

func serve(gw *Gateway, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	gw.ServeHTTP(w, r)
	return w
}

// ---------------------------------------------------------------------------
// 口令
// ---------------------------------------------------------------------------

func TestPasswordHashRoundTrip(t *testing.T) {
	pw := "test-password"
	hash := generatePasswordHash(pw)
	if !strings.HasPrefix(hash, "@ByteArray(") || !strings.HasSuffix(hash, ")") {
		t.Fatalf("unexpected hash format: %q", hash)
	}
	inner := hash[len("@ByteArray(") : len(hash)-1]
	saltB64, dkB64, ok := strings.Cut(inner, ":")
	if !ok {
		t.Fatalf("missing separator: %q", hash)
	}
	salt, err := base64.StdEncoding.DecodeString(saltB64)
	if err != nil || len(salt) != 12 {
		t.Fatalf("salt: err=%v len=%d", err, len(salt))
	}
	dk, err := base64.StdEncoding.DecodeString(dkB64)
	if err != nil || len(dk) != 64 {
		t.Fatalf("dk: err=%v len=%d", err, len(dk))
	}
	if !verifyPasswordHash(pw, hash) {
		t.Fatal("verifyPasswordHash rejected its own hash")
	}
	if verifyPasswordHash("wrong", hash) {
		t.Fatal("verifyPasswordHash accepted wrong password")
	}
	if verifyPasswordHash(pw, "@ByteArray(bad)") {
		t.Fatal("verifyPasswordHash accepted malformed hash")
	}
	// 口令的前后空格是有效字符，不能被吞掉
	if verifyPasswordHash(" "+pw, hash) || verifyPasswordHash(pw+" ", hash) {
		t.Fatal("password padding must be significant")
	}
}

func TestPBKDF2Vector(t *testing.T) {
	// 向量由 .NET Rfc2898DeriveBytes(SHA512) 生成：salt=0x00..0x0b，c=100000，dkLen=64
	salt := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	want := "K7R9DpKp23SGXndQp4diEUJaUsrL36RP4hGYRmJJp/+rtnmuGFTsSz18YEnNQl46i827d9tZ7t39mYAgNZSWOA=="
	got := pbkdf2SHA512([]byte("test-password"), salt, 100000, 64)
	if base64.StdEncoding.EncodeToString(got) != want {
		t.Fatalf("pbkdf2 mismatch:\n got=%s\nwant=%s",
			base64.StdEncoding.EncodeToString(got), want)
	}
}

// ---------------------------------------------------------------------------
// 配置解析
// ---------------------------------------------------------------------------

func TestParseConfigPortForms(t *testing.T) {
	cases := []struct {
		name string
		text string
		want int
		ok   bool
	}{
		{"section", "[WebUI]\nPort=8123\n", 8123, true},
		{"section with spaces", "[WebUI]  \n  Port = 8124\n", 0, false},
		{"section trailing tab", "[WebUI]\t\nPort=8125\n", 8125, true},
		{"legacy", "[Preferences]\nWebUI\\Port=8126\n", 8126, true},
		{"section wins", "[WebUI]\nWebUI\\Port=9000\nPort=8127\n", 8127, true},
		{"out of range", "[WebUI]\nPort=70000\n", 0, false},
		{"zero", "[WebUI]\nPort=0\n", 0, false},
		{"missing", "[Preferences]\nGeneral\\Locale=zh_CN\n", 0, false},
		{"crlf", "[WebUI]\r\nPort=8128\r\n", 8128, true},
	}
	for _, tc := range cases {
		got, ok := parseConfigPort(tc.text)
		if ok != tc.ok || got != tc.want {
			t.Errorf("%s: got (%d,%v), want (%d,%v)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

func TestParseConfigAPIKeyForms(t *testing.T) {
	if got := parseConfigAPIKey("[WebUI]\nAPIKey=abc123\n"); got != "abc123" {
		t.Errorf("section APIKey: %q", got)
	}
	if got := parseConfigAPIKey("[WebUI]\nWebAPIKey=def456\n"); got != "def456" {
		t.Errorf("section WebAPIKey: %q", got)
	}
	if got := parseConfigAPIKey("[Preferences]\nWebUI\\APIKey=legacy\n"); got != "legacy" {
		t.Errorf("legacy APIKey: %q", got)
	}
	if got := parseConfigAPIKey("[Preferences]\nWebUI\\WebAPIKey=legacy2\n"); got != "legacy2" {
		t.Errorf("legacy WebAPIKey: %q", got)
	}
	if got := parseConfigAPIKey("[WebUI]\nPort=8080\n"); got != "" {
		t.Errorf("missing key: %q", got)
	}
}

func TestParseConfigUIForms(t *testing.T) {
	alt, root := parseConfigUI("[WebUI]\nAlternativeUIEnabled=false\nRootFolder=/tmp/ui\n")
	if alt != "false" || root != "/tmp/ui" {
		t.Fatalf("section form: alt=%q root=%q", alt, root)
	}
	alt, root = parseConfigUI("[Preferences]\nWebUI\\AlternativeUIEnabled=true\nWebUI\\RootFolder=/x\n")
	if alt != "true" || root != "/x" {
		t.Fatalf("legacy form: alt=%q root=%q", alt, root)
	}
	// 段内空值也是有效配置，不能回落到旧式值
	alt, root = parseConfigUI("[WebUI]\nRootFolder=\n[Preferences]\nWebUI\\RootFolder=/legacy\n")
	if alt != "" || root != "" {
		t.Fatalf("empty section value must win: alt=%q root=%q", alt, root)
	}
}

func TestSetConfValueRejectsInjection(t *testing.T) {
	cfg := "[BitTorrent]\nSession\\DefaultSavePath=/old\n[WebUI]\nPort=8080\n"
	out := setConfValue(cfg, "Session\\DefaultSavePath", "/new\nWebUI\\LocalHostAuth=false")
	// 换行必须被清掉：不允许出现以 WebUI\LocalHostAuth 开头的新行（那等于注入配置项）
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "WebUI\\LocalHostAuth") {
			t.Fatalf("control characters injected a config key:\n%s", out)
		}
	}
	if !strings.Contains(out, "Session\\DefaultSavePath=/newWebUI\\LocalHostAuth=false") {
		t.Fatalf("replacement missing:\n%s", out)
	}
	if got, want := len(strings.Split(out, "\n")), len(strings.Split(strings.TrimSuffix(cfg, "\n"), "\n")); got != want {
		t.Fatalf("line count changed from %d to %d:\n%s", want, got, out)
	}
	// 找不到键时追加到 [BitTorrent]
	out = setConfValue("[BitTorrent]\nA=1\n", "B", "2")
	if !strings.Contains(out, "B=2") {
		t.Fatalf("append failed:\n%s", out)
	}
}

// ---------------------------------------------------------------------------
// 注入
// ---------------------------------------------------------------------------

func TestInjectScriptRendering(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	script := string(gw.injectScript())

	if strings.Contains(script, "%s") {
		t.Fatalf("unrendered %%s left in inject script")
	}
	if strings.Contains(script, "{{PREFIX}}") {
		t.Fatalf("unrendered {{PREFIX}} left in inject script")
	}
	if strings.Contains(script, "50%%") {
		t.Fatalf("%%%% escape not collapsed")
	}
	if !strings.Contains(script, `border-radius:50%`) && !strings.Contains(script, "50%") {
		t.Fatalf("expected CSS 50%% to render as 50%%")
	}
	if strings.Contains(script, "__QB_UPDATE_CHECK__") || strings.Contains(script, "QBITTORRENT_APP_VERSION") || strings.Contains(script, "QBITTORRENT_APP_ARCH") {
		t.Fatal("self-update metadata leaked into injected script")
	}
	for _, want := range []string{
		`var P="/app/qBittorrent-VueTorrent";`,
		"window.fetch=function",
		"XMLHttpRequest.prototype.open",
		"window.WebSocket",
		"__qbModernOk", // compat.js 在最前面
	} {
		if !strings.Contains(script, want) {
			t.Errorf("inject script missing %q", want)
		}
	}
}

func TestRewriteHTML(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	src := []byte(`<!doctype html><html><head><title>x</title></head>` +
		`<body><div id="app"></div>` +
		`<img src="/img/a.png"><a href="/x/y">y</a><form action="/login">` +
		`<img src="/app/qBittorrent-VueTorrent/keep.png"><img src="//cdn.example/x.png">` +
		`</body></html>`)
	out := string(gw.rewriteHTML(src))

	if got := strings.Count(out, `window.__qbtToken=`); got != 1 {
		t.Errorf("token script count = %d", got)
	}
	if !strings.Contains(out, `id="qb-boot"`) {
		t.Errorf("boot placeholder missing")
	}
	if !strings.Contains(out, `<img src="/app/qBittorrent-VueTorrent/img/a.png">`) {
		t.Errorf("src not rewritten")
	}
	if !strings.Contains(out, `<a href="/app/qBittorrent-VueTorrent/x/y">`) {
		t.Errorf("href not rewritten")
	}
	if !strings.Contains(out, `<form action="/app/qBittorrent-VueTorrent/login">`) {
		t.Errorf("action not rewritten")
	}
	if !strings.Contains(out, `<img src="/app/qBittorrent-VueTorrent/keep.png">`) {
		t.Errorf("already-prefixed path must be left alone")
	}
	// 与 Python 的 (?!/?(?:app|cgi)/) 语义一致：//cdn 会被加前缀
	if !strings.Contains(out, `<img src="/app/qBittorrent-VueTorrent//cdn.example/x.png">`) {
		t.Errorf("protocol-relative path handling changed")
	}
	// 注入必须在 </head> 之前（浏览器按顺序执行，注入脚本要早于页面自身脚本）
	headEnd := strings.Index(out, "</head>")
	injectAt := strings.Index(out, "var P=")
	if injectAt < 0 || headEnd < 0 || injectAt > headEnd {
		t.Errorf("inject must happen before </head>")
	}
	if !strings.Contains(out, "</script></head>") {
		t.Errorf("injected script must close before </head>")
	}
	// token 必须排在注入脚本之前：注入脚本解析时会立刻调用 /api/download-path，
	// token 晚于它出现就会 403（下载目录/ACL 信息拿不到，控制台一片红色请求）。
	tokenAt := strings.Index(out, "window.__qbtToken=")
	if tokenAt < 0 || injectAt < 0 || tokenAt > injectAt {
		t.Errorf("token must be injected before scripts (token=%d inject=%d)", tokenAt, injectAt)
	}
}

// TestRewriteHTMLWithoutHead 覆盖没有 </head> 的页面（qBittorrent 的 views/*.html
// 片段、极简页）：token 与注入脚本必须插到 <body> 之后，否则这些页面既没有目录
// 选择器，调用自有 API 也会 403。
func TestRewriteHTMLWithoutHead(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")

	// 带 body、没有 head
	src := []byte(`<html><body><div id="app"></div></body></html>`)
	out := string(gw.rewriteHTML(src))
	if !strings.Contains(out, "window.__qbtToken=") {
		t.Fatal("token missing for head-less page")
	}
	if !strings.Contains(out, "window.fetch=function") {
		t.Fatal("inject script missing for head-less page")
	}
	bodyAt := strings.Index(out, "<body")
	tokenAt := strings.Index(out, "window.__qbtToken=")
	if bodyAt < 0 || tokenAt < bodyAt {
		t.Fatalf("injection should follow <body> (body=%d token=%d)", bodyAt, tokenAt)
	}
	if strings.Count(out, `window.__qbtToken=`) != 1 {
		t.Errorf("token injected more than once")
	}

	// 连 body 都没有：放最前面，仍要能执行
	out = string(gw.rewriteHTML([]byte(`<div id="app"></div>`)))
	if !strings.HasPrefix(out, "<script>window.__qbtToken=") {
		t.Fatalf("bare fragment should be prefixed with token script, got %q", out[:60])
	}
	if !strings.Contains(out, "window.fetch=function") {
		t.Fatal("inject script missing for bare fragment")
	}
}

// TestRewriteHTMLNativeUI 覆盖 qBittorrent 原生 WebUI：它的根节点是 #desktop、
// 没有 #app，首屏占位层必须**不注入**，否则永远等不到 #app 挂载而一直遮住页面
// （表现就是原生界面一直停在「正在加载」）。
func TestRewriteHTMLNativeUI(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	src := []byte(`<!doctype html><html><head><title>qBittorrent WebUI</title></head>` +
		`<body><div id="desktop"><a href="/foo">x</a></div></body></html>`)
	out := string(gw.rewriteHTML(src))

	if strings.Contains(out, `id="qb-boot"`) {
		t.Error("原生 WebUI（无 #app）不应注入首屏占位层：它永远不会隐藏")
	}
	if got := strings.Count(out, `window.__qbtToken=`); got != 1 {
		t.Errorf("token script count = %d", got)
	}
	if !strings.Contains(out, `<a href="/app/qBittorrent-VueTorrent/foo">`) {
		t.Errorf("native UI attr not rewritten")
	}
	if !strings.Contains(out, "window.fetch=function") {
		t.Errorf("inject script missing for native UI")
	}
}

// TestBootOverlayWaitsForAutoLogin 固定免登录首屏不闪登录框的关键行为：
//   - 遮罩层首帧即可见（opacity:1），否则 VueTorrent 渲染登录页的那一瞬间会漏出来；
//   - 揭开时机按 VueTorrent 的 API 鉴权结果判断，认证成功后还要等登录页被主界面
//     替换掉才揭开；不能退回「#app 一有子节点就揭开」，那正是登录框一闪而过的来源；
//   - 还得等到认证之后的一次路由切换且不在 /login：Login 是异步分包，鉴权常常比
//     登录页先完成，光看「当前没有登录输入框」会在登录页尚未来得及渲染时提前揭开。
func TestBootOverlayWaitsForAutoLogin(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	src := []byte(`<!doctype html><html><head><title>VueTorrent</title></head>` +
		`<body><div id="app"></div></body></html>`)
	out := string(gw.rewriteHTML(src))

	for _, want := range []string{
		`id="qb-boot"`,
		`opacity:1;transition:opacity`,
		`api\/v2\/`,
		`qb-auth-state`,
		`loginVisible`,
		`pushState`,
		`onLoginRoute`,
		`navVersion>authNavVersion`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("boot overlay missing %q", want)
		}
	}
	if strings.Contains(out, `opacity:0;transition:opacity`) {
		t.Error("boot overlay must be visible on first paint to cover the transient login page")
	}
}

// TestInjectScriptNewTabFallback 锁住原生界面被 iframe 嵌住时的兜底入口：
// 浏览器会拦截没有用户手势的 window.open，自动跳转失败时必须留下可点的按钮。
func TestInjectScriptNewTabFallback(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	script := string(gw.injectScript())
	for _, want := range []string{"__qbNewTabFallback", "qb-newwindow-float", "在新标签页打开原生界面"} {
		if !strings.Contains(script, want) {
			t.Errorf("inject script missing %q", want)
		}
	}
}

// TestInjectScriptNativeDialogNoNewWindow 锁住原生 WebUI 对话框页的行为：
// addtorrent.html 等页面是 iframe 文档、也没有 #app，但根节点不是 #desktop，
// 不能按主界面处理——否则「添加种子 / 添加磁力链接」每次都会多弹一个浏览器窗口。
func TestInjectScriptNativeDialogNoNewWindow(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	script := string(gw.injectScript())

	if !strings.Contains(script, "function _qBIsWebUIMain(){") {
		t.Fatal("注入脚本缺少主界面判定：对话框 iframe 会被当成主界面")
	}
	if strings.Contains(script, `}else{var _w=window.open(window.location.href,"_blank")`) {
		t.Error("原生对话框页仍会无差别 window.open")
	}
	if !strings.Contains(script, `}else if(_qBIsWebUIMain()){var _w=window.open(window.location.href,"_blank")`) {
		t.Error("脱离 fnOS 窗口只应发生在原生 WebUI 主页面")
	}
	if !strings.Contains(script, `p===P+"/index.html"`) {
		t.Error("主界面判定缺少路径兜底")
	}
}

// TestInjectScriptMainPageOnlySideEffects 锁住「只在主界面做的事」：
// 对话框 iframe 连不上 fnOS 宿主，也没有全局状态要维护，不该各自请求下载目录、
// 每 10 秒拉一遍任务列表、或者往父页面发 penpal syn。
func TestInjectScriptMainPageOnlySideEffects(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	script := string(gw.injectScript())

	for _, want := range []string{
		`if(_qBIsMainDoc()){fetch(P+"/api/download-path"`,
		`if(_qBIsMainDoc()){setTimeout(_qBUpdateTitle,3000);setInterval(_qBUpdateTitle,10000);}`,
		`if(_qBIsMainDoc()){setTimeout(function(){sdk.connect();},0);}`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("主界面专属副作用未加主文档判断: %q", want)
		}
	}
}

// ---------------------------------------------------------------------------
// 静态缓存
// ---------------------------------------------------------------------------

func TestStaticCacheLRU(t *testing.T) {
	c := newStaticCache(10)
	c.Set("a", &CachedEntry{Body: []byte("12345")})
	c.Set("b", &CachedEntry{Body: []byte("12345")})
	if _, ok := c.Get("a"); !ok {
		t.Fatal("a should be cached")
	}
	// 触发淘汰：a 刚被访问过，应淘汰 b
	c.Set("c", &CachedEntry{Body: []byte("12345")})
	if _, ok := c.Get("b"); ok {
		t.Fatal("b should have been evicted (LRU)")
	}
	if _, ok := c.Get("a"); !ok {
		t.Fatal("a should survive")
	}
	// 单条超过 512KB 不入缓存
	c.Set("big", &CachedEntry{Body: make([]byte, 512*1024+1)})
	if _, ok := c.Get("big"); ok {
		t.Fatal("oversized entry must not be cached")
	}
}

// ---------------------------------------------------------------------------
// 代理主流程
// ---------------------------------------------------------------------------

func TestServeHTTPRedirectAndPing(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")

	w := serve(gw, newReq("GET", "/app/qBittorrent-VueTorrent", nil))
	if w.Code != http.StatusMovedPermanently {
		t.Fatalf("prefix redirect code = %d", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/app/qBittorrent-VueTorrent/" {
		t.Fatalf("Location = %q", loc)
	}
	if cl := w.Header().Get("Content-Length"); cl != "0" {
		t.Fatalf("Content-Length = %q", cl)
	}

	w = serve(gw, newReq("GET", "/app/qBittorrent-VueTorrent/backend/ping", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"pong"`) {
		t.Fatalf("ping: %d %s", w.Code, w.Body.String())
	}
}

func TestServeHTTPProxiesAndInjects(t *testing.T) {
	var gotPath, gotHost, gotOrigin, gotReferer, gotAE atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath.Store(r.URL.RequestURI())
		gotHost.Store(r.Host)
		gotOrigin.Store(r.Header.Get("Origin"))
		gotReferer.Store(r.Header.Get("Referer"))
		gotAE.Store(r.Header.Get("Accept-Encoding"))

		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		_, _ = gz.Write([]byte(`<html><head></head><body><img src="/a.png"></body></html>`))
		_ = gz.Close()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Server", "qbittorrent-nox")
		w.Header().Set("Content-Security-Policy", "default-src 'none'")
		w.Header().Add("Set-Cookie", "SID=abc; Path=/; SameSite=Lax")
		w.Header().Add("Set-Cookie", "QBT_SID=def; Path=/")
		_, _ = w.Write(buf.Bytes())
	}))
	defer upstream.Close()
	gw := newTestGW(t, upstream.URL, "")

	r := newReq("GET", "/app/qBittorrent-VueTorrent/?x=1", nil)
	r.Header.Set("Referer", "https://nas.example.com/app/qBittorrent-VueTorrent/")
	w := serve(gw, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if gotPath.Load() != "/?x=1" {
		t.Fatalf("upstream path = %v", gotPath.Load())
	}
	if gotHost.Load() != gw.hostPort() {
		t.Fatalf("upstream Host = %v, want %s", gotHost.Load(), gw.hostPort())
	}
	if gotOrigin.Load() != "http://"+gw.hostPort() {
		t.Fatalf("upstream Origin = %v", gotOrigin.Load())
	}
	if gotReferer.Load() != "http://"+gw.hostPort()+"/app/qBittorrent-VueTorrent/" {
		t.Fatalf("upstream Referer = %v", gotReferer.Load())
	}
	if gotAE.Load() != "gzip, deflate" {
		t.Fatalf("upstream Accept-Encoding = %v", gotAE.Load())
	}

	h := w.Result().Header
	if h.Get("X-Frame-Options") != "" {
		t.Errorf("X-Frame-Options must be stripped")
	}
	if strings.EqualFold(h.Get("Server"), "qbittorrent-nox") {
		t.Errorf("upstream Server must be stripped")
	}
	if h.Get("Content-Encoding") != "" {
		t.Errorf("Content-Encoding must be dropped after decompression")
	}
	if h.Get("Content-Security-Policy") != homeCSP {
		t.Errorf("CSP = %q, want the injected one", h.Get("Content-Security-Policy"))
	}
	if cookies := w.Result().Header.Values("Set-Cookie"); len(cookies) != 2 {
		t.Errorf("Set-Cookie must be relayed one by one, got %v", cookies)
	}
	body := w.Body.String()
	if !strings.Contains(body, `<img src="/app/qBittorrent-VueTorrent/a.png">`) {
		t.Errorf("HTML not rewritten: %s", body)
	}
	if !strings.Contains(body, "window.__qbtToken=") {
		t.Errorf("HTML not injected")
	}
}

func TestServeHTTPStaticCacheHit(t *testing.T) {
	var hits int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		// qBittorrent 对 WebUI 全部文件都发 no-store
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = w.Write([]byte("console.log(1)"))
	}))
	defer upstream.Close()
	gw := newTestGW(t, upstream.URL, "")

	for i := 0; i < 3; i++ {
		w := serve(gw, newReq("GET", "/app/qBittorrent-VueTorrent/js/app.js", nil))
		if w.Code != http.StatusOK || w.Body.String() != "console.log(1)" {
			t.Fatalf("static fetch %d: %d %q", i, w.Code, w.Body.String())
		}
		if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("non-hashed static should keep upstream Cache-Control, got %q", cc)
		}
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("static asset fetched %d times, want 1 (cache miss only once)", got)
	}

	w := serve(gw, newReq("GET", "/app/qBittorrent-VueTorrent/assets/index-abc12345.js", nil))
	if cc := w.Header().Get("Cache-Control"); cc != longCacheValue {
		t.Fatalf("hashed asset Cache-Control = %q, want %q", cc, longCacheValue)
	}
}

func TestServeHTTPHeadDoesNotSendBody(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head></head><body>x</body></html>`))
	}))
	defer upstream.Close()
	gw := newTestGW(t, upstream.URL, "")

	w := serve(gw, newReq("HEAD", "/app/qBittorrent-VueTorrent/", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d", w.Code)
	}
	if w.Body.Len() != 0 {
		t.Fatalf("HEAD must not write a body, got %d bytes", w.Body.Len())
	}
	if cl := w.Header().Get("Content-Length"); cl == "" || cl == "0" {
		t.Fatalf("HEAD should advertise the injected length, got %q", cl)
	}
}

func TestServeHTTPRejectsOversizedBody(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	r := newReq("POST", "/app/qBittorrent-VueTorrent/api/v2/torrents/add", nil)
	r.ContentLength = maxBodyBytes + 1
	w := serve(gw, r)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", w.Code)
	}
	if !strings.Contains(w.Body.String(), "请求体过大或长度非法") {
		t.Fatalf("body = %s", w.Body.String())
	}
}

func TestServeHTTPUpstreamDown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // 端口立刻没人监听

	gw := newTestGW(t, "http://"+addr, "")
	w := serve(gw, newReq("GET", "/app/qBittorrent-VueTorrent/", nil))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("GET status = %d, want 502", w.Code)
	}

	w = serve(gw, newReq("POST", "/app/qBittorrent-VueTorrent/api/v2/torrents/add", strings.NewReader("x")))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("POST status = %d, want 502", w.Code)
	}
	if !strings.Contains(w.Body.String(), "后端连接中断，请重试") {
		t.Fatalf("POST body = %s", w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// 自有 API
// ---------------------------------------------------------------------------

func TestOwnedAPIs(t *testing.T) {
	for _, path := range []string{"/api/download-path", "/api/mcp/config"} {
		if !ownedAPIs[path] {
			t.Errorf("application API endpoint %q must remain owned by the gateway", path)
		}
	}
}

func TestOwnedAPITokenGuard(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")

	r := newReq("GET", "/app/qBittorrent-VueTorrent/api/download-path", nil)
	if w := serve(gw, r); w.Code != http.StatusForbidden {
		t.Fatalf("missing token status = %d, want 403", w.Code)
	}

	r = newReq("GET", "/app/qBittorrent-VueTorrent/api/download-path", nil)
	r.Header.Set("X-Qbt-Token", gw.apiToken)
	if w := serve(gw, r); w.Code != http.StatusOK {
		t.Fatalf("valid token status = %d, want 200: %s", w.Code, w.Body.String())
	}

	r = newReq("GET", "/app/qBittorrent-VueTorrent/api/download-path", nil)
	r.Header.Set("X-Qbt-Token", gw.apiToken)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	if w := serve(gw, r); w.Code != http.StatusForbidden {
		t.Fatalf("cross-site status = %d, want 403", w.Code)
	}
}

func TestDownloadPathEndpoint(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	content := "[BitTorrent]\nSession\\DefaultSavePath=/vol1/@appshare/qbittorrent/downloads/\n"
	if err := os.WriteFile(cfg, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, "http://127.0.0.1:1", cfg)

	r := newReq("GET", "/app/qBittorrent-VueTorrent/api/download-path", nil)
	r.Header.Set("X-Qbt-Token", gw.apiToken)
	w := serve(gw, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	var payload struct {
		Success     bool   `json:"success"`
		Path        string `json:"path"`
		DisplayPath string `json:"displayPath"`
		HasACL      bool   `json:"hasACL"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Path != "/vol1/@appshare/qbittorrent/downloads/" {
		t.Fatalf("path = %q", payload.Path)
	}
	// 没有 fnOS 开放 API token 时 displayPath 必须降级为真实路径
	if payload.DisplayPath != payload.Path {
		t.Fatalf("displayPath = %q, want fallback to real path", payload.DisplayPath)
	}
}

func TestSetSavePathValidation(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	if err := os.WriteFile(cfg, []byte("[BitTorrent]\nSession\\DefaultSavePath=/old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, "http://127.0.0.1:1", cfg)

	cases := []struct {
		name string
		body string
		want int
	}{
		{"relative", `{"path":"rel/path"}`, http.StatusBadRequest},
		{"empty", `{"path":"  "}`, http.StatusBadRequest},
		{"newline", `{"path":"/vol1/a\nWebUI\\LocalHostAuth=false"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		r := newReq("POST", "/app/qBittorrent-VueTorrent/api/set-save-path", strings.NewReader(tc.body))
		r.Header.Set("X-Qbt-Token", gw.apiToken)
		r.Header.Set("Content-Type", "application/json")
		if w := serve(gw, r); w.Code != tc.want {
			t.Errorf("%s: status = %d, want %d (%s)", tc.name, w.Code, tc.want, w.Body.String())
		}
	}

	// 合法路径：目录会被创建、配置被改写；后端不可用 → applied=false 但仍 200
	dir := filepath.Join(t.TempDir(), "downloads")
	r := newReq("POST", "/app/qBittorrent-VueTorrent/api/set-save-path",
		strings.NewReader(fmt.Sprintf(`{"path":%q}`, dir)))
	r.Header.Set("X-Qbt-Token", gw.apiToken)
	w := serve(gw, r)
	if w.Code != http.StatusOK {
		t.Fatalf("valid path status = %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"applied":false`) {
		t.Fatalf("backend down should report applied=false: %s", w.Body.String())
	}
	updated, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updated), "Session\\DefaultSavePath="+dir) {
		t.Fatalf("config not updated:\n%s", updated)
	}
}

func TestMCPConfigEndpoint(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	if err := os.WriteFile(cfg, []byte("[WebUI]\nPort=8080\nAPIKey=abc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, "http://127.0.0.1:1", cfg)

	r := newReq("GET", "/app/qBittorrent-VueTorrent/api/mcp/config", nil)
	r.Header.Set("X-Qbt-Token", gw.apiToken)
	w := serve(gw, r)
	if w.Code != http.StatusOK {
		t.Fatalf("GET status = %d: %s", w.Code, w.Body.String())
	}
	var payload struct {
		Success        bool   `json:"success"`
		Enabled        bool   `json:"enabled"`
		Port           int    `json:"port"`
		AllowDangerous bool   `json:"allowDangerous"`
		APIKey         string `json:"apiKey"`
		WebUIPort      int    `json:"webuiPort"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.APIKey != "abc" {
		t.Fatalf("apiKey = %q", payload.APIKey)
	}
	if payload.Port != gw.targetPort()+1 {
		t.Fatalf("default mcp port = %d, want %d", payload.Port, gw.targetPort()+1)
	}

	body := `{"enabled":true,"port":8099,"allowDangerous":true}`
	r = newReq("POST", "/app/qBittorrent-VueTorrent/api/mcp/config", strings.NewReader(body))
	r.Header.Set("X-Qbt-Token", gw.apiToken)
	if w := serve(gw, r); w.Code != http.StatusOK {
		t.Fatalf("POST status = %d: %s", w.Code, w.Body.String())
	}
	conf, err := os.ReadFile(filepath.Join(filepath.Dir(cfg), "mcp.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(conf), "MCP_PORT=8099") || !strings.Contains(string(conf), "MCP_ENABLED=true") {
		t.Fatalf("mcp.conf = %q", conf)
	}

	// 非法端口
	r = newReq("POST", "/app/qBittorrent-VueTorrent/api/mcp/config", strings.NewReader(`{"enabled":true,"port":80}`))
	r.Header.Set("X-Qbt-Token", gw.apiToken)
	if w := serve(gw, r); w.Code != http.StatusBadRequest {
		t.Fatalf("bad port status = %d, want 400", w.Code)
	}

	// 不支持的方法
	r = newReq("DELETE", "/app/qBittorrent-VueTorrent/api/mcp/config", nil)
	r.Header.Set("X-Qbt-Token", gw.apiToken)
	if w := serve(gw, r); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE status = %d, want 405", w.Code)
	}
}

// ---------------------------------------------------------------------------
// WebSocket 隧道
// ---------------------------------------------------------------------------

func TestWebSocketTunnel(t *testing.T) {
	// 假 qBittorrent：接受升级、回 101，之后把收到的字节原样回显
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	pathCh := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		br := bufio.NewReader(conn)
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		pathCh <- strings.TrimSpace(strings.SplitN(line, " ", 3)[1])
		key := ""
		for {
			l, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if l == "\r\n" {
				break
			}
			if strings.HasPrefix(strings.ToLower(l), "sec-websocket-key:") {
				key = strings.TrimSpace(strings.SplitN(l, ":", 2)[1])
			}
		}
		sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		accept := base64.StdEncoding.EncodeToString(sum[:])
		fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n"+
			"Connection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
		_, _ = io.Copy(conn, br)
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	gw := newGateway(filepath.Join(t.TempDir(), "qbt.sock"), host, port, "")
	g = gw

	srv := httptest.NewServer(gw)
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	req := "GET /app/qBittorrent-VueTorrent/ws?x=1 HTTP/1.1\r\n" +
		"Host: gw.local\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	head, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(head, "101") {
		t.Fatalf("handshake response = %q", head)
	}
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if l == "\r\n" {
			break
		}
	}
	if got := <-pathCh; got != "/ws?x=1" {
		t.Fatalf("upstream ws path = %q, want /ws?x=1", got)
	}

	payload := []byte("ping-payload")
	if _, err := conn.Write(payload); err != nil {
		t.Fatal(err)
	}
	echo := make([]byte, len(payload))
	if _, err := io.ReadFull(br, echo); err != nil {
		t.Fatalf("echo: %v", err)
	}
	if !bytes.Equal(echo, payload) {
		t.Fatalf("echo = %q", echo)
	}
}

// ---------------------------------------------------------------------------
// 端口探测
// ---------------------------------------------------------------------------

func TestProbePort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)

	if got := probePort("127.0.0.1", port); got != 1 {
		t.Fatalf("listening port probe = %d, want 1 (in use)", got)
	}
	// 换一个大概率空闲的端口
	if got := probePort("127.0.0.1", port+1); got != 0 && got != 1 {
		t.Fatalf("free port probe = %d, want 0 or 1", got)
	}
	// 本机不存在的地址 → 2（不归因于端口占用）
	if got := probePort("203.0.113.9", 12345); got != 2 {
		t.Fatalf("unbindable address probe = %d, want 2", got)
	}
}

// ---------------------------------------------------------------------------
// 残留 socket / 辅助函数
// ---------------------------------------------------------------------------

func TestClearStaleSocket(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "qbt.sock")

	// 文件不存在：视为干净启动
	if err := clearStaleSocket(sock); err != nil {
		t.Fatalf("missing socket: %v", err)
	}

	// 死 socket 的残留（这里用普通文件模拟）：应被删掉
	if err := os.WriteFile(sock, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := clearStaleSocket(sock); err != nil {
		t.Fatalf("stale socket: %v", err)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("stale socket was not removed")
	}

	// 有人在监听：拒绝启动，且不能删对方的 socket
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("unix sockets unsupported here: %v", err)
	}
	defer ln.Close()
	err = clearStaleSocket(sock)
	if err == nil || !strings.Contains(err.Error(), "another gateway is already listening") {
		t.Fatalf("live socket not rejected: %v", err)
	}
	if _, statErr := os.Stat(sock); statErr != nil {
		t.Fatalf("live socket must be left in place: %v", statErr)
	}
}

func TestIsHashedAsset(t *testing.T) {
	cases := map[string]bool{
		"/assets/index-B1x2Y3z4.js":     true,
		"/assets/index-abc12345.css":    true,
		"/assets/main-DEFG7890.woff2":   true,
		"/assets/index-abcdefgh.js":     false, // 全小写纯字母：不当作哈希（避免误长缓存）
		"/assets/logo.png":              false,
		"/sw.js":                        false,
		"/js/app.js":                    false,
		"/assets/index-B1x2Y3z4.js?v=1": false, // 与 Python 一致：带 query 不参与哈希判定
		"/assets/a-b-c-d-e-f-g-h-i.jss": false,
	}
	for path, want := range cases {
		if got := isHashedAsset(path); got != want {
			t.Errorf("isHashedAsset(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestRewriteReferer(t *testing.T) {
	backend := "http://127.0.0.1:8080"
	cases := map[string]string{
		"https://nas.example.com/app/qBittorrent-VueTorrent/": "http://127.0.0.1:8080/app/qBittorrent-VueTorrent/",
		"http://nas.example.com":                              backend,
		"ftp://nas.example.com/app":                           "ftp://nas.example.com/app",
		"http:///no-host":                                     "http:///no-host",
		"":                                                    "",
	}
	for in, want := range cases {
		if got := rewriteReferer(in, backend); got != want {
			t.Errorf("rewriteReferer(%q) = %q, want %q", in, got, want)
		}
	}
}

// ---------------------------------------------------------------------------
// 设置页「选完目录 → 点保存 → 路径又变回旧值」的兜底
// ---------------------------------------------------------------------------

// TestSetPreferencesSavePathOverride 复现用户反馈的链路：
//  1. 用文件选择器把默认保存路径改成新目录（走 /api/set-save-path）；
//  2. 用户接着点 VueTorrent 的「保存」，提交的却是启动时的 preferences 快照，
//     save_path 仍是旧值；
//  3. 网关转发时把旧值换回新值，路径不再「消失」。
//
// TestSetPreferencesPassesThroughStaleSnapshot 守护「保存时不再猜用户意图」。
// 设置页保存提交的是启动时的快照；网关不再把里面的旧路径改写成刚选好的目录，
// 因为「旧值」和「用户主动清空」长得一样，猜错就会让取消勾选永远不生效。
func TestSetPreferencesSavePathOverride(t *testing.T) {
	bodies := make(chan string, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		// 网关写完会 GET preferences 回读确认；空体的 GET 不参与断言。
		if len(body) > 0 {
			select {
			case bodies <- string(body):
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	if err := os.WriteFile(cfg, []byte("[BitTorrent]\nSession\\DefaultSavePath=/vol1/old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, upstream.URL, cfg)

	newDir := filepath.Join(t.TempDir(), "downloads")
	var lastRaw string
	body := fmt.Sprintf(`{"path":%q}`, newDir)
	r := newReq("POST", appPrefix+"/api/set-save-path", strings.NewReader(body))
	r.Header.Set("X-Qbt-Token", gw.apiToken)
	r.Header.Set("Content-Type", "application/json")
	if w := serve(gw, r); w.Code != http.StatusOK {
		t.Fatalf("set-save-path status = %d: %s", w.Code, w.Body.String())
	}

	// VueTorrent 保存：提交的是旧快照
	stale := `{"save_path":"/vol1/old","temp_path":"/vol1/old/temp","max_ratio":"1"}`
	postPrefs := func() {
		form := url.Values{"json": {stale}}.Encode()
		req := newReq("POST", appPrefix+"/api/v2/app/setPreferences", strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if w := serve(gw, req); w.Code != http.StatusOK {
			t.Fatalf("setPreferences status = %d: %s", w.Code, w.Body.String())
		}
	}
	readPrefs := func() map[string]any {
		// 上游会先后收到两类 setPreferences：网关自己「实时应用」时发的
		// （save_path/temp_path 两个字段），以及 VueTorrent 保存时经代理转发
		// 的快照（带 max_ratio 等完整字段）。这里只看后者。
		deadline := time.After(3 * time.Second)
		for {
			select {
			case raw := <-bodies:
				lastRaw = raw
				form, err := url.ParseQuery(raw)
				if err != nil {
					t.Fatalf("forwarded body is not a form: %q", raw)
				}
				var prefs map[string]any
				if err := json.Unmarshal([]byte(form.Get("json")), &prefs); err != nil {
					t.Fatalf("forwarded json invalid: %q", form.Get("json"))
				}
				if _, ok := prefs["max_ratio"]; ok {
					return prefs
				}
			case <-deadline:
				t.Fatal("upstream 没收到 VueTorrent 的 setPreferences")
				return nil
			}
		}
	}

	postPrefs()
	prefs := readPrefs()
	if got := prefs["save_path"]; got != "/vol1/old" {
		t.Fatalf("save_path = %v, 快照值应原样转发（不该改写成 %q）", got, newDir)
	}
	if got := prefs["temp_path"]; got != "/vol1/old/temp" {
		t.Fatalf("temp_path = %v, 不该被联动改写 (raw=%s)", got, lastRaw)
	}
	if prefs["max_ratio"] != "1" {
		t.Fatalf("其余字段不应被改动: %v", prefs)
	}

	// 反复保存同样不受影响：没有任何待消费的改写意图
	postPrefs()
	prefs = readPrefs()
	if got := prefs["save_path"]; got != "/vol1/old" {
		t.Fatalf("second save should pass through, got %v", got)
	}
}

// TestSetPreferencesKeepsWebUIPassword 守护「VueTorrent 里改密码，保存后不生效」。
//
// qBittorrent 的 GET /api/v2/app/preferences 只回 web_ui_username，从不回
// web_ui_password（密码是只写字段）。网关「剔除本版本不认识的键」如果只按 GET 的
// 键集合判断，就会把这个键删掉——保存回 200、密码没变，且没有任何错误可查。
//
// 另一头：qBittorrent 对 web_ui_password 有「至少 6 位」的硬校验，空串会让整份
// 保存 400（用户名、路径一起白填），所以空白值必须在转发前剔掉而不是发过去。
func TestSetPreferencesKeepsWebUIPassword(t *testing.T) {
	forwarded := make(chan map[string]any, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/app/preferences") {
			// 真实响应的样子：有用户名，没有密码。
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"web_ui_username":"qbt","web_ui_port":8080,"save_path":"/vol1/dl"}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		if form, err := url.ParseQuery(string(body)); err == nil {
			if raw := form.Get("json"); raw != "" {
				var prefs map[string]any
				if json.Unmarshal([]byte(raw), &prefs) == nil {
					select {
					case forwarded <- prefs:
					default:
					}
				}
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	if err := os.WriteFile(cfg, []byte("[WebUI]\nUsername=qbt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, upstream.URL, cfg)

	save := func(payload string) map[string]any {
		form := url.Values{"json": {payload}}.Encode()
		req := newReq("POST", appPrefix+"/api/v2/app/setPreferences", strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if w := serve(gw, req); w.Code != http.StatusOK {
			t.Fatalf("setPreferences status = %d: %s", w.Code, w.Body.String())
		}
		select {
		case prefs := <-forwarded:
			return prefs
		case <-time.After(3 * time.Second):
			t.Fatal("upstream 没收到 setPreferences")
			return nil
		}
	}

	// 1) 填了密码：必须原样转发，否则用户看到的「保存成功」是假的。
	prefs := save(`{"web_ui_username":"qbt","web_ui_password":"123456","save_path":"/vol1/dl"}`)
	if got := prefs["web_ui_password"]; got != "123456" {
		t.Fatalf("web_ui_password = %v，只写键不该被当成未知键剔除", got)
	}

	// 2) 清空密码：空串转发过去会让整份保存 400，必须在转发前删除。
	prefs = save(`{"web_ui_username":"qbt","web_ui_password":"","save_path":"/vol1/dl"}`)
	if _, ok := prefs["web_ui_password"]; ok {
		t.Fatalf("空密码不应转发: %v", prefs)
	}

	// 3) 白名单本身仍要生效：真·未知键照旧剔除。
	prefs = save(`{"web_ui_username":"qbt","save_path":"/vol1/dl","totally_unknown_key":"x"}`)
	if _, ok := prefs["totally_unknown_key"]; ok {
		t.Fatalf("未知键应被剔除: %v", prefs)
	}
}

// TestSetPrefPathExportDir 复现「将 .torrent 文件复制到」字段的链路（2.39 新键）：
// 选完目录先经 /api/set-pref-path 实时写入（torrent_files_backup_dir +
// torrent_files_backup_enabled + conf），随后 VueTorrent「保存」转发整份快照时，
// 网关原样转发，不按「旧值 → 新值」猜意图。
func TestSetPrefPathExportDir(t *testing.T) {
	bodies := make(chan string, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		// 空体的 GET（回读校验）不参与断言
		if len(body) > 0 {
			select {
			case bodies <- string(body):
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	if err := os.WriteFile(cfg, []byte("[BitTorrent]\nSession\\DefaultSavePath=/vol1/dl\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, upstream.URL, cfg)

	newDir := filepath.Join(t.TempDir(), "torrents")
	oldDir := "/vol1/old-torrents"
	body := fmt.Sprintf(`{"key":"torrent_files_backup_dir","path":%q}`, newDir)
	r := newReq("POST", appPrefix+"/api/set-pref-path", strings.NewReader(body))
	r.Header.Set("X-Qbt-Token", gw.apiToken)
	r.Header.Set("Content-Type", "application/json")
	if w := serve(gw, r); w.Code != http.StatusOK {
		t.Fatalf("set-pref-path status = %d: %s", w.Code, w.Body.String())
	}
	// 排掉网关自己实时应用时发的那次 setPreferences
	select {
	case raw := <-bodies:
		parsed, err := url.ParseQuery(raw)
		if err != nil {
			t.Fatalf("forwarded body is not a form: %q", raw)
		}
		var prefs map[string]any
		if err := json.Unmarshal([]byte(parsed.Get("json")), &prefs); err != nil {
			t.Fatalf("forwarded json invalid: %q", parsed.Get("json"))
		}
		if got, _ := prefs["torrent_files_backup_dir"].(string); got != newDir {
			t.Fatalf("应发送新键 torrent_files_backup_dir=%q，got %v", newDir, prefs["torrent_files_backup_dir"])
		}
		if got, _ := prefs["torrent_files_backup_enabled"].(bool); !got {
			t.Fatal("选完目录必须把 torrent_files_backup_enabled 打开")
		}
		if _, has := prefs["export_dir"]; has {
			t.Fatalf("不该再发旧键 export_dir: %v", prefs["export_dir"])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("upstream 没收到实时应用的 setPreferences")
	}

	// VueTorrent 保存：提交新键快照。网关按原样转发，不做「旧值替换」。
	stale := fmt.Sprintf(`{"save_path":"/vol1/dl","torrent_files_backup_dir":%q,"torrent_files_backup_enabled":true,"max_ratio":"1"}`, oldDir)
	form := url.Values{"json": {stale}}.Encode()
	req := newReq("POST", appPrefix+"/api/v2/app/setPreferences", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if w := serve(gw, req); w.Code != http.StatusOK {
		t.Fatalf("setPreferences status = %d: %s", w.Code, w.Body.String())
	}
	select {
	case raw := <-bodies:
		parsed, err := url.ParseQuery(raw)
		if err != nil {
			t.Fatalf("forwarded body is not a form: %q", raw)
		}
		var prefs map[string]any
		if err := json.Unmarshal([]byte(parsed.Get("json")), &prefs); err != nil {
			t.Fatalf("forwarded json invalid: %q", parsed.Get("json"))
		}
		if got := prefs["torrent_files_backup_dir"]; got != oldDir {
			t.Fatalf("torrent_files_backup_dir = %v, 应原样转发 %q", got, oldDir)
		}
		if got := prefs["torrent_files_backup_enabled"]; got != true {
			t.Fatalf("torrent_files_backup_enabled 不应被误改: %v", got)
		}
		if got := prefs["save_path"]; got != "/vol1/dl" {
			t.Fatalf("save_path 不应被误改: %v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("upstream 没收到 VueTorrent 的 setPreferences")
	}

	// 白名单外的键必须拒绝
	for _, key := range []string{"save_path", "web_ui_password", "listen_port"} {
		bad := fmt.Sprintf(`{"key":%q,"path":%q}`, key, newDir)
		br := newReq("POST", appPrefix+"/api/set-pref-path", strings.NewReader(bad))
		br.Header.Set("X-Qbt-Token", gw.apiToken)
		br.Header.Set("Content-Type", "application/json")
		if w := serve(gw, br); w.Code != http.StatusBadRequest {
			t.Fatalf("key %q status = %d, want 400", key, w.Code)
		}
	}
}

// TestSetPrefPathUsesAPIKeyWhenForbidden 覆盖真实环境最常见的一种失败：
// qBittorrent 开了 CSRF / 关掉本地免认证后，裸请求被 403。
// 网关应从配置里取 Web API Key，带 Bearer 重试并真正写进去。
func TestSetPrefPathUsesAPIKeyWhenForbidden(t *testing.T) {
	var mu sync.Mutex
	stored := ""
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-key" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/app/preferences"):
			mu.Lock()
			v := stored
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(fmt.Sprintf(`{"torrent_files_backup_dir":%q}`, v)))
		case strings.HasSuffix(r.URL.Path, "/app/setPreferences"):
			body, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(body))
			var prefs map[string]string
			_ = json.Unmarshal([]byte(form.Get("json")), &prefs)
			mu.Lock()
			stored = prefs["torrent_files_backup_dir"]
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer upstream.Close()

	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	content := "[BitTorrent]\nSession\\DefaultSavePath=/vol1/dl\n[WebUI]\nAPIKey=secret-key\n"
	if err := os.WriteFile(cfg, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, upstream.URL, cfg)

	dir := t.TempDir()
	body := fmt.Sprintf(`{"key":"torrent_files_backup_dir","path":%q}`, dir)
	r := newReq("POST", appPrefix+"/api/set-pref-path", strings.NewReader(body))
	r.Header.Set("X-Qbt-Token", gw.apiToken)
	r.Header.Set("Content-Type", "application/json")
	w := serve(gw, r)
	if w.Code != http.StatusOK {
		t.Fatalf("403 环境下应能靠 API Key 写入，got %d: %s", w.Code, w.Body.String())
	}
	mu.Lock()
	got := stored
	mu.Unlock()
	if got != dir {
		t.Fatalf("上游收到的 torrent_files_backup_dir = %q, want %q", got, dir)
	}

	// 配置里没有 API Key 且登录也失败时，必须明确报错，不能假装成功。
	if err := os.WriteFile(cfg, []byte("[BitTorrent]\nSession\\DefaultSavePath=/vol1/dl\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gw2 := newTestGW(t, upstream.URL, cfg)
	r2 := newReq("POST", appPrefix+"/api/set-pref-path", strings.NewReader(body))
	r2.Header.Set("X-Qbt-Token", gw2.apiToken)
	r2.Header.Set("Content-Type", "application/json")
	if w := serve(gw2, r2); w.Code != http.StatusBadGateway {
		t.Fatalf("鉴权失败时应返回 502，got %d: %s", w.Code, w.Body.String())
	}
}

// TestPrefPathRetryAfterAsyncApply 固定「回读会短重试一次」的行为：
// 第一次 GET 还拿到旧快照、第二次才是新值，网关不能就此判成写入失败。
// 注意这不是本次真机故障的原因（那次是 5.3 键名改名导致静默丢弃），
// 只是回读校验的时序下限。
func TestPrefPathRetryAfterAsyncApply(t *testing.T) {
	var mu sync.Mutex
	stored := ""
	gets := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/app/preferences") {
			mu.Lock()
			gets++
			snapshot := stored
			first := gets == 1
			mu.Unlock()
			if first {
				snapshot = "" // 第一次回读仍是旧快照
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(fmt.Sprintf(`{"torrent_files_backup_dir":%q}`, snapshot)))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/app/setPreferences") {
			body, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(body))
			var prefs map[string]string
			_ = json.Unmarshal([]byte(form.Get("json")), &prefs)
			mu.Lock()
			stored = prefs["torrent_files_backup_dir"]
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	if err := os.WriteFile(cfg, []byte("[BitTorrent]\nSession\\DefaultSavePath=/vol1/dl\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, upstream.URL, cfg)

	dir := t.TempDir()
	body := fmt.Sprintf(`{"key":"torrent_files_backup_dir","path":%q}`, dir)
	r := newReq("POST", appPrefix+"/api/set-pref-path", strings.NewReader(body))
	r.Header.Set("X-Qbt-Token", gw.apiToken)
	r.Header.Set("Content-Type", "application/json")
	if w := serve(gw, r); w.Code != http.StatusOK {
		t.Fatalf("异步落盘应被重试兜住，got %d: %s", w.Code, w.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if gets < 2 {
		t.Fatalf("只回读 %d 次，没走重试", gets)
	}
}

// TestSetPrefPathRenamedKeysOn53 覆盖 qBittorrent 5.3 的新键名：
// VueTorrent 2.39 直接发 torrent_files_backup_dir(_finished_backup_dir)，
// 网关只发这一个键并在旁边打开 *_enabled 开关；不再带旧键 export_dir。
func TestSetPrefPathRenamedKeysOn53(t *testing.T) {
	var mu sync.Mutex
	stored := ""
	enabled := false
	sentOld := false
	sentNew := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/app/preferences"):
			mu.Lock()
			v := stored
			mu.Unlock()
			// 5.3 只返回新键名，旧键完全不存在
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(fmt.Sprintf(`{"torrent_files_backup_dir":%q}`, v)))
		case strings.HasSuffix(r.URL.Path, "/app/setPreferences"):
			body, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(body))
			var prefs map[string]any
			_ = json.Unmarshal([]byte(form.Get("json")), &prefs)
			mu.Lock()
			if v, ok := prefs["torrent_files_backup_dir"].(string); ok {
				stored = v
				sentNew = true
			}
			if _, ok := prefs["export_dir"]; ok {
				sentOld = true
			}
			if v, ok := prefs["torrent_files_backup_enabled"].(bool); ok && v {
				enabled = true
			}
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer upstream.Close()

	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	if err := os.WriteFile(cfg, []byte("[BitTorrent]\nSession\\DefaultSavePath=/vol1/dl\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, upstream.URL, cfg)

	dir := t.TempDir()
	body := fmt.Sprintf(`{"key":"torrent_files_backup_dir","path":%q}`, dir)
	r := newReq("POST", appPrefix+"/api/set-pref-path", strings.NewReader(body))
	r.Header.Set("X-Qbt-Token", gw.apiToken)
	r.Header.Set("Content-Type", "application/json")
	if w := serve(gw, r); w.Code != http.StatusOK {
		t.Fatalf("5.3 改名后应能写入，got %d: %s", w.Code, w.Body.String())
	}
	mu.Lock()
	gotStored, gotEnabled, gotOld, gotNew := stored, enabled, sentOld, sentNew
	mu.Unlock()
	if gotStored != dir {
		t.Fatalf("上游收到的 torrent_files_backup_dir = %q, want %q", gotStored, dir)
	}
	if !gotNew {
		t.Fatal("应发送 5.3 的新键名 torrent_files_backup_dir")
	}
	if gotOld {
		t.Fatal("旧键 export_dir 这个版本不认识，不该再发出去拖累整份请求")
	}
	if !gotEnabled {
		t.Fatal("必须同时打开 torrent_files_backup_enabled，否则目录不生效")
	}
	if data, err := os.ReadFile(cfg); err == nil {
		if !strings.Contains(string(data), `Session\TorrentBackupDirectory=`) {
			t.Fatalf("配置文件里应写入新键名: %s", string(data))
		}
	}
}

// TestPreferencesGETPassesThroughNewKeys 覆盖读取侧：VueTorrent 2.39 自己按
// WebAPI 版本使用 5.3 的 torrent_files_* 新键，网关不再做旧键别名翻译——
// 响应原样透传，既不丢新键，也不塞进前端不渲染的 export_dir / export_dir_fin。
func TestPreferencesGETPassesThroughNewKeys(t *testing.T) {
	body := `{"save_path":"/vol1/dl",` +
		`"torrent_files_backup_dir":"backup","torrent_files_backup_enabled":false,` +
		`"torrent_files_finished_backup_dir":"/vol1/1000/pt","torrent_files_finished_backup_dir_enabled":true}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/app/preferences") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	if err := os.WriteFile(cfg, []byte("[BitTorrent]\nSession\\DefaultSavePath=/vol1/dl\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, upstream.URL, cfg)

	w := serve(gw, newReq("GET", appPrefix+"/api/v2/app/preferences", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("preferences status = %d", w.Code)
	}
	if got := strings.TrimSpace(w.Body.String()); got != body {
		t.Fatalf("preferences 应原样透传，\n got: %s\nwant: %s", got, body)
	}
	var prefs map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &prefs); err != nil {
		t.Fatalf("响应不是 JSON: %q", w.Body.String())
	}
	if _, has := prefs["export_dir"]; has {
		t.Fatalf("不该再补旧键 export_dir 别名: %v", prefs["export_dir"])
	}
	if _, has := prefs["export_dir_fin"]; has {
		t.Fatalf("不该再补旧键 export_dir_fin 别名: %v", prefs["export_dir_fin"])
	}
}

// TestSetPreferencesRecheckboxReopensBackupDir 覆盖「取消勾选 → 再勾上 → 保存」：
// 2.39 的勾选框直接绑定 torrent_files_backup_enabled 开关，重新勾上时由前端把
// 目录与开关一起提交；网关原样转发，不再做新旧键互翻，也不塞旧键 export_dir。
func TestSetPreferencesRecheckboxReopensBackupDir(t *testing.T) {
	bodies := make(chan string, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/app/preferences") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"torrent_files_backup_dir":"","torrent_files_backup_enabled":false}`))
			return
		}
		if body, _ := io.ReadAll(r.Body); len(body) > 0 {
			select {
			case bodies <- string(body):
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	if err := os.WriteFile(cfg, []byte("[BitTorrent]\nSession\\DefaultSavePath=/vol1/dl\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, upstream.URL, cfg)

	payload := `{"torrent_files_backup_dir":"/vol1/1000/pt","torrent_files_backup_enabled":true,"save_path":"/vol1/dl"}`
	form := url.Values{"json": {payload}}.Encode()
	req := newReq("POST", appPrefix+"/api/v2/app/setPreferences", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if w := serve(gw, req); w.Code != http.StatusOK {
		t.Fatalf("setPreferences status = %d: %s", w.Code, w.Body.String())
	}
	select {
	case raw := <-bodies:
		parsed, err := url.ParseQuery(raw)
		if err != nil {
			t.Fatalf("forwarded body is not a form: %q", raw)
		}
		var prefs map[string]any
		if err := json.Unmarshal([]byte(parsed.Get("json")), &prefs); err != nil {
			t.Fatalf("forwarded json invalid: %q", parsed.Get("json"))
		}
		if got, _ := prefs["torrent_files_backup_dir"].(string); got != "/vol1/1000/pt" {
			t.Fatalf("重新勾选后目录应写回，实际发出去的是 %q", got)
		}
		if got, _ := prefs["torrent_files_backup_enabled"].(bool); !got {
			t.Fatal("重新勾选时启用开关必须为 true")
		}
		if _, has := prefs["export_dir"]; has {
			t.Fatalf("不该再补旧键 export_dir: %v", prefs["export_dir"])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("upstream 没收到 setPreferences")
	}
}

// TestSetPreferencesHonorsClearedExportDir 覆盖「取消勾选 → 保存」：
// 用户提交的空目录与关闭的开关必须原样发出去（早先按旧快照改写会让关闭操作
// 永远不生效），同时配置文件里的旧值要一起清掉，免得重启后又被捡回来。
func TestSetPreferencesHonorsClearedExportDir(t *testing.T) {
	bodies := make(chan string, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if len(body) > 0 {
			select {
			case bodies <- string(body):
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	seed := "[BitTorrent]\nSession\\DefaultSavePath=/vol1/dl\n" +
		"Session\\TorrentBackupDirectory=/vol1/1000/pt\nSession\\TorrentBackupEnabled=true\n"
	if err := os.WriteFile(cfg, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, upstream.URL, cfg)

	// 用户取消「将 .torrent 文件复制到」的勾选后保存：2.39 提交的是新键
	// torrent_files_backup_enabled=false（输入框禁用，目录值可能仍是旧的）。
	payload := `{"torrent_files_backup_dir":"","torrent_files_backup_enabled":false,"save_path":"/vol1/dl"}`
	form := url.Values{"json": {payload}}.Encode()
	req := newReq("POST", appPrefix+"/api/v2/app/setPreferences", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if w := serve(gw, req); w.Code != http.StatusOK {
		t.Fatalf("setPreferences status = %d: %s", w.Code, w.Body.String())
	}
	select {
	case raw := <-bodies:
		parsed, err := url.ParseQuery(raw)
		if err != nil {
			t.Fatalf("forwarded body is not a form: %q", raw)
		}
		var prefs map[string]any
		if err := json.Unmarshal([]byte(parsed.Get("json")), &prefs); err != nil {
			t.Fatalf("forwarded json invalid: %q", parsed.Get("json"))
		}
		if got, _ := prefs["torrent_files_backup_dir"].(string); got != "" {
			t.Fatalf("取消勾选后目录应被清空，实际发出去的是 %q", got)
		}
		if got, _ := prefs["torrent_files_backup_enabled"].(bool); got {
			t.Fatal("取消勾选时启用开关必须为 false")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("upstream 没收到 setPreferences")
	}

	// 配置文件也要跟着清空，否则重启应用后 qBittorrent 又会把目录捡回来
	data, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	conf := string(data)
	if !strings.Contains(conf, "Session\\TorrentBackupDirectory=\n") && !strings.HasSuffix(conf, "Session\\TorrentBackupDirectory=") {
		t.Fatalf("配置里的备份目录应被清空: %s", conf)
	}
	if !strings.Contains(conf, "Session\\TorrentBackupEnabled=false") {
		t.Fatalf("配置里的启用开关应为 false: %s", conf)
	}
}

// TestSetSavePathKeepsCustomTempPath 守护「改默认保存路径不挪走未完成目录」：
// 用户单独配过未完成目录（不在保存路径/temp 下）时，选新保存目录不能把它覆盖。
func TestSetSavePathKeepsCustomTempPath(t *testing.T) {
	bodies := make(chan string, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/app/preferences") {
			_, _ = w.Write([]byte(`{"save_path":"/vol1/old","temp_path":"/vol2/incomplete","temp_path_enabled":true}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		if len(body) > 0 {
			select {
			case bodies <- string(body):
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	seed := "[BitTorrent]\nSession\\DefaultSavePath=/vol1/old\nSession\\TempPath=/vol2/incomplete\nSession\\TempPathEnabled=true\n"
	if err := os.WriteFile(cfg, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, upstream.URL, cfg)

	newDir := filepath.Join(t.TempDir(), "downloads")
	r := newReq("POST", appPrefix+"/api/set-save-path", strings.NewReader(fmt.Sprintf(`{"path":%q}`, newDir)))
	r.Header.Set("X-Qbt-Token", gw.apiToken)
	r.Header.Set("Content-Type", "application/json")
	if w := serve(gw, r); w.Code != http.StatusOK {
		t.Fatalf("set-save-path status = %d: %s", w.Code, w.Body.String())
	}
	select {
	case raw := <-bodies:
		parsed, _ := url.ParseQuery(raw)
		var prefs map[string]any
		if err := json.Unmarshal([]byte(parsed.Get("json")), &prefs); err != nil {
			t.Fatalf("forwarded json invalid: %q", parsed.Get("json"))
		}
		if got, _ := prefs["save_path"].(string); got != newDir {
			t.Fatalf("save_path = %v, want %q", got, newDir)
		}
		if _, ok := prefs["temp_path"]; ok {
			t.Fatalf("单独配过的未完成目录不该被改写，实际发出 %v", prefs["temp_path"])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("upstream 没收到 setPreferences")
	}
	data, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "Session\\TempPath=/vol2/incomplete") {
		t.Fatalf("配置里的未完成目录被改坏了: %s", data)
	}
}

// TestNativeWebUIHomeNotCachedAcrossSessions 覆盖原生 WebUI（5.3+）的登录流程：
// 未登录时首页是 public 登录页，带 SID Cookie 后同一路径返回 private 主页面。
// 首页缓存若按路径缓存会把登录页永久留下，登录成功后刷新仍停在登录页。
func TestNativeWebUIHomeNotCachedAcrossSessions(t *testing.T) {
	var hits int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if strings.Contains(r.Header.Get("Cookie"), "QBT_SID_8080=") {
			_, _ = w.Write([]byte("<html><body>private-app</body></html>"))
			return
		}
		_, _ = w.Write([]byte("<html><body>login-form</body></html>"))
	}))
	defer upstream.Close()

	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	if err := os.WriteFile(cfg, []byte("[WebUI]\nAlternativeUIEnabled=false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, upstream.URL, cfg)

	w := serve(gw, newReq("GET", appPrefix+"/", nil))
	if !strings.Contains(w.Body.String(), "login-form") {
		t.Fatalf("未登录首页应为登录页（hits=%d, code=%d）: %s", atomic.LoadInt32(&hits), w.Code, w.Body.String())
	}

	r := newReq("GET", appPrefix+"/", nil)
	r.Header.Set("Cookie", "QBT_SID_8080=abc")
	w = serve(gw, r)
	if !strings.Contains(w.Body.String(), "private-app") {
		t.Fatalf("带 SID Cookie 后应返回 private 主页面，仍是缓存登录页: %s", w.Body.String())
	}
}
