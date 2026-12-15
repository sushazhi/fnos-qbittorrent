package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// 测试脚手架
// ---------------------------------------------------------------------------

// resetState 把进程级配置恢复默认，避免用例之间互相污染。
func resetState(t *testing.T) {
	t.Helper()
	allowDangerous = false
	configPath = ""
	webuiPort = 8080
	qbtAPI = realQbtAPI
	apiKeyCache.mu.Lock()
	apiKeyCache.key = ""
	apiKeyCache.valid = false
	apiKeyCache.mu.Unlock()
	t.Cleanup(func() {
		allowDangerous = false
		configPath = ""
		webuiPort = 8080
		qbtAPI = realQbtAPI
	})
}

// stubQBT 用固定返回值替换 qbtAPI，并记录每次调用的 method/path/body。
type qbtCall struct {
	method string
	path   string
	body   string
}

func stubQBT(t *testing.T, reply func(method, path string) (int, any)) *[]qbtCall {
	t.Helper()
	calls := &[]qbtCall{}
	qbtAPI = func(method, path string, body []byte, _ map[string]string) (int, any) {
		*calls = append(*calls, qbtCall{method: method, path: path, body: string(body)})
		return reply(method, path)
	}
	return calls
}

func mustPost(t *testing.T, ts *httptest.Server, body string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, string(data)
}

func newTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	s := &Server{sem: make(chan struct{}, maxWorkers)}
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	return s, ts
}

// ---------------------------------------------------------------------------
// 高危开关
// ---------------------------------------------------------------------------

func TestDangerousGates(t *testing.T) {
	resetState(t)
	calls := stubQBT(t, func(string, string) (int, any) { return 200, "Ok." })

	if _, isErr := toolAddTorrent(map[string]any{"urls": []any{"magnet:?xt=urn:btih:abc"}, "savepath": "/tmp/x"}); !isErr {
		t.Fatal("带 savepath 的添加必须被拒")
	}
	if len(*calls) != 0 {
		t.Fatalf("被拒时不应调用 qBittorrent: %v", *calls)
	}

	if _, isErr := toolAddTorrent(map[string]any{"urls": []any{"magnet:?xt=urn:btih:abc"}}); isErr {
		t.Fatal("不带 savepath 应可用")
	}

	if text, isErr := toolAPIRequest(map[string]any{"path": "torrents/setLocation", "method": "POST", "params": map[string]any{"hashes": "aa", "location": "/tmp"}}); !isErr || !strings.Contains(text, "高危") {
		t.Fatalf("setLocation 需高危开关, got %q", text)
	}
	if text, isErr := toolAPIRequest(map[string]any{"path": "rss/setRule", "method": "POST", "params": map[string]any{"ruleName": "x"}}); !isErr || !strings.Contains(text, "高危") {
		t.Fatalf("rss/setRule 需高危开关, got %q", text)
	}
	if text, isErr := toolAPIRequest(map[string]any{"path": "torrents/reannounce", "method": "POST", "params": map[string]any{"hashes": "all"}}); !isErr || !strings.Contains(text, "全部任务") {
		t.Fatalf("hashes=all 需高危开关, got %q", text)
	}
	if _, isErr := toolAPIRequest(map[string]any{"path": "torrents/reannounce", "method": "POST", "params": map[string]any{"hashes": "aa"}}); isErr {
		t.Fatal("具体 hashes 应可用")
	}

	allowDangerous = true
	if _, isErr := toolAPIRequest(map[string]any{"path": "torrents/setLocation", "method": "POST", "params": map[string]any{"hashes": "aa", "location": "/tmp"}}); isErr {
		t.Fatal("开启开关后 setLocation 应放行")
	}
}

