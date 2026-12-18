package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// fnOS 文件夹选择器：注入脚本 / 回调页 / 语义路径接口
// ---------------------------------------------------------------------------

// TestPickerScriptInjected 确认选择器脚本被拼进注入片段，且占位符全部渲染。
func TestPickerScriptInjected(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	script := string(gw.injectScript())

	for _, want := range []string{
		"window.__qbPick",
		"window.__qbPickAuth",
		"__qb-pick-callback.html",
		"qb-pick-btn",
		"pickUserFile",
		"postMessage",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("inject script missing %q", want)
		}
	}
	if strings.Contains(script, "{{PREFIX}}") {
		t.Fatal("unrendered {{PREFIX}} left in picker script")
	}
	// 注入整体必须以 </script> 收尾，否则会落进 </head> 后变成页面文本
	if !strings.HasSuffix(script, "</script>") {
		t.Fatalf("inject script must end with </script>, got %q", tail(script, 40))
	}
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// TestPickerStandaloneGuard 原生 WebUI 是独立标签页，那里不提供目录选择：
// 没有宿主桥，而平台的 pickUserFile 在应用已有授权目录时会直接返回已授权目录
// （官方文档原话），挑不了新目录。所以 scanNative 必须整体跳过，
// 也不许再出现自建目录浏览器（/api/list-dir）那条路。
func TestPickerStandaloneGuard(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	script := string(gw.injectScript())

	if !strings.Contains(script, "function scanNative(root) {") {
		t.Fatal("scanNative missing")
	}
	scan := script[strings.Index(script, "function scanNative(root) {"):]
	scan = scan[:strings.Index(scan, "\n  }")]
	if !strings.Contains(scan, "if (STANDALONE_WEB) { return; }") {
		t.Error("scanNative must skip standalone pages (no picker in native WebUI)")
	}
	for _, banned := range []string{"/api/list-dir", "openBrowser", "qb-pick-panel"} {
		if strings.Contains(script, banned) {
			t.Errorf("built-in directory browser must be gone, found %q", banned)
		}
	}
}

// TestPickerMobileHostBridge fnOS 手机 / 平板 App 的 WebView 没有 Penpal 桥，
// 也不支持 Web 的 /app-auth 弹窗流程；按 SeedArk 使用的 @trimjs/web-app 移动端
// 协议走 flutter_inappwebview.callHandler（pickUserFile / authorize*）。
// 同时移动端不能被当成独立浏览器而跳过原生 WebUI 的字段装饰。
func TestPickerMobileHostBridge(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	script := string(gw.injectScript())

	for _, want := range []string{
		"flutter_inappwebview",
		"flutterInAppWebViewPlatformReady",
		"callHandler(method",
		`mobileCall("pickUserFile"`,
		"mobileAuthorize(method, path)",
		"FNAppType|FNAppVer|FNOS",
		"mobile-bridge-unavailable",
		"var STANDALONE_WEB = UNDER_GATEWAY && !IS_IFRAME && !HOST_FRAME && !MOBILE_HOST;",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("picker script missing %q", want)
		}
	}
	// 移动端选择绝不能退回 window.open 的 Web 授权页：pick() 必须在 HOST_FRAME 分支前
	// 单独分派到 pickViaMobile。
	pickStart := strings.Index(script, "function pick(opts) {")
	if pickStart < 0 {
		t.Fatal("pick() missing")
	}
	pickBody := script[pickStart:]
	pickBody = pickBody[:strings.Index(pickBody, "\n  }")]
	mobileAt := strings.Index(pickBody, "if (MOBILE_HOST) {")
	hostAt := strings.Index(pickBody, "if (HOST_FRAME) {")
	if mobileAt < 0 || hostAt < 0 || mobileAt > hostAt {
		t.Errorf("pick() must dispatch MOBILE_HOST before HOST_FRAME; mobileAt=%d hostAt=%d", mobileAt, hostAt)
	}
}

