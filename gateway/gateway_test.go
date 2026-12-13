package main

import (
	"archive/tar"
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
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

func TestUpdateEndpointsAreNotOwned(t *testing.T) {
	for _, path := range []string{
		"/api/update/check",
		"/api/update/install",
		"/api/update/status",
		"/api/update/download",
	} {
		if ownedAPIs[path] {
			t.Errorf("self-update endpoint %q is still intercepted by the gateway", path)
		}
	}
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
// 更新包校验
// ---------------------------------------------------------------------------

func TestValidateFPK(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.fpk")
	f, err := os.Create(good)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "app/manifest", Mode: 0o644, Size: 3})
	_, _ = tw.Write([]byte("abc"))
	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()

	if ok, reason := validateFPK(good); !ok {
		t.Fatalf("valid fpk rejected: %s", reason)
	}

	bad := filepath.Join(dir, "bad.fpk")
	if err := os.WriteFile(bad, []byte("<html>nope</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, _ := validateFPK(bad); ok {
		t.Fatal("garbage accepted as fpk")
	}

	noManifest := filepath.Join(dir, "nomanifest.fpk")
	f2, err := os.Create(noManifest)
	if err != nil {
		t.Fatal(err)
	}
	gz2 := gzip.NewWriter(f2)
	tw2 := tar.NewWriter(gz2)
	_ = tw2.WriteHeader(&tar.Header{Name: "a/b.txt", Mode: 0o644, Size: 1})
	_, _ = tw2.Write([]byte("x"))
	_ = tw2.Close()
	_ = gz2.Close()
	_ = f2.Close()
	if ok, _ := validateFPK(noManifest); ok {
		t.Fatal("archive without manifest accepted")
	}
}

func TestCompareVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"5.3.1", "5.3.2", 1},
		{"5.3.2", "5.3.1", -1},
		{"5.3.1", "5.3.1", 0},
		{"5.3", "5.3.0", 0},
		{"5.4", "5.3.9", -1},
		// x.y.z-N：同一版本线内按数值比较修订号
		{"5.3.1-1", "5.3.1-2", 1},
		{"5.3.1-2", "5.3.1-1", -1},
		{"5.3.1-9", "5.3.1-10", 1},
		{"5.3.1-1", "5.3.1-1", 0},
		{"5.3.1", "5.3.1-1", 1},    // 无后缀 = 修订 0
		{"5.3.1-1", "5.3.1", -1},   // 反向
		{"5.3.1-9", "5.3.2-1", 1},  // 版本线优先于修订号
		{"5.3.1-99", "5.3.1.1", 1}, // -N 压不过同前缀四段历史版本（v2 更新）
		{"5.3.1.1", "5.3.1-99", -1},
		// 历史四段 5.3.1.0：第 4 段为 0，补零后等价于 5.3.1-0，因此不会挡住 5.3.1-N
		// 的更新（不需要额外的「版本归一化」）。第 4 段非 0 的历史版本仍按点分判为更高。
		{"5.3.1.0", "5.3.1-2", 1},
		{"5.3.1.0", "5.3.1-1", 1},
		{"5.3.1.0", "5.3.1", 0},
		{"5.3.1", "5.3.1.0", 0},
		{"5.3.1.0", "5.3.1.1", 1},
	}
	for _, tc := range cases {
		if got := compareVersion(tc.a, tc.b); got != tc.want {
			t.Errorf("compare(%s,%s) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

// TestReFpkVersion 锁定更新包文件名的版本提取：-N 修订号必须一起取到，
// 否则下载校验会拿 "5.3.1" 去比 API 返回的 "5.3.1-1"，更新被误判为版本不一致。
//
// 正则不写死包名（资产名里的包名是 appname，会随改名变化），只锁死
// 「-<版本>-<架构>.fpk」这个尾巴。
func TestReFpkVersion(t *testing.T) {
	cases := []struct {
		name, want string
	}{
		{"qbittorrent-5.3.1-1-amd64.fpk", "5.3.1-1"},
		{"qbittorrent-5.3.1-10-arm64.fpk", "5.3.1-10"},
		{"qbittorrent-5.3.1.1-amd64.fpk", "5.3.1.1"},
		{"qbittorrent-5.3.1-arm64.fpk", "5.3.1"},
		// 改名后的资产名（含 -N 修订号与四段历史版本）
		{"qBittorrent-VueTorrent-5.3.1-2-amd64.fpk", "5.3.1-2"},
		{"qBittorrent-VueTorrent-5.3.1-10-arm64.fpk", "5.3.1-10"},
		{"qBittorrent-VueTorrent-5.3.1-arm64.fpk", "5.3.1"},
	}
	for _, tc := range cases {
		m := reFpkVersion.FindStringSubmatch(tc.name)
		if m == nil || m[1] != tc.want {
			t.Errorf("reFpkVersion(%q) = %v, want %q", tc.name, m, tc.want)
		}
	}
	if reFpkVersion.MatchString("qBittorrent-VueTorrent-5.3.1-2-amd64.fpk.sha256") {
		t.Error("reFpkVersion 不应匹配非 .fpk 结尾的文件")
	}
}

// TestFpkAssetMatches 锁定「更新包资产属于本应用」的判定。
//
// 改名（appname: qbittorrent -> qBittorrent-VueTorrent）之后，资产名里的包名部分
// 跟着变；判定必须按当前 appname 收紧，否则会去装旧包名的包（装错包比不更新更糟）。
func TestFpkAssetMatches(t *testing.T) {
	app := "qBittorrent-VueTorrent"
	cases := []struct {
		name string
		arch string
		want bool
	}{
		{"qBittorrent-VueTorrent-5.3.1-2-amd64.fpk", "amd64", true},
		{"qBittorrent-VueTorrent-5.3.1-2-arm64.fpk", "arm64", true},
		{"qBittorrent-VueTorrent-5.3.1-2-arm64.fpk", "amd64", false}, // 架构不符
		{"qbittorrent-5.3.1-1-amd64.fpk", "amd64", false},            // 旧包名，不是本应用
		{"qBittorrent-VueTorrent-debug-amd64.fpk", "amd64", true},    // 版本形态不限制
		{"qBittorrent-VueTorrent-5.3.1-2-amd64.fpk.sha256", "amd64", false},
		{"other-5.3.1-2-amd64.fpk", "amd64", false},
	}
	for _, tc := range cases {
		if got := fpkAssetMatches(tc.name, tc.arch, app); got != tc.want {
			t.Errorf("fpkAssetMatches(%q,%q) = %v, want %v", tc.name, tc.arch, got, tc.want)
		}
	}
	if fpkAssetMatches("qBittorrent-VueTorrent-5.3.1-2-amd64.fpk", "amd64", "") {
		t.Error("appname 为空时不应匹配任何资产")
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