func TestBlockedEndpoints(t *testing.T) {
	resetState(t)
	allowDangerous = true // 即使开高危，鉴权/全局配置端点也必须禁止
	stubQBT(t, func(string, string) (int, any) { return 200, "Ok." })
	for _, ep := range []string{"auth/login", "app/rotateAPIKey", "app/setPreferences", "app/logout", "app/exit"} {
		text, isErr := toolAPIRequest(map[string]any{"path": ep, "method": "POST", "params": map[string]any{"x": "1"}})
		if !isErr || !strings.Contains(text, "禁止透传") {
			t.Errorf("%s 必须被禁止, got %q", ep, text)
		}
	}
}

// ---------------------------------------------------------------------------
// 工具实现
// ---------------------------------------------------------------------------

func TestToolAppInfo(t *testing.T) {
	resetState(t)
	stubQBT(t, func(_, path string) (int, any) {
		if strings.Contains(path, "webapiVersion") {
			return 200, "2.36.1"
		}
		return 200, "5.0.3"
	})
	text, isErr := toolAppInfo(nil)
	if isErr {
		t.Fatalf("app_info 失败: %s", text)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	if out["qbit_version"] != "5.0.3" || out["webui_version"] != "2.36.1" {
		t.Fatalf("app_info = %v", out)
	}

	// 后端不可达：0 状态要显示成 None
	resetState(t)
	stubQBT(t, func(string, string) (int, any) { return 0, nil })
	text, isErr = toolAppInfo(nil)
	if !isErr || !strings.Contains(text, "HTTP None") {
		t.Fatalf("不可达时文案 = %q", text)
	}
}

func TestToolGlobalStatus(t *testing.T) {
	resetState(t)
	stubQBT(t, func(string, string) (int, any) {
		return 200, map[string]any{"dl_info_speed": 1024, "connection_status": "connected"}
	})
	text, isErr := toolGlobalStatus(nil)
	if isErr {
		t.Fatalf("global_status 失败: %s", text)
	}
	if !strings.Contains(text, `"dl_info_speed":1024`) {
		t.Fatalf("global_status = %s", text)
	}

	resetState(t)
	stubQBT(t, func(string, string) (int, any) { return 500, "boom" })
	if text, isErr := toolGlobalStatus(nil); !isErr || !strings.Contains(text, "获取全局状态失败") {
		t.Fatalf("失败分支 = %q", text)
	}
}

func TestToolListTorrents(t *testing.T) {
	resetState(t)
	var gotPath string
	stubQBT(t, func(_, path string) (int, any) {
		gotPath = path
		return 200, []any{
			map[string]any{"hash": "aa", "name": "A", "progress": 0.5, "tags": []any{"x"}},
			map[string]any{"hash": "bb", "name": "B", "progress": 1},
			map[string]any{"hash": "cc", "name": "C"},
		}
	})
	text, isErr := toolListTorrents(map[string]any{"filter": "downloading", "limit": float64(2)})
	if isErr {
		t.Fatalf("list 失败: %s", text)
	}
	if !strings.Contains(gotPath, "filter=downloading") || !strings.Contains(gotPath, "limit=2") {
		t.Fatalf("查询串 = %q", gotPath)
	}
	var out struct {
		Total    int              `json:"total"`
		Returned int              `json:"returned"`
		Torrents []map[string]any `json:"torrents"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	if out.Total != 3 || out.Returned != 2 {
		t.Fatalf("total/returned = %d/%d", out.Total, out.Returned)
	}
	if out.Torrents[0]["progress"] != 50.0 {
		t.Fatalf("progress = %v, want 50", out.Torrents[0]["progress"])
	}
}

func TestToolTorrentDetail(t *testing.T) {
	resetState(t)
	stubQBT(t, func(_, path string) (int, any) {
		if strings.Contains(path, "/files") {
			return 200, []any{map[string]any{"name": "f.bin", "size": 100, "progress": 0.25}}
		}
		return 200, map[string]any{"save_path": "/downloads", "total_size": 100, "comment": "c"}
	})
	text, isErr := toolTorrentDetail(map[string]any{"hash": " aa "})
	if isErr {
		t.Fatalf("detail 失败: %s", text)
	}
	if !strings.Contains(text, `"hash": "aa"`) || !strings.Contains(text, `"save_path": "/downloads"`) {
		t.Fatalf("detail = %s", text)
	}
	if text, isErr := toolTorrentDetail(map[string]any{}); !isErr || !strings.Contains(text, "缺少参数 hash") {
		t.Fatalf("缺少 hash = %q", text)
	}
}

func TestToolAddTorrentForm(t *testing.T) {
	resetState(t)
	allowDangerous = true
	calls := stubQBT(t, func(string, string) (int, any) { return 200, "Ok." })
	text, isErr := toolAddTorrent(map[string]any{
		"urls":     []any{"magnet:?a", " http://x/y.torrent "},
		"savepath": "/vol1/dl",
		"category": "cat",
		"stopped":  true,
	})
	if isErr {
		t.Fatalf("add 失败: %s", text)
	}
	if len(*calls) != 1 {
		t.Fatalf("calls = %v", *calls)
	}
	body := (*calls)[0].body
	for _, want := range []string{"urls=magnet%3A%3Fa%0Ahttp%3A%2F%2Fx%2Fy.torrent", "savepath=%2Fvol1%2Fdl", "category=cat", "stopped=true"} {
		if !strings.Contains(body, want) {
			t.Errorf("表单缺少 %q: %s", want, body)
		}
	}
	if !strings.Contains(text, "已提交 2 个下载任务") {
		t.Fatalf("text = %s", text)
	}

	// 相对 savepath 必须拒绝
	if text, isErr := toolAddTorrent(map[string]any{"urls": "magnet:?x", "savepath": "rel/path"}); !isErr || !strings.Contains(text, "绝对路径") {
		t.Fatalf("相对路径 = %q", text)
	}
}

func TestTorrentsActions(t *testing.T) {
	resetState(t)
	var paths []string
	stubQBT(t, func(_, path string) (int, any) {
		paths = append(paths, path)
		// 5.x 的 start 不存在，模拟失败回退到 resume
		if strings.HasSuffix(path, "/start") {
			return 404, "not found"
		}
		return 200, "Ok."
	})
	if text, isErr := toolStartTorrents(map[string]any{"hashes": []any{"aa", "bb"}}); isErr {
		t.Fatalf("start 失败: %s", text)
	}
	if len(paths) != 2 || !strings.HasSuffix(paths[0], "/start") || !strings.HasSuffix(paths[1], "/resume") {
		t.Fatalf("回退顺序 = %v", paths)
	}

	resetState(t)
	paths = nil
	stubQBT(t, func(_, path string) (int, any) { paths = append(paths, path); return 200, "Ok." })
	// 缺省 hashes 等价于 "all"（与 Python 的 str(hashes or "all") 一致）
	if _, isErr := toolStopTorrents(map[string]any{}); isErr {
		t.Fatalf("缺省 hashes 应等价 all")
	}
	// 空数组才算缺参数
	if text, isErr := toolStopTorrents(map[string]any{"hashes": []any{}}); !isErr || !strings.Contains(text, "缺少参数 hashes") {
		t.Fatalf("空 hashes = %q", text)
	}
}

func TestToolDeleteTorrents(t *testing.T) {
	resetState(t)
	calls := stubQBT(t, func(string, string) (int, any) { return 200, "Ok." })
	text, isErr := toolDeleteTorrents(map[string]any{"hashes": []any{"aa", "bb"}, "delete_files": true})
	if isErr {
		t.Fatalf("delete 失败: %s", text)
	}
	if !strings.Contains((*calls)[0].body, "deleteFiles=true") || !strings.Contains((*calls)[0].body, "hashes=aa%7Cbb") {
		t.Fatalf("body = %s", (*calls)[0].body)
	}
	if !strings.Contains(text, "已删除 2 个任务") {
		t.Fatalf("text = %s", text)
	}
}

func TestToolAPIRequestSemantics(t *testing.T) {
	resetState(t)
	var paths []string
	stubQBT(t, func(_, path string) (int, any) {
		paths = append(paths, path)
		return 200, map[string]any{"ok": true}
	})

	// 路径规整：省略 /api/v2 前缀
	if text, isErr := toolAPIRequest(map[string]any{"path": "torrents/info", "params": map[string]any{"limit": 1}}); isErr {
		t.Fatalf("GET 失败: %s", text)
	}
	if paths[0] != "/api/v2/torrents/info?limit=1" {
		t.Fatalf("path = %q", paths[0])
	}
	// 带 /api/v2 前缀也接受
	if _, isErr := toolAPIRequest(map[string]any{"path": "/api/v2/app/version"}); isErr {
		t.Fatal("带前缀应接受")
	}
	if paths[1] != "/api/v2/app/version" {
		t.Fatalf("path = %q", paths[1])
	}
	// 其他 /api/ 前缀拒绝
	if text, isErr := toolAPIRequest(map[string]any{"path": "/api/v1/x"}); !isErr || !strings.Contains(text, "path 无效") {
		t.Fatalf("非法前缀 = %q", text)
	}
	// 非 GET/POST 拒绝
	if text, isErr := toolAPIRequest(map[string]any{"path": "torrents/info", "method": "DELETE"}); !isErr || !strings.Contains(text, "仅支持 GET / POST") {
		t.Fatalf("方法 = %q", text)
	}
	// 404 文案
	resetState(t)
	stubQBT(t, func(string, string) (int, any) { return 404, nil })
	if text, isErr := toolAPIRequest(map[string]any{"path": "nope/nope"}); !isErr || !strings.Contains(text, "端点不存在") {
		t.Fatalf("404 = %q", text)
	}
	// 纯文本响应包成 message
	resetState(t)
	stubQBT(t, func(string, string) (int, any) { return 200, "Ok." })
	text, isErr := toolAPIRequest(map[string]any{"path": "torrents/reannounce", "method": "POST", "params": map[string]any{"hashes": "aa"}})
	if isErr || !strings.Contains(text, `"message": "Ok."`) {
		t.Fatalf("文本响应 = %q", text)
	}
	// 连接失败
	resetState(t)
	stubQBT(t, func(string, string) (int, any) { return 0, nil })
	if text, isErr := toolAPIRequest(map[string]any{"path": "torrents/info"}); !isErr || !strings.Contains(text, "无法连接") {
		t.Fatalf("连接失败 = %q", text)
	}
}

// ---------------------------------------------------------------------------
// JSON-RPC 分发
// ---------------------------------------------------------------------------

func TestDispatchProtocol(t *testing.T) {
	resetState(t)
	_, ts := newTestServer(t)

	// initialize：回显客户端协议版本
	resp, body := mustPost(t, ts, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("initialize status = %d", resp.StatusCode)
	}
	var initResp map[string]any
	if err := json.Unmarshal([]byte(body), &initResp); err != nil {
		t.Fatal(err)
	}
	result := initResp["result"].(map[string]any)
	if result["protocolVersion"] != "2025-06-18" {
		t.Fatalf("protocolVersion = %v", result["protocolVersion"])
	}
	if initResp["id"] != float64(1) {
		t.Fatalf("id 未回显: %v", initResp["id"])
	}

	// 不支持的协议版本回落到 2025-03-26
	_, body = mustPost(t, ts, `{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`, nil)
	if !strings.Contains(body, `"protocolVersion":"2025-03-26"`) {
		t.Fatalf("协议回落 = %s", body)
	}

	// 通知：202 空 body
	resp, body = mustPost(t, ts, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil)
	if resp.StatusCode != 202 || body != "" {
		t.Fatalf("notification = %d %q", resp.StatusCode, body)
	}

	// ping
	resp, body = mustPost(t, ts, `{"jsonrpc":"2.0","id":"p","method":"ping"}`, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, `"result":{}`) {
		t.Fatalf("ping = %d %s", resp.StatusCode, body)
	}

	// 未知方法
	resp, body = mustPost(t, ts, `{"jsonrpc":"2.0","id":3,"method":"nope"}`, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, "-32601") {
		t.Fatalf("unknown method = %d %s", resp.StatusCode, body)
	}

	// 未知工具
	resp, body = mustPost(t, ts, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"nope","arguments":{}}}`, nil)
	if !strings.Contains(body, "-32602") || !strings.Contains(body, "未知工具") {
		t.Fatalf("unknown tool = %s", body)
	}

	// 缺少 jsonrpc 字段
	resp, body = mustPost(t, ts, `{"id":5,"method":"ping"}`, nil)
	if resp.StatusCode != 400 || !strings.Contains(body, "-32600") {
		t.Fatalf("invalid request = %d %s", resp.StatusCode, body)
	}

	// 非法 JSON
	resp, body = mustPost(t, ts, `{not json`, nil)
	if resp.StatusCode != 400 || !strings.Contains(body, "-32700") {
		t.Fatalf("parse error = %d %s", resp.StatusCode, body)
	}
}

func TestToolsList(t *testing.T) {
	resetState(t)
	_, ts := newTestServer(t)

	_, body := mustPost(t, ts, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, nil)
	var resp struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				Description string         `json:"description"`
				InputSchema map[string]any `json:"inputSchema"`
				Annotations struct {
					ReadOnlyHint bool `json:"readOnlyHint"`
				} `json:"annotations"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Result.Tools) != 9 {
		t.Fatalf("工具数量 = %d, want 9", len(resp.Result.Tools))
	}
	byName := map[string]int{}
	for i, tool := range resp.Result.Tools {
		byName[tool.Name] = i
		if tool.InputSchema["type"] != "object" {
			t.Errorf("%s inputSchema 非法: %v", tool.Name, tool.InputSchema)
		}
	}
	// 高危工具被禁用时描述带标注，且 readOnlyHint=false
	del := resp.Result.Tools[byName["qb_delete_torrents"]]
	if !strings.Contains(del.Description, "已被管理员禁用") || del.Annotations.ReadOnlyHint {
		t.Fatalf("delete_torrents 标注 = %+v", del)
	}
	info := resp.Result.Tools[byName["qb_app_info"]]
	if info.Annotations.ReadOnlyHint != true || strings.Contains(info.Description, "禁用") {
		t.Fatalf("app_info 标注 = %+v", info)
	}

	// 开启高危后描述不再标注
	allowDangerous = true
	_, body = mustPost(t, ts, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, nil)
	if strings.Contains(body, "已被管理员禁用") {
		t.Fatal("开启高危后不应再标注禁用")
	}
}

func TestToolsCallDangerousTool(t *testing.T) {
	resetState(t)
	_, ts := newTestServer(t)
	_, body := mustPost(t, ts, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"qb_delete_torrents","arguments":{"hashes":["aa"]}}}`, nil)
	if !strings.Contains(body, `"isError":true`) || !strings.Contains(body, "已被管理员禁用") {
		t.Fatalf("高危工具调用 = %s", body)
	}
}

func TestBatchMessages(t *testing.T) {
	resetState(t)
	_, ts := newTestServer(t)

	// 一条通知 + 一条 ping：只回 ping
	_, body := mustPost(t, ts, `[{"jsonrpc":"2.0","method":"notifications/initialized"},{"jsonrpc":"2.0","id":7,"method":"ping"}]`, nil)
	var arr []map[string]any
	if err := json.Unmarshal([]byte(body), &arr); err != nil {
		t.Fatalf("批量响应不是数组: %s", body)
	}
	if len(arr) != 1 || arr[0]["id"] != float64(7) {
		t.Fatalf("批量 = %v", arr)
	}

	// 全是通知：202 空 body
	resp, body := mustPost(t, ts, `[{"jsonrpc":"2.0","method":"notifications/initialized"}]`, nil)
	if resp.StatusCode != 202 || body != "" {
		t.Fatalf("全通知 = %d %q", resp.StatusCode, body)
	}
}

// ---------------------------------------------------------------------------
// HTTP 层
// ---------------------------------------------------------------------------

func TestHTTPRoutes(t *testing.T) {
	resetState(t)
	_, ts := newTestServer(t)

	resp, err := ts.Client().Get(ts.URL + "/mcp")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed || !strings.Contains(string(body), "-32000") {
		t.Fatalf("GET /mcp = %d %s", resp.StatusCode, body)
	}

	resp, err = ts.Client().Get(ts.URL + "/other")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(body), "not found") {
		t.Fatalf("GET /other = %d %s", resp.StatusCode, body)
	}

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/other", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	resp3, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /other = %d", resp3.StatusCode)
	}

	// OPTIONS 预检
	req, _ = http.NewRequest(http.MethodOptions, ts.URL+"/mcp", nil)
	resp4, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp4.Body.Close()
	if resp4.StatusCode != http.StatusNoContent {
		t.Fatalf("OPTIONS = %d", resp4.StatusCode)
	}
	if resp4.Header.Get("Access-Control-Allow-Methods") == "" {
		t.Fatal("缺少 CORS 预检头")
	}
}

