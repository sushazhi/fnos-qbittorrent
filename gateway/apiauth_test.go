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
		if r.URL.Path == "/api/v2/auth/login" {
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "native-sid-123", Path: "/", HttpOnly: true})
			_, _ = io.WriteString(w, "Ok.")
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

	// 3) auth/login：带非空账号密码时必须转发给 qBittorrent 完成真实登录，
	//    并透传 SID Cookie；否则原生 WebUI 刷新根页面时仍停在登录页。
	r = newReq("POST", appPrefix+"/api/v2/auth/login", strings.NewReader("username=admin&password=x"))
	w := serve(gw, r)
	if w.Code != http.StatusOK {
		t.Fatalf("auth/login 状态 = %d", w.Code)
	}
	if c := w.Result().Cookies(); len(c) == 0 || c[0].Name != "SID" || c[0].Value != "native-sid-123" {
		t.Fatalf("原生登录应透传上游 SID Cookie，got %v", c)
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
	if authReq == nil {
		t.Errorf("携带账号密码的 auth/login 必须转发给 qBittorrent，got %+v", seen)
	} else if authReq.auth != "" {
		t.Errorf("auth/login 是账号密码认证，不应注入 Bearer Key，got %q", authReq.auth)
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
		"/api/v2/torrents/info": "qbt_scoped",
		"/api/v2/sync/maindata": "qbt_scoped",
		"/api/v2/auth/login":    "",
		"/api/v2/auth/logout":   "",
		"/assets/app.js":        "",
		"/":                     "",
		"/api/set-save-path":    "",
		"/api/v2x/not-an-api":   "",
	}
	for path, want := range cases {
		if got := gw.browserAuthKey(path); got != want {
			t.Errorf("browserAuthKey(%q) = %q, want %q", path, got, want)
		}
	}
}

// TestAuthEndpointsOwnedByGateway 固定「免登录时空凭据不记账、注销不被踢回登录页，
// 但真实账号密码登录必须拿到 SID」：
//   - VueTorrent 注销后弹的登录框，点右上角 ×关闭会发一次空凭据 auth/login；
//     空凭据绝不能转发给 qBittorrent，否则失败一次记一次（默认 5 次封 IP）。
//   - 原生 WebUI 的登录页必须转发给 qBittorrent 校验并透传 SID Cookie，否则刷新
//     根页面时 qBittorrent 仍认为没有会话，会一直停在登录页。
func TestAuthEndpointsOwnedByGateway(t *testing.T) {
	var mu sync.Mutex
	var loginBodies []string
	logoutForwarded := false

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			loginBodies = append(loginBodies, string(b))
			mu.Unlock()
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "real-sid", Path: "/", HttpOnly: true})
			w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
			_, _ = io.WriteString(w, "Ok.")
		case "/api/v2/auth/logout":
			mu.Lock()
			logoutForwarded = true
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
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

	// 1) 空表单（VueTorrent 关闭登录框/直接确认）由网关就地应答，不转发、不发假 SID。
	r := newReq("POST", appPrefix+"/api/v2/auth/login", strings.NewReader(""))
	w := serve(gw, r)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "Ok." {
		t.Fatalf("空凭据 auth/login 应由网关应答 Ok.，got %d %q", w.Code, w.Body.String())
	}
	if c := w.Result().Cookies(); len(c) != 0 {
		t.Errorf("本地免登录应答不应伪造 SID，got %v", c)
	}
	// 显式空 username/password 同样属于空凭据（原生登录页未填直接确认）。
	r = newReq("POST", appPrefix+"/api/v2/auth/login", strings.NewReader("username=&password="))
	if w = serve(gw, r); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "Ok." {
		t.Fatalf("空字段 auth/login 应由网关应答 Ok.，got %d %q", w.Code, w.Body.String())
	}

	// 2) 带非空账号密码（body）：必须转发 qBittorrent 并透传 SID Cookie。
	body := "username=qbt&password=correct-horse"
	r = newReq("POST", appPrefix+"/api/v2/auth/login", strings.NewReader(body))
	w = serve(gw, r)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "Ok." {
		t.Fatalf("带凭据 auth/login 状态/内容 = %d %q", w.Code, w.Body.String())
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != "SID" || cookies[0].Value != "real-sid" {
		t.Fatalf("带凭据登录应透传 SID Cookie，got %v", cookies)
	}

	// 3) 旧版 VueTorrent 把凭据放在 query：同样属于真实登录，必须转发并透传 SID。
	r = newReq("POST", appPrefix+"/api/v2/auth/login?username=qbt&password=x", nil)
	w = serve(gw, r)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "Ok." {
		t.Fatalf("带 query 凭据 auth/login 状态/内容 = %d %q", w.Code, w.Body.String())
	}
	if c := w.Result().Cookies(); len(c) != 1 || c[0].Name != "SID" {
		t.Fatalf("带 query 凭据登录应透传 SID Cookie，got %v", c)
	}

	// 4) 注销仍由网关吞掉：VueTorrent 依赖这一点才不会被踢回登录页。
	r = newReq("POST", appPrefix+"/api/v2/auth/logout", nil)
	if w = serve(gw, r); w.Code != http.StatusOK {
		t.Fatalf("auth/logout 状态 = %d", w.Code)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(loginBodies) != 2 {
		t.Fatalf("应只转发 2 次带凭据登录，let alone 空凭据，got %d: %q", len(loginBodies), loginBodies)
	}
	if loginBodies[0] != body {
		t.Errorf("转发给 qBittorrent 的登录表单 body 被改写: got %q want %q", loginBodies[0], body)
	}
	if logoutForwarded {
		t.Error("auth/logout 不应转发给 qBittorrent")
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
