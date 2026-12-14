package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// apiPrefix 是 qBittorrent WebUI API 的固定前缀。
const apiPrefix = "/api/v2/"

// qbtAPI 调用 qBittorrent WebUI API（本地免密：LocalHostAuth=false）。
//
// 返回 (status, parsed)：status 为 0 表示连接失败（对应 Python 的 None）；
// parsed 是 JSON 解码结果，非 JSON 响应退化为字符串。
// 抽成变量是为了测试里能注入假后端。
var qbtAPI = realQbtAPI

func realQbtAPI(method, path string, body []byte, headers map[string]string) (int, any) {
	u := "http://127.0.0.1:" + strconv.Itoa(webuiPort) + path
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, u, reader)
	if err != nil {
		return 0, nil
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil
	}
	var parsed any
	if err := json.Unmarshal(data, &parsed); err != nil {
		return resp.StatusCode, string(data)
	}
	return resp.StatusCode, parsed
}

// ---------------------------------------------------------------------------
// 工具表
// ---------------------------------------------------------------------------

// toolDef 是一个 MCP 工具的定义。inputSchema 直接存原始 JSON 文本，
// 保证下发给客户端的 schema 与文档逐字一致（不用 Go 结构体二次序列化）。
type toolDef struct {
	name        string
	description string
	dangerous   bool
	inputSchema json.RawMessage
	impl        func(map[string]any) (string, bool)
}