// TestHTTPClientInterop：常见 AI 客户端（Codex / OpenClaw / QwenPaw / Hermes 等）
// 对接时最容易踩的三处 HTTP 细节——地址尾斜杠、DELETE 会话终止、分块传输请求体。
func TestHTTPClientInterop(t *testing.T) {
	resetState(t)
	_, ts := newTestServer(t)

	// 1) 有人把地址填成 .../mcp/，不能因此全 404
	resp, err := ts.Client().Post(ts.URL+"/mcp/", "application/json",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"result"`) {
		t.Fatalf("POST /mcp/ = %d %s", resp.StatusCode, body)
	}

	// 2) DELETE 表示结束会话；本服务不签发 Mcp-Session-Id，按规范回 405 而非 501
	req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/mcp", nil)
	resp, err = ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE /mcp = %d", resp.StatusCode)
	}

	// 3) 分块传输（无 Content-Length）的请求体必须能解析
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/mcp",
		io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}
	resp, err = ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"result"`) {
		t.Fatalf("chunked POST = %d %s", resp.StatusCode, body)
	}
}

func TestBodyLimits(t *testing.T) {
	resetState(t)
	s, ts := newTestServer(t)

	// 空 body
	resp, body := mustPost(t, ts, ``, nil)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "-32700") {
		t.Fatalf("空 body = %d %s", resp.StatusCode, body)
	}

	// 超限：直接构造带超大 Content-Length 的请求
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.ContentLength = maxBodyBytes + 1
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "请求体过大") {
		t.Fatalf("超限 = %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Connection") != "close" {
		t.Fatal("超限必须断开连接")
	}

	_ = ts
}

