package main

import (
	"bytes"
	"net/http"
	"strconv"
	"strings"
)

// ---------------------------------------------------------------------------
// fnOS 文件夹选择器（P0-P3）
// ---------------------------------------------------------------------------
// 选择器本身由 fnOS 宿主提供，网关只负责三件事：
//
//  1. 把 picker.js 注入到所有 WebUI 页面（iframe 与独立标签页都注入），
//     由它给目录/文件输入框挂按钮；
//  2. 独立标签页没有 Penpal 桥，授权流程必须走 /app-auth/pick-user-file，
//     授权完成后系统跳到 redirectUri —— 由网关直接返回回调页；
//  3. 回调页把结果 postMessage 回原页面，原页面按 state 匹配请求后回填空。
//
// 回调页不经过 qBittorrent：它必须能被独立导航访问，且不能受后端登录态影响。

// pickCallbackPath 是独立标签页授权完成后的回调页（已剥掉应用前缀）。
const pickCallbackPath = "/__qb-pick-callback.html"

// pickCallbackCSP 收紧到只允许本页自己的内联脚本与样式：
// 回调页不加载任何外部资源，也不把 query 渲染进 HTML，没必要放开其余来源。
const pickCallbackCSP = "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'"

var (
	// pickerTemplate 含 {{PREFIX}} 占位，渲染结果进程内恒定。
	pickerTemplate = mustAssetString("assets/picker.js.tmpl")
	// pickerScript 是渲染后的 <script> 片段，追加在 inject.js.tmpl 之后注入。
	// 去掉尾部换行，保证注入结果以 </script> 紧邻 </head>（页面体积与测试都更稳定）。
	pickerScript = bytes.TrimRight(
		[]byte(strings.ReplaceAll(pickerTemplate, "{{PREFIX}}", appPrefix)),
		"\r\n\t ",
	)
	// pickCallbackHTML 是授权回调页（静态内容，无占位）。
	pickCallbackHTML = []byte(mustAssetString("assets/pick-callback.html"))
)

// pathOnly 去掉 query，用于比较回调页路径（浏览器跳回来时一定带 query）。
func pathOnly(rawPath string) string {
	if i := strings.IndexByte(rawPath, '?'); i >= 0 {
		return rawPath[:i]
	}
	return rawPath
}

// servePickCallback 返回授权回调页。
//
// 只接受 GET/HEAD：回调页是浏览器导航，不需要其它方法；限制方法可以避免
// 被当作可写的同源端点。响应头固定 no-store，授权结果绝不能被缓存。
func (gw *Gateway) servePickCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", pickCallbackCSP)
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Length", strconv.Itoa(len(pickCallbackHTML)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(pickCallbackHTML)
}