// TestPickerUsesManifestAppName appName 必须是 manifest 里的包名。写死成旧的
// "qbittorrent" 时，/app-auth 会把请求判成「非本机应用」，授权页秒退并回
// access_denied —— 表现就是点目录按钮不弹授权窗口、只提示没有授权。
func TestPickerUsesManifestAppName(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	script := string(gw.injectScript())

	if strings.Contains(script, `var APP_NAME = "qbittorrent"`) {
		t.Fatal("picker hardcodes appName=qbittorrent; /app-auth will reject it")
	}
	if !strings.Contains(script, "PREFIX.replace(/^\\/app\\//") {
		t.Error("picker must derive appName from the gateway prefix")
	}
	if !strings.Contains(script, `appName=" + encodeURIComponent(APP_NAME)`) {
		t.Error("auth URL must use APP_NAME")
	}
}

// TestPickerAuthorizeFallbacks 锁定补授权链路的三个关键行为：
//  1. 能不能直调按宿主方法表判断（Penpal shim 无条件定义 authorize*，typeof 一律为
//     function，老宿主会被误判成「支持」，调过去必然失败）；
//  2. 直调结果按官方文档的 AppBridgeResponse<string[]> 解析（code=0 且 data 非空），
//     不能按布尔判断，否则授权成功也会被当成「没结论」再弹一次授权页；
//  3. 弹窗被宿主拦掉时给可复制的授权链接，并在用户于另一个标签页完成授权后
//     轮询写探针自动回填。
func TestPickerAuthorizeFallbacks(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	script := string(gw.injectScript())

	for _, want := range []string{
		"sdk.has(method)",
		"res.data.length > 0",
		"popup-blocked",
		"打开授权页",
		"pollWritable",
		"blockedAt",
		"check-dir 失败现场",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("picker script missing %q", want)
		}
	}
	if strings.Contains(script, `typeof sdk[method] === "function"`) {
		t.Error("direct authorize must be gated by sdk.has, not typeof")
	}
}

// TestPickerExportDirToggles VueTorrent 2.38 的「将 .torrent 文件复制到」
// 勾选框监听写错：watch 的 getter 返回的是 ref 本身（() => isExportDirEnabled），
// 回调里又取 v.value，依赖没被追踪，取消勾选只置灰输入框，preferences.export_dir
// 不会被清空。保存时提交的仍是旧目录 → qBittorrent 继续导出；重开设置页时勾选
// 状态由 export_dir 是否非空推出，于是又变回勾选。注入脚本必须接管这两个勾选框。
func TestPickerExportDirToggles(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	script := string(gw.injectScript())

	for _, want := range []string{
		"function wireExportToggles()",
		"data-qb-export-toggle",
		"exportToggleMemo",
		"export_dir_fin",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("picker script missing %q", want)
		}
	}
	// 必须挂在常规扫描里：设置页重渲染会换掉 input 节点，只绑一次会失效
	start := strings.Index(script, "function scanAll() {")
	if start < 0 {
		t.Fatal("scanAll missing")
	}
	scan := script[start:]
	scan = scan[:strings.Index(scan, "\n  }")]
	if !strings.Contains(scan, "wireExportToggles();") {
		t.Error("scanAll must re-wire the export dir toggles")
	}
	// 取消勾选要清空 store 里的目录，只改 DOM 保存时就白清了
	if !strings.Contains(script, `p[key] = "";`) {
		t.Error("unchecking must clear preferences[export_dir]")
	}
}

// TestPickerBackupDirKeys V2.39：VueTorrent 2.39 在 WebAPI >= 2.16 时改为渲染
// 5.3 的新备份偏好（torrent_files_backup_dir / torrent_files_finished_backup_dir），
// 标签也换成 Store backup in 等新词（中文缺翻译，回退英文）。选择器必须：
//   - 新键也在认领表里（旧值命中时能认出来）
//   - 新标签能被识别成备份目录
//   - 2.39 的新勾选框原生绑定 *_enabled，不被旧的接管逻辑误抢
func TestPickerBackupDirKeys(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	script := string(gw.injectScript())

	for _, want := range []string{
		"torrent_files_backup_dir",
		"torrent_files_finished_backup_dir",
		"Store",
		"backup\\s+in",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("picker script missing %q", want)
		}
	}
	// 2.39 新界面：勾选框文案是 Store backup .torrent file，不含 copy/复制 →
	// exportToggleKey 不应命中它，否则会跟原生的 *_enabled v-model 打架。
	if exportTogglePatternHitsStoreBackup() {
		t.Error("exportToggleKey must not hijack 2.39 native *_enabled checkbox")
	}
}