func TestAuth(t *testing.T) {
	resetState(t)
	dir := t.TempDir()
	conf := filepath.Join(dir, "qBittorrent.conf")
	if err := os.WriteFile(conf, []byte("[WebUI]\nAPIKey=secret-key\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	configPath = conf
	_, ts := newTestServer(t)

	// 无凭据
	resp, body := mustPost(t, ts, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, nil)
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "未授权") {
		t.Fatalf("无凭据 = %d %s", resp.StatusCode, body)
	}
	// 错误凭据
	resp, _ = mustPost(t, ts, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, map[string]string{"X-Api-Key": "wrong"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("错误凭据 = %d", resp.StatusCode)
	}
	// X-Api-Key
	resp, _ = mustPost(t, ts, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, map[string]string{"X-Api-Key": "secret-key"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("X-Api-Key = %d", resp.StatusCode)
	}
	// Bearer
	resp, _ = mustPost(t, ts, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, map[string]string{"Authorization": "Bearer secret-key"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Bearer = %d", resp.StatusCode)
	}
	// 配置了 Key 时，本机回环也必须带凭据（与 Python 版一致）
	s := &Server{sem: make(chan struct{}, maxWorkers)}
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.RemoteAddr = "127.0.0.1:5555"
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("配置 Key 后本机免密 = %d", rec.Code)
	}

	// 未配置 Key：本机放行，非回环拒绝
	resetState(t)
	configPath = ""
	s2 := &Server{sem: make(chan struct{}, maxWorkers)}
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.RemoteAddr = "127.0.0.1:5555"
	rec = httptest.NewRecorder()
	s2.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("未配置 Key 时应放行本机: %d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.RemoteAddr = "192.0.2.10:5555"
	rec = httptest.NewRecorder()
	s2.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("未配置 Key 时非回环应拒绝: %d", rec.Code)
	}
}

func TestAPIKeyCacheAndRotation(t *testing.T) {
	resetState(t)
	dir := t.TempDir()
	conf := filepath.Join(dir, "qBittorrent.conf")
	if err := os.WriteFile(conf, []byte("[WebUI]\nAPIKey=first\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	configPath = conf
	if got := apiKey(); got != "first" {
		t.Fatalf("apiKey = %q", got)
	}
	// 轮换：改内容并推进 mtime，缓存必须失效
	if err := os.WriteFile(conf, []byte("[WebUI]\nAPIKey=second\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Second)
	if err := os.Chtimes(conf, future, future); err != nil {
		t.Fatal(err)
	}
	if got := apiKey(); got != "second" {
		t.Fatalf("轮换后 apiKey = %q", got)
	}
}

func TestRealQbtAPICarriesAPIKey(t *testing.T) {
	resetState(t)
	auth := make(chan string, 4)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth <- r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`"v5.3.1"`))
	}))
	defer up.Close()
	u, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	webuiPort = port

	// 有 Key：必须带上 Bearer，用户关掉「本地免认证」后 MCP 才不至于全 403
	conf := filepath.Join(t.TempDir(), "qBittorrent.conf")
	if err := os.WriteFile(conf, []byte("[WebUI]\nAPIKey=secret-key\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	configPath = conf
	if status, _ := realQbtAPI(http.MethodGet, "/api/v2/app/version", nil, nil); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if got := <-auth; got != "Bearer secret-key" {
		t.Fatalf("出站 Authorization = %q, want Bearer secret-key", got)
	}

	// 调用方自己指定了 Authorization：不覆盖
	realQbtAPI(http.MethodGet, "/api/v2/app/version", nil, map[string]string{"Authorization": "Bearer other"})
	if got := <-auth; got != "Bearer other" {
		t.Fatalf("显式 Authorization 被覆盖: %q", got)
	}

	// 没有 Key：保持裸请求，别给老版本塞它不认识的凭据
	resetState(t)
	webuiPort = port
	configPath = ""
	realQbtAPI(http.MethodGet, "/api/v2/app/version", nil, nil)
	if got := <-auth; got != "" {
		t.Fatalf("无 Key 时不该带 Authorization, got %q", got)
	}

	// Key 与 qBittorrent 实际不符（配置被手改）：401 之后退回裸请求，
	// 本地免认证开着就还能干活，不能从「能用」变成「不能用」。
	reject := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`"v5.3.1"`))
	}))
	defer reject.Close()
	ru, err := url.Parse(reject.URL)
	if err != nil {
		t.Fatal(err)
	}
	rejectPort, err := strconv.Atoi(ru.Port())
	if err != nil {
		t.Fatal(err)
	}
	webuiPort = rejectPort
	configPath = conf
	apiKeyCache.mu.Lock()
	apiKeyCache.valid = false
	apiKeyCache.mu.Unlock()
	if status, _ := realQbtAPI(http.MethodGet, "/api/v2/app/version", nil, nil); status != http.StatusOK {
		t.Fatalf("Key 不匹配时应退回裸请求，status = %d", status)
	}
}

func TestConcurrencyCap(t *testing.T) {
	resetState(t)
	s := &Server{sem: make(chan struct{}, 1)}
	s.sem <- struct{}{} // 占满唯一的并发额度
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("并发上限 = %d", rec.Code)
	}
	if rec.Header().Get("Connection") != "close" {
		t.Fatal("503 必须带 Connection: close")
	}
}