var toolDefs = []toolDef{
	{
		name:        "qb_app_info",
		description: "获取 qBittorrent 版本信息与 MCP 服务信息",
		inputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		impl:        toolAppInfo,
	},
	{
		name:        "qb_global_status",
		description: "获取全局传输状态（当前下载/上传速度、总量、连接状态等）",
		inputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		impl:        toolGlobalStatus,
	},
	{
		name:        "qb_list_torrents",
		description: "列出下载任务。filter 可选 all/downloading/seeding/completed/stopped 等",
		inputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"filter": {"type": "string", "description": "状态过滤，如 downloading/completed"},
				"category": {"type": "string", "description": "按分类过滤"},
				"tag": {"type": "string", "description": "按标签过滤"},
				"sort": {"type": "string", "description": "排序字段，如 dlspeed/name"},
				"limit": {"type": "integer", "description": "返回条数上限，默认 50"}
			}
		}`),
		impl: toolListTorrents,
	},
	{
		name:        "qb_torrent_detail",
		description: "获取单个任务的详情（属性 + 文件列表）",
		inputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {"hash": {"type": "string", "description": "任务 hash（来自列表的 hash 字段）"}},
			"required": ["hash"]
		}`),
		impl: toolTorrentDetail,
	},
	{
		name:        "qb_add_torrent",
		description: "添加下载任务（磁力链接或 .torrent 的 HTTP(S) 地址）",
		inputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"urls": {
					"type": "array",
					"items": {"type": "string"},
					"description": "磁力链接 / torrent 地址数组"
				},
				"savepath": {"type": "string", "description": "可选：保存目录（绝对路径）"},
				"category": {"type": "string", "description": "可选：分类"},
				"stopped": {"type": "boolean", "description": "可选：添加后不自动开始"}
			},
			"required": ["urls"]
		}`),
		impl: toolAddTorrent,
	},
	{
		name:        "qb_start_torrents",
		description: "开始（恢复）下载任务",
		dangerous:   true,
		inputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"hashes": {"description": "任务 hash 数组或 \"all\"", "type": "array", "items": {"type": "string"}}
			},
			"required": ["hashes"]
		}`),
		impl: toolStartTorrents,
	},
	{
		name:        "qb_stop_torrents",
		description: "停止（暂停）下载任务",
		dangerous:   true,
		inputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"hashes": {"description": "任务 hash 数组或 \"all\"", "type": "array", "items": {"type": "string"}}
			},
			"required": ["hashes"]
		}`),
		impl: toolStopTorrents,
	},
	{
		name:        "qb_delete_torrents",
		description: "删除下载任务",
		dangerous:   true,
		inputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"hashes": {"description": "任务 hash 数组", "type": "array", "items": {"type": "string"}},
				"delete_files": {"type": "boolean", "description": "是否同时删除已下载的文件，默认 false"}
			},
			"required": ["hashes"]
		}`),
		impl: toolDeleteTorrents,
	},
	{
		name: "qb_api_request",
		description: "通用 API 透传：调用任意 qBittorrent WebUI API 端点" +
			"（完整 API 文档: https://github.com/qbittorrent/qBittorrent/wiki/" +
			"WebUI-API-(qBittorrent-5.0)）。" +
			"GET 查询始终允许；POST 中常用低风险操作（添加任务/分类/标签/限速/RSS 等）允许，" +
			"其余写操作需管理员开启「允许高危操作」；鉴权与全局配置类端点（auth/*、app/setPreferences 等）已屏蔽。" +
			"优先使用上方专用工具，仅在缺少对应封装时使用本工具。",
		inputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"method": {
					"type": "string",
					"enum": ["GET", "POST"],
					"description": "HTTP 方法，默认 GET"
				},
				"path": {
					"type": "string",
					"description": "API 路径，如 /api/v2/torrents/info（可省略 /api/v2 前缀，写作 torrents/info）"
				},
				"params": {
					"type": "object",
					"description": "参数键值对：GET 拼接为查询串，POST 作为表单提交（如 {\"hashes\": \"<hash>|all\"}）"
				}
			},
			"required": ["path"]
		}`),
		impl: toolAPIRequest,
	},
}

var toolsByName = func() map[string]toolDef {
	m := make(map[string]toolDef, len(toolDefs))
	for _, t := range toolDefs {
		m[t.name] = t
	}
	return m
}()

// ---------------------------------------------------------------------------
// 工具实现（返回 text, isError）
// ---------------------------------------------------------------------------

func okText(s string) (string, bool)  { return s, false }
func errText(s string) (string, bool) { return s, true }

// statusText 把「连接失败」的 0 显示成 None，保持与 Python 版错误文案一致。
func statusText(s int) string {
	if s == 0 {
		return "None"
	}
	return strconv.Itoa(s)
}

// mustJSON 按需缩进序列化（Python 侧的 indent=1 用于方便 AI 客户端阅读）。
func mustJSON(v any, indent bool) string {
	var (
		b   []byte
		err error
	)
	if indent {
		b, err = json.MarshalIndent(v, "", " ")
	} else {
		b, err = json.Marshal(v)
	}
	if err != nil {
		return ""
	}
	return string(b)
}

// round1 保留一位小数（对应 Python 的 round(x, 1)）。
func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

// num 把 JSON 数字转成 float64；缺失/类型不符按 0 处理。
func num(v any) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case int:
		return float64(t)
	default:
		return 0
	}
}

// strValue 复刻 Python str() 的取值习惯（布尔是 True/False，整数不带小数）。
func strValue(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case float64:
		if t == math.Trunc(t) && math.Abs(t) < 1e15 {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'g', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}

// argString 取字符串参数（缺失/类型不符返回空串）。
func argString(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return s
}

// argBool 取布尔参数。
func argBool(args map[string]any, key string) bool {
	b, _ := args[key].(bool)
	return b
}

// argInt 取整数参数（JSON 数字是 float64；也接受数字字符串）。
func argInt(args map[string]any, key string, def int) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return def
}

// argStringSlice 取字符串数组参数，同时接受单个字符串（MCP 客户端常简化）。
func argStringSlice(args map[string]any, key string) []string {
	switch v := args[key].(type) {
	case string:
		return []string{v}
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return v
	}
	return nil
}

// strictStringSlice 严格解析字符串数组，拒绝静默丢弃错误类型的成员。
func strictStringSlice(args map[string]any, key string, allowAll bool) ([]string, string) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return nil, "缺少参数 " + key
	}
	var values []string
	switch v := raw.(type) {
	case string:
		values = []string{v}
	case []string:
		values = append([]string(nil), v...)
	case []any:
		values = make([]string, 0, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Sprintf("参数 %s[%d] 必须是字符串", key, i)
			}
			values = append(values, s)
		}
	default:
		return nil, "参数 " + key + " 必须是字符串数组"
	}
	if len(values) == 0 {
		return nil, "参数 " + key + " 不能为空"
	}
	for i := range values {
		values[i] = strings.TrimSpace(values[i])
		if values[i] == "" {
			return nil, fmt.Sprintf("参数 %s[%d] 不能为空", key, i)
		}
	}
	if allowAll && len(values) == 1 && strings.EqualFold(values[0], "all") {
		return []string{"all"}, ""
	}
	for _, value := range values {
		if strings.EqualFold(value, "all") {
			return nil, "参数 " + key + " 中的 all 必须单独使用"
		}
	}
	return values, ""
}

// cleanHashes 去掉空串与首尾空格，保持原顺序。
func cleanHashes(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// trimTorrent 压缩 torrent 字段，减少 token 占用。
func trimTorrent(t map[string]any) map[string]any {
	tags := t["tags"]
	if tags == nil {
		tags = []any{}
	}
	category := t["category"]
	if category == nil {
		category = ""
	}
	return map[string]any{
		"hash":      t["hash"],
		"name":      t["name"],
		"state":     t["state"],
		"progress":  round1(num(t["progress"]) * 100),
		"size":      t["size"],
		"dlspeed":   t["dlspeed"],
		"upspeed":   t["upspeed"],
		"eta":       t["eta"],
		"ratio":     t["ratio"],
		"category":  category,
		"tags":      tags,
		"save_path": t["save_path"],
	}
}

func toolAppInfo(_ map[string]any) (string, bool) {
	s1, ver := qbtAPI("GET", "/api/v2/app/version", nil, nil)
	if s1 != 200 {
		return errText(fmt.Sprintf("无法连接 qBittorrent（HTTP %s），请确认应用正在运行", statusText(s1)))
	}
	s2, webui := qbtAPI("GET", "/api/v2/app/webuiVersion", nil, nil)
	out := map[string]any{
		"qbit_version":  ver,
		"webui_version": nil,
		"mcp_server":    map[string]any{"name": serverName, "version": serverVersion},
	}
	if s2 == 200 {
		out["webui_version"] = webui
	}
	return okText(mustJSON(out, false))
}

func toolGlobalStatus(_ map[string]any) (string, bool) {
	status, data := qbtAPI("GET", "/api/v2/transfer/info", nil, nil)
	m, ok := data.(map[string]any)
	if status != 200 || !ok {
		return errText(fmt.Sprintf("获取全局状态失败 (HTTP %s)", statusText(status)))
	}
	out := map[string]any{}
	for _, k := range []string{
		"dl_info_speed", "dl_info_data", "up_info_speed", "up_info_data",
		"dl_rate_limit", "up_rate_limit", "connection_status", "dht_nodes",
	} {
		out[k] = m[k]
	}
	return okText(mustJSON(out, false))
}

func toolListTorrents(args map[string]any) (string, bool) {
	params := url.Values{}
	for _, k := range []string{"filter", "category", "tag", "sort", "limit"} {
		v, ok := args[k]
		if !ok || v == nil || v == "" {
			continue
		}
		params.Set(k, strValue(v))
	}
	qs := ""
	if len(params) > 0 {
		qs = "?" + params.Encode()
	}
	status, data := qbtAPI("GET", "/api/v2/torrents/info"+qs, nil, nil)
	list, ok := data.([]any)
	if status != 200 || !ok {
		return errText(fmt.Sprintf("获取任务列表失败 (HTTP %s)", statusText(status)))
	}
	limit := argInt(args, "limit", 50)
	if limit < 0 {
		limit = 0
	}
	if limit > len(list) {
		limit = len(list)
	}
	out := make([]any, 0, limit)
	for _, item := range list[:limit] {
		if m, ok := item.(map[string]any); ok {
			out = append(out, trimTorrent(m))
		}
	}
	return okText(mustJSON(map[string]any{
		"total":    len(list),
		"returned": len(out),
		"torrents": out,
	}, true))
}

func toolTorrentDetail(args map[string]any) (string, bool) {
	h := strings.TrimSpace(argString(args, "hash"))
	if h == "" {
		return errText("缺少参数 hash")
	}
	s1, files := qbtAPI("GET", "/api/v2/torrents/files?hash="+h, nil, nil)
	s2, props := qbtAPI("GET", "/api/v2/torrents/properties?hash="+h, nil, nil)
	if s1 != 200 && s2 != 200 {
		return errText(fmt.Sprintf("获取任务详情失败 (HTTP %s/%s)，请确认 hash 是否有效",
			statusText(s1), statusText(s2)))
	}
	out := map[string]any{"hash": h}
	if pm, ok := props.(map[string]any); s2 == 200 && ok {
		detail := map[string]any{}
		for _, k := range []string{
			"save_path", "total_size", "piece_size", "dl_limit", "up_limit",
			"seeding_time", "time_elapsed", "share_ratio", "addition_date",
			"completion_date", "created_by", "comment",
		} {
			detail[k] = pm[k]
		}
		out["properties"] = detail
	}
	if fl, ok := files.([]any); s1 == 200 && ok {
		items := make([]any, 0, len(fl))
		for _, item := range fl {
			if m, ok := item.(map[string]any); ok {
				items = append(items, map[string]any{
					"name":     m["name"],
					"size":     m["size"],
					"progress": round1(num(m["progress"]) * 100),
				})
			}
		}
		out["files"] = items
	}
	return okText(mustJSON(out, true))
}

func toolAddTorrent(args map[string]any) (string, bool) {
	urls, argErr := strictStringSlice(args, "urls", false)
	if argErr != "" {
		return errText(argErr + "（磁力链接或 .torrent 的 HTTP(S) 地址，可多个）")
	}
	form := url.Values{}
	form.Set("urls", strings.Join(urls, "\n"))
	savepath := strings.TrimSpace(argString(args, "savepath"))
	if savepath != "" {
		// 保存路径决定文件落盘位置，属于高危写入面：默认关闭，且必须是绝对路径
		if !allowDangerous {
			return errText("指定 savepath 属于高危操作，当前已被管理员禁用。" +
				"请开启「允许高危操作」后重试，或省略 savepath 使用默认下载目录。")
		}
		if !strings.HasPrefix(savepath, "/") {
			return errText("savepath 必须是绝对路径")
		}
		form.Set("savepath", savepath)
	}
	if category := argString(args, "category"); category != "" {
		form.Set("category", category)
	}
	if argBool(args, "stopped") {
		form.Set("stopped", "true")
	}
	status, data := qbtAPI("POST", "/api/v2/torrents/add", []byte(form.Encode()), nil)
	if status == 200 {
		return okText(fmt.Sprintf("已提交 %d 个下载任务（qBittorrent 返回 Ok.）", len(urls)))
	}
	return errText(fmt.Sprintf("添加失败 (HTTP %s) %v", statusText(status), data))
}

// torrentsAction 依次尝试 qbt 5.x 与 4.x 的端点名（stop/pause、start/resume）。
func torrentsAction(actions []string, hashes any) (string, bool) {
	hs := ""
	switch v := hashes.(type) {
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			parts = append(parts, strValue(item))
		}
		hs = strings.Join(parts, "|")
	case []string:
		hs = strings.Join(v, "|")
	case nil:
		return errText("缺少参数 hashes（必须显式指定任务 hash 或 all）")
	default:
		hs = strValue(v)
	}
	if hs == "" {
		return errText(`缺少参数 hashes（任务 hash 数组或 "all"）`)
	}
	lastStatus, lastData := 0, any(nil)
	for _, act := range actions {
		form := url.Values{"hashes": {hs}}
		status, data := qbtAPI("POST", "/api/v2/torrents/"+act, []byte(form.Encode()), nil)
		if status == 200 {
			return okText("操作成功 (" + act + ")")
		}
		lastStatus, lastData = status, data
	}
	return errText(fmt.Sprintf("操作失败 (HTTP %s) %v", statusText(lastStatus), lastData))
}

func toolStartTorrents(args map[string]any) (string, bool) {
	hashes, argErr := strictStringSlice(args, "hashes", true)
	if argErr != "" {
		return errText(argErr)
	}
	return torrentsAction([]string{"start", "resume"}, hashes)
}

func toolStopTorrents(args map[string]any) (string, bool) {
	hashes, argErr := strictStringSlice(args, "hashes", true)
	if argErr != "" {
		return errText(argErr)
	}
	return torrentsAction([]string{"stop", "pause"}, hashes)
}

func toolDeleteTorrents(args map[string]any) (string, bool) {
	hashes, argErr := strictStringSlice(args, "hashes", false)
	if argErr != "" {
		return errText(argErr)
	}
	deleteFiles := "false"
	if raw, exists := args["delete_files"]; exists {
		if _, ok := raw.(bool); !ok {
			return errText("参数 delete_files 必须是布尔值")
		}
	}
	if argBool(args, "delete_files") {
		deleteFiles = "true"
	}
	form := url.Values{"hashes": {strings.Join(hashes, "|")}, "deleteFiles": {deleteFiles}}
	status, data := qbtAPI("POST", "/api/v2/torrents/delete", []byte(form.Encode()), nil)
	if status == 200 {
		return okText(fmt.Sprintf("已删除 %d 个任务 (deleteFiles=%s)", len(hashes), deleteFiles))
	}
	return errText(fmt.Sprintf("删除失败 (HTTP %s) %v", statusText(status), data))
}

// ---------------------------------------------------------------------------
// 通用 API 透传
// ---------------------------------------------------------------------------

// blockedPostEndpoints 是透传一律禁止的敏感端点：涉及鉴权与全局安全配置，
// 放任 AI 调用会把自己锁在门外（改 API Key / 关 WebUI）。
var blockedPostEndpoints = []string{
	"auth/",
	"app/rotateAPIKey",
	"app/setPreferences",
	"app/logout",
	"app/exit",
}

// safePostEndpoints 是免「允许高危操作」开关的低风险写操作。
//
// 注意：torrents/setLocation 可以把任务数据搬到任意可写目录（配合
// hashes=all 等于搬空整库），属于高危，必须由开关放行。
var safePostEndpoints = map[string]bool{
	"torrents/add":                   true,
	"torrents/setCategory":           true,
	"torrents/setTags":               true,
	"torrents/addTags":               true,
	"torrents/removeTags":            true,
	"torrents/rename":                true,
	"torrents/setShareLimits":        true,
	"torrents/setDownloadLimit":      true,
	"torrents/setUploadLimit":        true,
	"torrents/setSuperSeeding":       true,
	"torrents/reannounce":            true,
	"torrents/recheck":               true,
	"torrents/topPrio":               true,
	"torrents/bottomPrio":            true,
	"torrents/increasePrio":          true,
	"torrents/decreasePrio":          true,
	"torrents/filePrio":              true,
	"transfer/setSpeedLimitsMode":    true,
	"transfer/setDownloadLimit":      true,
	"transfer/setUploadLimit":        true,
	"transfer/toggleSpeedLimitsMode": true,
	"rss/addFolder":                  true,
	"rss/renameItem":                 true,
	"rss/removeItem":                 true,
	"rss/moveItem":                   true,
	"rss/markAsRead":                 true,
}

// normalizeAPIPath 规整 API 路径：接受 'torrents/info'、'/torrents/info'、
// '/api/v2/torrents/info'；查询串必须放 params，不接受拼在 path 里。
func normalizeAPIPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if i := strings.IndexByte(p, '?'); i >= 0 {
		p = p[:i]
	}
	if strings.HasPrefix(p, apiPrefix) {
		return p
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if strings.HasPrefix(p, "/api/") {
		return ""
	}
	return apiPrefix + strings.TrimLeft(p, "/")
}

func toolAPIRequest(args map[string]any) (string, bool) {
	method := strings.ToUpper(strings.TrimSpace(argString(args, "method")))
	if method == "" {
		method = "GET"
	}
	if method != "GET" && method != "POST" {
		return errText("仅支持 GET / POST")
	}
	path := normalizeAPIPath(argString(args, "path"))
	if path == "" {
		return errText("参数 path 无效：需为 /api/v2/ 下的端点，如 /api/v2/torrents/info")
	}
	ep := strings.TrimPrefix(path, apiPrefix)

	// 安全管控
	if method == "POST" {
		for _, blocked := range blockedPostEndpoints {
			if strings.HasPrefix(ep, blocked) {
				return errText(fmt.Sprintf("端点被禁止透传: %s（涉及鉴权或全局安全配置，防止 AI 锁死访问能力）", path))
			}
		}
		if !safePostEndpoints[ep] && !allowDangerous {
			return errText(fmt.Sprintf("POST 请求属于写操作 (%s)，当前已被管理员禁用。"+
				"请在 qBittorrent 应用标题栏「MCP 服务设置」中开启「允许高危操作」后重试。", path))
		}
	}

	params, ok := args["params"].(map[string]any)
	if !ok && args["params"] != nil {
		return errText("参数 params 需为键值对对象")
	}

	// 「对全部任务」的写操作影响面等同于批量操作，即使端点在白名单里也要开关
	if method == "POST" && !allowDangerous {
		if strings.ToLower(strings.TrimSpace(strValue(params["hashes"]))) == "all" {
			return errText("对全部任务（hashes=all）的写操作属于高危，当前已被管理员禁用。" +
				"请先开启「允许高危操作」，或改用具体的 hashes 列表。")
		}
	}

	form := url.Values{}
	for k, v := range params {
		form.Set(k, strValue(v))
	}
	encoded := form.Encode()

	var (
		status int
		data   any
	)
	if method == "GET" {
		if encoded != "" {
			path += "?" + encoded
		}
		status, data = qbtAPI("GET", path, nil, nil)
	} else {
		status, data = qbtAPI("POST", path, []byte(encoded), nil)
	}

	if status == 0 {
		return errText("无法连接 qBittorrent，请确认应用正在运行")
	}
	if status == 404 {
		return errText(fmt.Sprintf("端点不存在 (404): %s，请核对 WebUI API 文档", path))
	}
	if status != 200 {
		return errText(fmt.Sprintf("调用失败 (HTTP %s): %v", statusText(status), data))
	}
	if s, ok := data.(string); ok {
		// Ok. 等纯文本响应
		data = map[string]any{"message": s}
	}
	return okText(mustJSON(data, true))
}