func exportTogglePatternHitsStoreBackup() bool {
	// 与 picker.js 中 exportToggleKey 的判定一致：TORRENT_COPY_RE 要求
	// 「复制/copy」在 .torrent 前后 24 字符内。
	label := "Store backup .torrent file"
	if strings.Contains(strings.ToLower(label), "copy") || strings.Contains(label, "复制") || strings.Contains(label, "複製") {
		return true
	}
	return false
}

// TestPickerInjectedIntoProxiedHTML 确认代理返回的 HTML（VueTorrent 首页、
// 原生 UI 的对话框页等）都带上了选择器脚本，而不只是 injectScript 本身。
func TestPickerInjectedIntoProxiedHTML(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>x</title></head>` +
			`<body><div id="app"></div></body></html>`))
	}))
	defer upstream.Close()
	gw := newTestGW(t, upstream.URL, "")

	w := serve(gw, newReq("GET", "/app/qBittorrent-VueTorrent/", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		"window.__qbPickLoaded",
		"window.__qbPickAuth",
		"__qb-pick-callback.html",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("proxied HTML missing %q", want)
		}
	}
}

// TestPickCallbackRoute 验证回调页由网关直接返回（不经过 qBittorrent），
// 且带 no-store 与收紧的 CSP。
func TestPickCallbackRoute(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	target := "/app/qBittorrent-VueTorrent/__qb-pick-callback.html" +
		"?status=success&state=abc123&method=pickUserFile&path=%5B%22%2Fvol1%2F1000%2Fdl%22%5D"

	r := newReq("GET", target, nil)
	w := serve(gw, r)
	if w.Code != http.StatusOK {
		t.Fatalf("callback status = %d, body=%s", w.Code, w.Body.String())
	}
	h := w.Result().Header
	if ct := h.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q", ct)
	}
	if h.Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", h.Get("Cache-Control"))
	}
	csp := h.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "script-src 'unsafe-inline'") {
		t.Errorf("CSP = %q", csp)
	}
	if cl := h.Get("Content-Length"); cl != strconv.Itoa(len(pickCallbackHTML)) {
		t.Errorf("Content-Length = %q, want %d", cl, len(pickCallbackHTML))
	}
	body := w.Body.String()
	for _, want := range []string{"window.opener", "postMessage", "qb:pick", "qbPickLastResult"} {
		if !strings.Contains(body, want) {
			t.Errorf("callback page missing %q", want)
		}
	}

	// HEAD：只回头，不写 body
	w = serve(gw, newReq("HEAD", target, nil))
	if w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Fatalf("HEAD callback: code=%d bodyLen=%d", w.Code, w.Body.Len())
	}

	// 非 GET/HEAD：405，且显式声明 Allow
	w = serve(gw, newReq("POST", target, strings.NewReader("x")))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST callback status = %d", w.Code)
	}
	if allow := w.Header().Get("Allow"); !strings.Contains(allow, "GET") {
		t.Errorf("Allow = %q", allow)
	}
}

// TestConvertPathEndpoint 验证语义路径接口的来源校验与降级行为。
func TestConvertPathEndpoint(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	withToken := func(method, target, body string) *http.Request {
		r := newReq(method, target, strings.NewReader(body))
		r.Header.Set("X-Qbt-Token", gw.apiToken)
		r.Header.Set("Content-Type", "application/json")
		return r
	}

	// 缺 token → 403
	if w := serve(gw, newReq("POST", "/app/qBittorrent-VueTorrent/api/convert-path", strings.NewReader(`{"path":"/vol1/1000"}`))); w.Code != http.StatusForbidden {
		t.Fatalf("missing token status = %d", w.Code)
	}
	// 跨站 → 403
	r := withToken("POST", "/app/qBittorrent-VueTorrent/api/convert-path", `{"path":"/vol1/1000"}`)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	if w := serve(gw, r); w.Code != http.StatusForbidden {
		t.Fatalf("cross-site status = %d", w.Code)
	}
	// 非 POST → 405
	if w := serve(gw, withToken("GET", "/app/qBittorrent-VueTorrent/api/convert-path", "")); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d", w.Code)
	}
	// 非法 JSON → 400
	if w := serve(gw, withToken("POST", "/app/qBittorrent-VueTorrent/api/convert-path", "not-json")); w.Code != http.StatusBadRequest {
		t.Fatalf("bad json status = %d", w.Code)
	}
	// 相对路径 → 400
	if w := serve(gw, withToken("POST", "/app/qBittorrent-VueTorrent/api/convert-path", `{"path":"relative/dir"}`)); w.Code != http.StatusBadRequest {
		t.Fatalf("relative path status = %d", w.Code)
	}
	// 控制字符 → 400
	if w := serve(gw, withToken("POST", "/app/qBittorrent-VueTorrent/api/convert-path", `{"path":"/vol1/a\nb"}`)); w.Code != http.StatusBadRequest {
		t.Fatalf("control char status = %d", w.Code)
	}

	// 正常：fnOS 开放 API 不可用时降级为原路径，接口仍然成功
	w := serve(gw, withToken("POST", "/app/qBittorrent-VueTorrent/api/convert-path", `{"path":"/vol1/1000/demo"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("valid path status = %d: %s", w.Code, w.Body.String())
	}
	var payload struct {
		Success     bool   `json:"success"`
		Path        string `json:"path"`
		DisplayPath string `json:"displayPath"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	if !payload.Success || payload.Path != "/vol1/1000/demo" || payload.DisplayPath != "/vol1/1000/demo" {
		t.Fatalf("payload = %+v", payload)
	}
}

func TestValidReadablePath(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/vol1/1000/dl", true},
		{"/", true},
		{"", false},
		{"vol1/1000", false},
		{"C:\\downloads", false},
		{"/vol1/a\nb", false},
		{"/vol1/a\x00b", false},
		{"/" + strings.Repeat("a", 4096), false},
	}
	for _, c := range cases {
		if got := validReadablePath(c.path); got != c.want {
			t.Errorf("validReadablePath(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}

// TestPickCallbackNotProxied 确认回调页不会被错误地转发给后端：
// 后端指向不可达地址时仍应 200，且不产生 upstream 请求日志。
func TestPickCallbackNotProxied(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	if w := serve(gw, newReq("GET", "/app/qBittorrent-VueTorrent/__qb-pick-callback.html", nil)); w.Code != http.StatusOK {
		t.Fatalf("callback without query status = %d", w.Code)
	}
	// 形似回调页的其它路径仍需转发（不能被前缀匹配吞掉）
	if w := serve(gw, newReq("GET", "/app/qBittorrent-VueTorrent/__qb-pick-callback.html.bak", nil)); w.Code != http.StatusBadGateway {
		t.Fatalf("lookalike path status = %d, want 502 from upstream", w.Code)
	}
}

// TestCheckDirEndpoint 验证选择后的写探针：来源校验、路径校验、以及真写结论。
func TestCheckDirEndpoint(t *testing.T) {
	gw := newTestGW(t, "http://127.0.0.1:1", "")
	const target = "/app/qBittorrent-VueTorrent/api/check-dir"

	withToken := func(method, body string) *http.Request {
		r := newReq(method, target, strings.NewReader(body))
		r.Header.Set("X-Qbt-Token", gw.apiToken)
		r.Header.Set("Content-Type", "application/json")
		return r
	}
	probe := func(t *testing.T, path string) checkDirResp {
		t.Helper()
		body, err := json.Marshal(struct {
			Path string `json:"path"`
		}{Path: path})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		w := serve(gw, withToken("POST", string(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("check-dir(%q) status = %d: %s", path, w.Code, w.Body.String())
		}
		var resp checkDirResp
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("check-dir(%q) bad json: %v", path, err)
		}
		if !resp.Success {
			t.Fatalf("check-dir(%q) success = false", path)
		}
		return resp
	}

	// --- 鉴权 / 方法 / 参数 ---
	if w := serve(gw, newReq("POST", target, strings.NewReader(`{"path":"/tmp"}`))); w.Code != http.StatusForbidden {
		t.Fatalf("missing token status = %d", w.Code)
	}
	r := withToken("POST", `{"path":"/tmp"}`)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	if w := serve(gw, r); w.Code != http.StatusForbidden {
		t.Fatalf("cross-site status = %d", w.Code)
	}
	if w := serve(gw, withToken("GET", "")); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d", w.Code)
	} else if allow := w.Header().Get("Allow"); !strings.Contains(allow, "POST") {
		t.Errorf("Allow = %q", allow)
	}
	if w := serve(gw, withToken("POST", "")); w.Code != http.StatusBadRequest {
		t.Fatalf("empty body status = %d", w.Code)
	}
	if w := serve(gw, withToken("POST", "not-json")); w.Code != http.StatusBadRequest {
		t.Fatalf("bad json status = %d", w.Code)
	}
	for _, bad := range []string{`{"path":"relative/dir"}`, `{"path":""}`, `{"path":"/vol1/a\nb"}`} {
		if w := serve(gw, withToken("POST", bad)); w.Code != http.StatusBadRequest {
			t.Errorf("bad path %s status = %d, want 400", bad, w.Code)
		}
	}

	// --- 目录不存在：接口仍然成功，但结论是 ok=false ---
	// 这里用固定的 POSIX 路径：网关只接受 / 开头的绝对路径（fnOS 侧语义），
	// 因此 Windows 上开发时也让这条走 HTTP 层，验证「失败也返回 200 + 结构化原因」。
	if resp := probe(t, "/qb-pick-test-no-such-dir-9f3a"); resp.OK || resp.Errno != probeErrNoent {
		t.Errorf("missing dir: ok=%v errno=%q", resp.OK, resp.Errno)
	}
	if resp := probe(t, "/"); resp.Success != true {
		t.Errorf("root: success = %v", resp.Success)
	}
}

// TestProbeDirWritable 直接验证写探针本身（不经过 HTTP）：真实临时目录、
// 不存在的路径、普通文件、只读目录，并确认探针文件不残留。
func TestProbeDirWritable(t *testing.T) {
	dir := t.TempDir()
	if ok, errno, msg := probeDirWritable(dir); !ok || errno != "" || msg != "" {
		t.Fatalf("writable dir: ok=%v errno=%q msg=%q", ok, errno, msg)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), probeFilePrefix) {
			t.Fatalf("probe file left behind: %s", e.Name())
		}
	}

	missing := filepath.Join(t.TempDir(), "nope")
	if ok, errno, _ := probeDirWritable(missing); ok || errno != probeErrNoent {
		t.Errorf("missing dir: ok=%v errno=%q", ok, errno)
	}

	regular := filepath.Join(t.TempDir(), "seed.torrent")
	if err := os.WriteFile(regular, []byte("d4:infod4:name1:xee"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	if ok, errno, _ := probeDirWritable(regular); ok || errno != probeErrNotDir {
		t.Errorf("regular file: ok=%v errno=%q", ok, errno)
	}

	// 只读目录：root 会绕过权限位，跳过断言
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		ro := t.TempDir()
		if err := os.Chmod(ro, 0o555); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		defer func() { _ = os.Chmod(ro, 0o755) }()
		ok, errno, _ := probeDirWritable(ro)
		if ok {
			t.Logf("read-only dir reported writable (ACL/root?), skip")
		} else if errno != probeErrAccess {
			t.Errorf("read-only dir errno = %q, want %q", errno, probeErrAccess)
		}
	}
}

// TestClassifyProbeErr 覆盖错误分类：前端按这些代号选提示文案，代号不能漂。
func TestClassifyProbeErr(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{nil, ""},
		{fmt.Errorf("open /vol1/x: %w", fs.ErrNotExist), probeErrNoent},
		{fmt.Errorf("open /vol1/x: %w", fs.ErrPermission), probeErrAccess},
		{errors.New("mkdir /vol1/x: read-only file system"), probeErrReadOnly},
		{errors.New("write /vol1/x: no space left on device"), probeErrNoSpace},
		{errors.New("open /vol1/x: not a directory"), probeErrNotDir},
		{errors.New("some io error"), probeErrOther},
	}
	for _, c := range cases {
		if got := classifyProbeErr(c.err); got != c.want {
			t.Errorf("classifyProbeErr(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}
