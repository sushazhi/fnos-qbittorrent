package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestProxyInjectsWebAPIKeyForQbtAPI 固定「网关替浏览器完成鉴权」的注入范围：
//   - /api/v2/* 必须带上网关自己的 Bearer Key；
//   - 静态资源与 /api/v2/auth/* 一律不带（qBittorrent 对带 Bearer 的非 API
//     请求直接 404，对 Bearer 会话封禁 auth/*）；
//   - 浏览器送来的 Authorization / X-API-Key 必须丢弃，不能覆盖也不能探到 Key。
func TestProxyInjectsWebAPIKeyForQbtAPI(t *testing.T) {
	type seenReq struct{ path, auth, apiKey string }
	var mu sync.Mutex
	var seen []seenReq

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, seenReq{r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-API-Key")})
		mu.Unlock()
		// 模拟开了「跳过身份验证」也关掉的 qBittorrent：不带正确 Key 就 403。
		// auth/* 走的是账号密码，与 Key 无关，所以不参与这条规则。
		if strings.HasPrefix(r.URL.Path, "/api/v2/") &&
			!strings.HasPrefix(r.URL.Path, "/api/v2/auth/") &&
			r.Header.Get("Authorization") != "Bearer qbt_testkey" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	if err := os.WriteFile(cfg, []byte("[WebUI]\nAPIKey=qbt_testkey\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, upstream.URL, cfg)

	// 1) 普通 API：注入网关的 Key，浏览器自带的凭据被丢掉。
	r := newReq("GET", appPrefix+"/api/v2/torrents/info", nil)
	r.Header.Set("Authorization", "Bearer attacker")
	r.Header.Set("X-API-Key", "attacker-key")
	if w := serve(gw, r); w.Code != http.StatusOK {
		t.Fatalf("API 请求应被网关代认证为 200，got %d: %s", w.Code, w.Body.String())
	}

	// 2) 静态资源：不注入（否则 qBittorrent 会 404 整个 WebUI）。
	r = newReq("GET", appPrefix+"/assets/app.js", nil)
	r.Header.Set("Authorization", "Bearer attacker")
	if w := serve(gw, r); w.Code != http.StatusOK {
		t.Fatalf("静态资源状态 = %d", w.Code)
	}

	// 3) auth/login：Key 可用时由网关接手，不转发（否则失败登录会被记账）。
	r = newReq("POST", appPrefix+"/api/v2/auth/login", strings.NewReader("username=admin&password=x"))
	if w := serve(gw, r); w.Code != http.StatusOK {
		t.Fatalf("auth/login 状态 = %d", w.Code)
	}

	mu.Lock()
	defer mu.Unlock()
	var apiReq, staticReq, authReq *seenReq
	for i := range seen {
		// 跳过探测请求本身
		if seen[i].path == keyAuthProbePath {
			continue
		}
		switch {
		case strings.HasSuffix(seen[i].path, "/torrents/info"):
			apiReq = &seen[i]
		case strings.HasSuffix(seen[i].path, "/assets/app.js"):
			staticReq = &seen[i]
		case strings.HasSuffix(seen[i].path, "/auth/login"):
			authReq = &seen[i]
		}
	}
	if apiReq == nil || staticReq == nil {
		t.Fatalf("上游没有收到全部请求: %+v", seen)
	}
	if authReq != nil {
		t.Errorf("auth/login 不该转发给 qBittorrent，got %+v", authReq)
	}
	if apiReq.auth != "Bearer qbt_testkey" {
		t.Errorf("API 请求的 Authorization = %q，应为网关自己的 Key", apiReq.auth)
	}
	if apiReq.apiKey != "" {
		t.Errorf("浏览器的 X-API-Key 不应透传，got %q", apiReq.apiKey)
	}
	if staticReq.auth != "" {
		t.Errorf("静态资源不该带 Authorization，got %q", staticReq.auth)
	}
}

// TestProxyFallsBackWhenKeyRejected 固定熔断行为：
// 配置里的 Key 不被 qBittorrent 接受（旧版本、格式不对、刚轮换）时，
// 探测失败后所有转发都退回「不注入」，不能让免登录从可用变不可用。
func TestProxyFallsBackWhenKeyRejected(t *testing.T) {
	var mu sync.Mutex
	var auths []string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
	}))
	defer upstream.Close()

	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	if err := os.WriteFile(cfg, []byte("[WebUI]\nAPIKey=qbt_badkey\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, upstream.URL, cfg)

	serve(gw, newReq("GET", appPrefix+"/api/v2/torrents/info", nil))
	serve(gw, newReq("GET", appPrefix+"/api/v2/app/version", nil))

	mu.Lock()
	defer mu.Unlock()
	// 第一次：一次探测（带 Key）+ 一次转发（不带）；第二次：直接不带。
	if len(auths) != 3 {
		t.Fatalf("上游请求数 = %d，期望 3（探测 1 + 转发 2）: %v", len(auths), auths)
	}
	if auths[0] != "Bearer qbt_badkey" {
		t.Errorf("探测应带 Key，got %q", auths[0])
	}
	for _, got := range auths[1:] {
		if got != "" {
			t.Errorf("Key 被拒后不应继续注入，got %q", got)
		}
	}
}

// TestBrowserAuthKeyScopes 覆盖路径判定本身（不依赖上游）。
func TestBrowserAuthKeyScopes(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	if err := os.WriteFile(cfg, []byte("[WebUI]\nAPIKey=qbt_scoped\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, "http://127.0.0.1:1", cfg)
	// 直接把探测结果写好，避免依赖上游。
	gw.keyAuth.mu.Lock()
	gw.keyAuth.verified = "qbt_scoped"
	gw.keyAuth.verifiedAt = time.Now()
	gw.keyAuth.mu.Unlock()

	cases := map[string]string{
		"/api/v2/torrents/info":  "qbt_scoped",
		"/api/v2/sync/maindata":  "qbt_scoped",
		"/api/v2/auth/login":     "",
		"/api/v2/auth/logout":    "",
		"/assets/app.js":         "",
		"/":                      "",
		"/api/set-save-path":     "",
		"/api/v2x/not-an-api":    "",
	}
	for path, want := range cases {
		if got := gw.browserAuthKey(path); got != want {
			t.Errorf("browserAuthKey(%q) = %q, want %q", path, got, want)
		}
	}
}

// TestAuthEndpointsOwnedByGateway 固定「免登录时登录页不会出现、也不会记失败」：
// VueTorrent 注销后弹的登录框（点右上角 ×关闭也会发一次 auth/login）由网关就地
// 应答，绝不能转到 qBittorrent —— 那边每失败一次就记一次，默认 5 次封 IP。
func TestAuthEndpointsOwnedByGateway(t *testing.T) {
	var mu sync.Mutex
	var seen []string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	if err := os.WriteFile(cfg, []byte("[WebUI]\nAPIKey=qbt_ownedkey12345678901234567\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, upstream.URL, cfg)
	gw.keyAuth.mu.Lock()
	gw.keyAuth.verified = "qbt_ownedkey12345678901234567"
	gw.keyAuth.verifiedAt = time.Now()
	gw.keyAuth.mu.Unlock()

	// 空表单（用户点了关闭/直接确认）也必须回 Ok.
	r := newReq("POST", appPrefix+"/api/v2/auth/login", strings.NewReader(""))
	w := serve(gw, r)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "Ok." {
		t.Fatalf("auth/login 应由网关应答 Ok.，got %d %q", w.Code, w.Body.String())
	}
	// 且不能顺手发一个假 SID：前端靠注入的 Bearer，不需要会话 cookie
	r = newReq("POST", appPrefix+"/api/v2/auth/login", strings.NewReader("username=qbt&password=whatever"))
	w = serve(gw, r)
	if w.Code != http.StatusOK {
		t.Fatalf("auth/login 状态 = %d", w.Code)
	}
	if c := w.Result().Cookies(); len(c) != 0 {
		t.Errorf("不应伪造会话 cookie，got %v", c)
	}

	// 真实 VueTorrent 把凭据放在 query 里（?username=..&password=..），
	// 拦截必须只按路径判定，否则带查询串就漏过去、又被记一次失败。
	r = newReq("POST", appPrefix+"/api/v2/auth/login?username=qbt&password=x", nil)
	w = serve(gw, r)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "Ok." {
		t.Fatalf("带 query 的 auth/login 也必须由网关应答 Ok.，got %d %q", w.Code, w.Body.String())
	}

	r = newReq("POST", appPrefix+"/api/v2/auth/logout", nil)
	if w := serve(gw, r); w.Code != http.StatusOK {
		t.Fatalf("auth/logout 状态 = %d", w.Code)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, s := range seen {
		if strings.Contains(s, "/auth/") {
			t.Fatalf("鉴权端点不应转发给 qBittorrent: %v", seen)
		}
	}
	if len(seen) == 0 {
		t.Log("上游只收到探测请求（无鉴权端点），符合预期")
	}
}

// TestAuthLoginForwardedWhenKeyUnusable 固定回落：Key 不可用时不能装作登录成功，
// 否则会把「其实是配置坏了」伪装成「已登录」。此时必须原样转发，让用户用密码进去。
func TestAuthLoginForwardedWhenKeyUnusable(t *testing.T) {
	forwarded := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == keyAuthProbePath {
			// 探针被拒：Key 在当前 qBittorrent 上不可用
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path == "/api/v2/auth/login" {
			forwarded = true
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "Fails.")
	}))
	defer upstream.Close()

	cfg := filepath.Join(t.TempDir(), "qBittorrent.conf")
	// 有 Key 但格式非法：qBittorrent 不认，探测必失败
	if err := os.WriteFile(cfg, []byte("[WebUI]\nAPIKey=deadbeef\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gw := newTestGW(t, upstream.URL, cfg)

	r := newReq("POST", appPrefix+"/api/v2/auth/login", strings.NewReader("username=qbt&password=x"))
	w := serve(gw, r)
	if !forwarded {
		t.Fatal("Key 不可用时 auth/login 必须转发给 qBittorrent")
	}
	if strings.TrimSpace(w.Body.String()) != "Fails." {
		t.Errorf("应原样返回上游结果，got %q", w.Body.String())
	}
}

// TestVerifyAPIKeyExitCodes 固定启动自检的三态判定：只有确证被拒（401/403）
// 才返回 2 让 cmd/main 降级配置，连不上必须返回 1，否则后端慢启动就会
// 把用户刚设好的「不跳过本机认证」默默改回 false。
func TestVerifyAPIKeyExitCodes(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer qbt_good":
			w.WriteHeader(http.StatusOK)
		case "Bearer qbt_bad":
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer upstream.Close()
	port := upstream.Listener.Addr().(*net.TCPAddr).Port

	if got := cmdVerifyAPIKey([]string{strconv.Itoa(port), "qbt_good"}); got != 0 {
		t.Errorf("可用 Key 的退出码 = %d，期望 0", got)
	}
	if got := cmdVerifyAPIKey([]string{strconv.Itoa(port), "qbt_bad"}); got != 2 {
		t.Errorf("被拒 Key 的退出码 = %d，期望 2", got)
	}
	// 空 Key：网关无从注入，同样按「被拒」处理
	if got := cmdVerifyAPIKey([]string{strconv.Itoa(port), ""}); got != 2 {
		t.Errorf("空 Key 的退出码 = %d，期望 2", got)
	}
	// 连不上：不能用「被拒」误导调用方去改配置
	if got := cmdVerifyAPIKey([]string{"1", "qbt_good"}); got != 1 {
		t.Errorf("连不上时的退出码 = %d，期望 1", got)
	}
	if got := cmdVerifyAPIKey([]string{"0", "qbt_good"}); got != 1 {
		t.Errorf("非法端口的退出码 = %d，期望 1", got)
	}
}