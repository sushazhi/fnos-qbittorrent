package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

	w := serve(gw, newReq("GET", "/app/qbittorrent/", nil))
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
	target := "/app/qbittorrent/__qb-pick-callback.html" +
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
	if w := serve(gw, newReq("POST", "/app/qbittorrent/api/convert-path", strings.NewReader(`{"path":"/vol1/1000"}`))); w.Code != http.StatusForbidden {
		t.Fatalf("missing token status = %d", w.Code)
	}
	// 跨站 → 403
	r := withToken("POST", "/app/qbittorrent/api/convert-path", `{"path":"/vol1/1000"}`)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	if w := serve(gw, r); w.Code != http.StatusForbidden {
		t.Fatalf("cross-site status = %d", w.Code)
	}
	// 非 POST → 405
	if w := serve(gw, withToken("GET", "/app/qbittorrent/api/convert-path", "")); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d", w.Code)
	}
	// 非法 JSON → 400
	if w := serve(gw, withToken("POST", "/app/qbittorrent/api/convert-path", "not-json")); w.Code != http.StatusBadRequest {
		t.Fatalf("bad json status = %d", w.Code)
	}
	// 相对路径 → 400
	if w := serve(gw, withToken("POST", "/app/qbittorrent/api/convert-path", `{"path":"relative/dir"}`)); w.Code != http.StatusBadRequest {
		t.Fatalf("relative path status = %d", w.Code)
	}
	// 控制字符 → 400
	if w := serve(gw, withToken("POST", "/app/qbittorrent/api/convert-path", `{"path":"/vol1/a\nb"}`)); w.Code != http.StatusBadRequest {
		t.Fatalf("control char status = %d", w.Code)
	}

	// 正常：fnOS 开放 API 不可用时降级为原路径，接口仍然成功
	w := serve(gw, withToken("POST", "/app/qbittorrent/api/convert-path", `{"path":"/vol1/1000/demo"}`))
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
	if w := serve(gw, newReq("GET", "/app/qbittorrent/__qb-pick-callback.html", nil)); w.Code != http.StatusOK {
		t.Fatalf("callback without query status = %d", w.Code)
	}
	// 形似回调页的其它路径仍需转发（不能被前缀匹配吞掉）
	if w := serve(gw, newReq("GET", "/app/qbittorrent/__qb-pick-callback.html.bak", nil)); w.Code != http.StatusBadGateway {
		t.Fatalf("lookalike path status = %d, want 502 from upstream", w.Code)
	}
}
