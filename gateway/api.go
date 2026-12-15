package main

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// 代理自有 /api 端点
// ---------------------------------------------------------------------------
// 这些端点由代理直接处理（不经过 qBittorrent 自己的鉴权），因此必须自己做
// 来源校验；其余 /api/* 一律原样转发给 qBittorrent，不能在这里拦截，
// 否则 VueTorrent 自己的 API 调用全被挡掉。

// ownedAPIs 是 handleAPI 唯一下接管的端点集合。
var ownedAPIs = map[string]bool{
	"/api/download-path":  true,
	"/api/set-save-path":  true,
	"/api/set-pref-path":  true,
	"/api/convert-path":   true,
	"/api/check-dir":      true,
	"/api/mcp/config":     true,
	"/api/mcp/key/rotate": true,
}

// bodyConsumingAPIs 会自己把请求体读掉；其余 POST 端点不读 body 就直接回复，
// 需要显式断开连接（见 handleAPI 中的说明）。
var bodyConsumingAPIs = map[string]bool{
	"/api/set-save-path": true,
	"/api/set-pref-path": true,
	"/api/convert-path":  true,
	"/api/check-dir":     true,
	"/api/mcp/config":    true,
}

// reSavePath 匹配 qBittorrent.conf 里的默认保存路径（新旧两种写法）。
var reSavePath = regexp.MustCompile(`(?m)^(?:Session\\DefaultSavePath|Downloads\\SavePath)=(.*)$`)

// reWebUIUsername 匹配 WebUI 段的用户名（旧写法也兼容）。
var reWebUIUsername = regexp.MustCompile(`(?m)^[ \t]*(?:WebUI\\)?Username[ \t]*=[ \t]*(.+?)[ \t]*$`)

// reOrigin 用于从 Origin 头里取出 scheme+host 部分（与 Python 的 _RE_REFERER 等价）。
var reOrigin = regexp.MustCompile(`^https?://[^/]+`)

// qbtAPIClient 直连 qBittorrent WebUI API：LocalHostAuth=false 时无需 Cookie，
// 15s 超时足够本地回环；不跟随重定向（Python 也不跟随）。
var qbtAPIClient = &http.Client{
	Timeout: 15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// ---------------------------------------------------------------------------
// 响应结构（字段顺序尽量与 Python 的 dict 一致，便于人工比对）
// ---------------------------------------------------------------------------

type apiOK struct {
	Success bool `json:"success"`
}

type apiErr struct {
	Success bool   `json:"success"`
	Error   string `json:"error"`
}

type downloadPathResp struct {
	Success     bool   `json:"success"`
	Path        string `json:"path"`
	DisplayPath string `json:"displayPath"`
	HasACL      bool   `json:"hasACL"`
}

type savePathResp struct {
	Success bool   `json:"success"`
	Path    string `json:"path"`
	Applied bool   `json:"applied"`
	Note    string `json:"note"`
}

type mcpConfigResp struct {
	Success        bool   `json:"success"`
	Enabled        bool   `json:"enabled"`
	Port           int    `json:"port"`
	AllowDangerous bool   `json:"allowDangerous"`
	APIKey         string `json:"apiKey"`
	WebuiPort      int    `json:"webuiPort"`
}

type mcpKeyResp struct {
	Success bool   `json:"success"`
	APIKey  string `json:"apiKey"`
}

// ---------------------------------------------------------------------------
// 入口
// ---------------------------------------------------------------------------

// handleAPI 只处理代理自有端点；未命中返回 false，交给 B 转发给 qBittorrent。
func (gw *Gateway) handleAPI(w http.ResponseWriter, r *http.Request, rawPath string) bool {
	if !ownedAPIs[rawPath] {
		return false
	}
	if !gw.apiGuardOK(r, true) {
		// Python 这里显式 close_connection。Go 的服务器会在响应后自动排空
		// 未被读走的请求体（最多若干 KB 后断开），残留字节不会被当成下一个请求，
		// 因此只需带 Connection: close 表达同样意图。
		w.Header().Set("Connection", "close")
		writeAPIError(w, http.StatusForbidden, "请求未通过来源校验，请刷新页面后重试")
		return true
	}
	if r.Method == http.MethodPost && !bodyConsumingAPIs[rawPath] {
		// 不读请求体的 POST 之后继续复用连接不安全，与 Python 一致地断开
		w.Header().Set("Connection", "close")
	}

	switch rawPath {
	case "/api/download-path":
		gw.handleDownloadPath(w, r)
	case "/api/set-save-path":
		gw.handleSetSavePath(w, r)
	case "/api/set-pref-path":
		gw.handleSetPrefPath(w, r)
	case "/api/convert-path":
		gw.handleConvertPath(w, r)
	case "/api/check-dir":
		gw.handleCheckDir(w, r)
	case "/api/mcp/config":
		gw.handleMCPConfig(w, r)
	case "/api/mcp/key/rotate":
		if r.Method != http.MethodPost {
			// 与 Python 一致：非 POST 不接管，交回给 qBittorrent
			return false
		}
		gw.handleMCPKeyRotate(w)
	}
	return true
}

// writeAPIError 统一写 {"success":false,"error":...}。
func writeAPIError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, apiErr{Success: false, Error: message})
}

// ---------------------------------------------------------------------------
// 来源校验 / 请求体校验
// ---------------------------------------------------------------------------

// apiGuardOK 复刻 Python 的 _api_guard_ok。
//
// 校验两件事：
//  1. 浏览器声明的来源必须是同源（挡跨站表单/iframe）；
//  2. 必须带上页面里注入的 token（攻击者能发请求，但读不到 token）。
func (gw *Gateway) apiGuardOK(r *http.Request, requireToken bool) bool {
	site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if site != "" && site != "same-origin" && site != "none" {
		return false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		host := r.Host
		if i := strings.Index(host, ":"); i >= 0 {
			host = host[:i]
		}
		if host == "" || originHostName(origin) != host {
			return false
		}
	}
	if !requireToken {
		// 当前所有代理自有 API 都要求页面注入的 token。
		return true
	}
	got := strings.TrimSpace(r.Header.Get("X-Qbt-Token"))
	if got == "" {
		return false
	}
	// 常量时间比较：避免按字节早退泄露 token 前缀
	return subtle.ConstantTimeCompare([]byte(got), []byte(gw.apiToken)) == 1
}

// originHostName 提取 Origin 的 host（丢掉 scheme，再丢掉端口）。
func originHostName(origin string) string {
	m := reOrigin.FindString(origin)
	if m == "" {
		return ""
	}
	if i := strings.Index(m, "//"); i >= 0 {
		m = m[i+2:]
	}
	if i := strings.Index(m, ":"); i >= 0 {
		m = m[:i]
	}
	return m
}

// validatedContentLength 复刻 Python 的 _validated_content_length。
//
// 与 Python 的差异（Go 的 http 服务器不把这类请求交给 Handler，故无法在代码里
// 观察到）：非数字/负数的 Content-Length 在解析请求头阶段就被 Go 拒绝，这里只剩
// 「超限 → 413」与「required 且为 0 → 400 缺少请求体」两条分支；
// 另外 chunked 请求在 Go 里是 r.ContentLength == -1（Python 是「没有该头」），
// 同样按 0 处理。
func validatedContentLength(w http.ResponseWriter, r *http.Request, required bool) (int64, bool) {
	length := r.ContentLength
	if length < 0 {
		length = 0
	}
	if length > maxBodyBytes {
		w.Header().Set("Connection", "close")
		writeAPIError(w, http.StatusRequestEntityTooLarge, "请求体过大或长度非法")
		return 0, false
	}
	if required && length == 0 {
		writeAPIError(w, http.StatusBadRequest, "缺少请求体")
		return 0, false
	}
	return length, true
}

// readCheckedBody 按已校验的长度把请求体读干净。
func readCheckedBody(r *http.Request, length int64) ([]byte, error) {
	if length <= 0 {
		return nil, nil
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(r.Body, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// ---------------------------------------------------------------------------
// /api/download-path
// ---------------------------------------------------------------------------

func (gw *Gateway) handleDownloadPath(w http.ResponseWriter, r *http.Request) {
	savePath := ""
	if text, ok := gw.readConfigText(); ok {
		if m := reSavePath.FindStringSubmatch(text); m != nil {
			savePath = strings.TrimSpace(m[1])
		}
	}
	// displayPath 先兜底成真实路径；convertPath / ACL 都是增强信息，
	// 开放 API 不可用时保持兜底值，绝不让整个接口失败。
	displayPath := savePath
	hasACL := true
	if savePath != "" {
		// language 必传：英文系统下也要拿到正确的共享目录显示名，
		// 拿不到系统语言时按 Python 的做法缺省 zh-CN。
		lang := gw.normalizeLangTag(gw.rawSystemLanguage())
		if lang == "" {
			lang = "zh-CN"
		}
		if sem, err := gw.trimConvertPath(savePath, lang); err != nil {
			logf("转换语义路径失败（降级为原始路径）: %v", err)
		} else if sem != "" {
			displayPath = sem
		}
		if uid := strings.TrimSpace(r.Header.Get("X-Trim-Userid")); uid != "" {
			hasACL = gw.trimCheckACL(uid, savePath)
		}
	}
	writeJSON(w, http.StatusOK, downloadPathResp{
		Success:     true,
		Path:        savePath,
		DisplayPath: displayPath,
		HasACL:      hasACL,
	})
}

// trimConvertPath 用 fnOS 开放 API 把真实路径转成语义路径（共享目录显示名）。
func (gw *Gateway) trimConvertPath(savePath, lang string) (string, error) {
	if gw.trim == nil {
		return "", errors.New("trim client unavailable")
	}
	raw, err := gw.trim.Call("trim.file.convertPath", map[string]any{
		"path":     []string{savePath},
		"language": lang,
	})
	if err != nil {
		return "", err
	}
	var data struct {
		Status int `json:"status"`
		Result []struct {
			SemanticPath string `json:"semanticPath"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return "", err
	}
	if data.Status != 0 || len(data.Result) == 0 {
		return "", nil
	}
	return data.Result[0].SemanticPath, nil
}

// trimCheckACL 判断 uid 对路径是否有读或写权限。
// 查询失败时保持「有权限」的兜底：旧系统没有这个方法时不该把目录标成不可用。
func (gw *Gateway) trimCheckACL(uid, savePath string) bool {
	n, err := strconv.Atoi(strings.TrimSpace(uid))
	if err != nil {
		return true
	}
	if gw.trim == nil {
		return true
	}
	raw, err := gw.trim.Call("trim.file.checkUserACL", map[string]any{
		"uid":  n,
		"path": savePath,
	})
	if err != nil {
		return true
	}
	var items []struct {
		Readable bool `json:"readable"`
		Writable bool `json:"writable"`
	}
	if err := json.Unmarshal(raw, &items); err != nil || len(items) == 0 {
		return true
	}
	return items[0].Readable || items[0].Writable
}

// ---------------------------------------------------------------------------
// /api/set-save-path
// ---------------------------------------------------------------------------

// followTempPath 判断「未完成目录」该不该跟着默认保存路径一起挪。
//
// 只在「用户没单独配过」时跟随：未完成目录关着（qBittorrent 自己用
// 保存路径/temp），或它的值正好是「当前保存路径/temp」。用户另外指定过
// 未完成目录时不动——早先无条件改写 TempPath，选个保存目录就把人家配好的
// 临时目录冲掉了。
func (gw *Gateway) followTempPath(curSave string) bool {
	want := strings.TrimRight(curSave, "/") + "/temp"
	if live, ok := gw.fetchQbtPreferences(); ok {
		if enabled, _ := live["temp_path_enabled"].(bool); !enabled {
			return false
		}
		return samePathText(prefValueText(live["temp_path"]), want)
	}
	if cfg, ok := gw.readConfigText(); ok {
		if !strings.EqualFold(strings.TrimSpace(confValue(cfg, `Session\TempPathEnabled`)), "true") {
			return false
		}
		return samePathText(confValue(cfg, `Session\TempPath`), want)
	}
	return false
}

func (gw *Gateway) handleSetSavePath(w http.ResponseWriter, r *http.Request) {
	length, ok := validatedContentLength(w, r, true)
	if !ok {
		return
	}
	body, err := readCheckedBody(r, length)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var data struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	newPath := strings.TrimSpace(data.Path)
	// 该值会原样写进 qBittorrent.conf：一旦带换行就能注入任意配置键
	// （例如关掉 CSRFProtection / LocalHostAuth，或改 RootFolder），必须挡住控制字符
	if strings.ContainsAny(newPath, "\n\r\x00") {
		writeAPIError(w, http.StatusBadRequest, "路径包含非法字符")
		return
	}
	if newPath != "" && !filepath.IsAbs(newPath) {
		writeAPIError(w, http.StatusBadRequest, "路径必须是绝对路径")
		return
	}
	if newPath == "" {
		writeAPIError(w, http.StatusBadRequest, "路径不能为空")
		return
	}
	if fi, statErr := os.Stat(newPath); statErr != nil || !fi.IsDir() {
		if mkErr := os.MkdirAll(newPath, 0o755); mkErr != nil {
			writeAPIError(w, http.StatusBadRequest, "目录不存在且无法创建: "+newPath)
			return
		}
	}
	if fi, statErr := os.Stat(newPath); statErr != nil || !fi.IsDir() {
		writeAPIError(w, http.StatusBadRequest, "目录不存在: "+newPath)
		return
	}

	// 未完成目录只在「没单独配过」时才跟着走（见 followTempPath）
	withTemp := gw.followTempPath(gw.confString(reSavePath, ""))

	// 持久化：写配置文件，重启后仍生效（整体走配置锁，避免与其它保存互相覆盖）
	if _, err := gw.updateConfigText(func(cfg string) string {
		if cfg == "" {
			return ""
		}
		cfg = setConfValue(cfg, `Session\DefaultSavePath`, newPath)
		if withTemp {
			cfg = setConfValue(cfg, `Session\TempPath`, newPath+"/temp/")
		}
		return cfg
	}); err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// 实时生效：调 qBittorrent API，失败时把真实原因带回去而不是假装成功
	applied, status := gw.setQbtSavePath(newPath, withTemp)
	// 回读确认：只看 200 不够，qBittorrent 收下却没用上的情况真实存在；
	// 同时落盘是异步的，立刻回读常常还是旧值，所以带重试。
	if applied {
		if conclusive, ok, got := gw.verifyPrefPath([]string{"save_path"}, newPath); conclusive && !ok {
			logf("setPreferences 返回 200，但回读 save_path 仍是 %q（期望 %q）", got, newPath)
			applied = false
		}
	}
	note := ""
	if !applied {
		note = "qBittorrent 没有实时接受该目录（HTTP " + strconv.Itoa(status) +
			"），已写入配置文件，重启应用后生效"
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			note = "qBittorrent 拒绝了本地写入（HTTP " + strconv.Itoa(status) +
				"）：请在设置里开启「对本机客户端跳过身份验证」，或重新安装本应用以重建配置"
		}
		logf("设置保存路径实时应用失败: status=%d path=%s", status, newPath)
	}
	writeJSON(w, http.StatusOK, savePathResp{
		Success: true,
		Path:    newPath,
		Applied: applied,
		Note:    note,
	})
}

// ---------------------------------------------------------------------------
// /api/set-pref-path
// ---------------------------------------------------------------------------
// 设置页除「默认保存路径」外的路径字段（.torrent 复制目录 export_dir /
// export_dir_fin、未完成目录 temp_path 等）选完后也立即生效：
// 直接调 qBittorrent setPreferences 写入该键（qBittorrent 会自行持久化），
// 同时写一份 qBittorrent.conf，qBittorrent 没在跑时也能留住。

func (gw *Gateway) handleSetPrefPath(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeAPIError(w, http.StatusMethodNotAllowed, "仅支持 POST")
		return
	}
	length, ok := validatedContentLength(w, r, true)
	if !ok {
		return
	}
	body, err := readCheckedBody(r, length)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "请求体不完整")
		return
	}
	var data struct {
		Key  string `json:"key"`
		Path string `json:"path"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		writeAPIError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	key := strings.TrimSpace(data.Key)
	if !prefPathKeys[key] || key == "save_path" {
		// save_path 走 /api/set-save-path：那条链路还要写配置文件与 temp 联动
		writeAPIError(w, http.StatusBadRequest, "不支持的偏好键")
		return
	}
	newPath := strings.TrimSpace(data.Path)
	if strings.ContainsAny(newPath, "\n\r\x00") {
		writeAPIError(w, http.StatusBadRequest, "路径包含非法字符")
		return
	}
	if newPath == "" || !filepath.IsAbs(newPath) {
		writeAPIError(w, http.StatusBadRequest, "路径必须是绝对路径")
		return
	}
	if fi, statErr := os.Stat(newPath); statErr != nil || !fi.IsDir() {
		if mkErr := os.MkdirAll(newPath, 0o755); mkErr != nil {
			writeAPIError(w, http.StatusBadRequest, "目录不存在且无法创建: "+newPath)
			return
		}
	}

	// 同一个设置在 5.3 前后有两个名字：两个都写，谁不认识谁忽略。
	names := prefKeyVariants(key)

	// 顺便写进 qBittorrent.conf：qBittorrent 停着的时候这就是唯一持久化手段
	// （比如用户没开应用、或者刚重装完还没启动）。
	if _, err := gw.updateConfigText(func(cfg string) string {
		if cfg == "" {
			return ""
		}
		wrote := false
		for _, name := range names {
			if confKey := prefConfKeys[name]; confKey != "" {
				cfg = setConfValue(cfg, confKey, newPath)
				wrote = true
			}
			if flag := prefKeyEnableFlags[name]; flag != "" {
				if confKey := prefConfKeys[flag]; confKey != "" {
					cfg = setConfValue(cfg, confKey, "true")
				}
			}
		}
		if !wrote {
			return ""
		}
		return cfg
	}); err != nil {
		logf("写 qBittorrent.conf 失败 (%s): %v", key, err)
	} else {
		logf("已把 %s=%s 写入 qBittorrent.conf（%s）", names[len(names)-1], newPath, key)
	}

	prefs := map[string]any{}
	for _, name := range names {
		prefs[name] = newPath
		if flag := prefKeyEnableFlags[name]; flag != "" {
			prefs[flag] = true
		}
	}
	// 只发这个 qBittorrent 认识的键：旧名字在 5.3 里会被静默忽略，
	// 没必要让它跟着一起进去。
	gw.dropUnknownPrefs(prefs)
	raw, err := jsonMarshalNoEscape(prefs)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	form := url.Values{"json": []string{string(raw)}}.Encode()
	status, _ := gw.callQbtAPI(http.MethodPost, "/api/v2/app/setPreferences", strings.NewReader(form))
	applied := status == http.StatusOK
	// 写完回读确认：只看状态码不够——qBittorrent 对不认识的偏好键是
	// 「静默忽略并回 200」，正是这一点让 .torrent 目录看起来保存成功却永远是空。
	// 回读就是识别这种情况的手段；拿不到 preferences 时不当作失败。
	reportedKey := names[len(names)-1]
	matched, actual := true, ""
	if applied {
		conclusive, ok, got := gw.verifyPrefPath(names, newPath)
		if conclusive {
			matched, actual = ok, got
			if !ok {
				logf("setPreferences 返回 200，但回读 %v 仍是 %q（期望 %q）", names, got, newPath)
			}
		} else {
			logf("回读 %v 没拿到结论（GET preferences 失败），按成功处理", names)
		}
	}
	if !applied || !matched {
		msg := "qBittorrent 没有接受这个目录（字段 " + reportedKey + "，HTTP " + strconv.Itoa(status) + "）"
		if actual != "" {
			msg = "qBittorrent 收下了请求但没记住这个目录（字段 " + reportedKey + "，回读仍是「" + clipText(actual, 80) + "」）"
		}
		writeAPIError(w, http.StatusBadGateway, msg+"，已写入配置，重启应用后生效")
		return
	}
	writeJSON(w, http.StatusOK, savePathResp{
		Success: true,
		Path:    newPath,
		Applied: true,
	})
}

// prefConfKeys 把 WebUI 的 preferences 键映射到 qBittorrent.conf 的键名，
// 用于「API 走不通时至少把值落到配置里」。
// 只映射当前捆绑版本真正认的键：旧名（Session\ExportDir / Session\ExportDirFin）
// 在 5.3 里已不再读取，写进去只是脏配置。
var prefConfKeys = map[string]string{
	"save_path":                                 `Session\DefaultSavePath`,
	"temp_path":                                 `Session\TempPath`,
	"temp_path_enabled":                         `Session\TempPathEnabled`,
	"torrent_files_backup_dir":                  `Session\TorrentBackupDirectory`,
	"torrent_files_backup_enabled":              `Session\TorrentBackupEnabled`,
	"torrent_files_finished_backup_dir":         `Session\FinishedTorrentBackupDirectory`,
	"torrent_files_finished_backup_dir_enabled": `Session\FinishedTorrentBackupDirectoryEnabled`,
}

// ---------------------------------------------------------------------------
// 偏好键改名兼容层（.torrent 备份目录）
// ---------------------------------------------------------------------------
// qBittorrent 5.3 把这组偏好改名了：
//
//	export_dir     → torrent_files_backup_dir          （另加 *_enabled 开关）
//	export_dir_fin → torrent_files_finished_backup_dir （另加 *_enabled 开关）
//
// 旧键在新版本里既不出现于 GET preferences，POST 也不报错——qBittorrent 对未知
// 键一律静默忽略并回 200。于是前端（VueTorrent 2.38 仍用旧键）的表现就是：
// 填进去、保存、重开窗口又变空，而任何一层都拿不到错误。
// 解决方式：写入时新老键名一起发（不认识的那个会被忽略），读取时缺哪个补哪个。
// 另外这一版把「目录」和「启用」拆成了两个字段（路径 + *_enabled），而路径在
// 没配过时返回默认值 "backup" 而不是空串——读侧必须按开关还原成「关 = 空串」，
// 否则取消勾选永远保存不下来（详见 aliasPreferences）。

var prefKeyAliases = map[string]string{
	"export_dir":     "torrent_files_backup_dir",
	"export_dir_fin": "torrent_files_finished_backup_dir",
}

// 反向：新键 → 旧键，供只认旧键的前端 / 新版前端混用时查名字。
var prefKeyAliasesReverse = map[string]string{
	"torrent_files_backup_dir":          "export_dir",
	"torrent_files_finished_backup_dir": "export_dir_fin",
}

// 「目录有值」与「功能启用」在这组设置里是两个开关，只写目录不开开关，
// qBittorrent 依然不会导出 .torrent。
var prefKeyEnableFlags = map[string]string{
	"torrent_files_backup_dir":          "torrent_files_backup_enabled",
	"torrent_files_finished_backup_dir": "torrent_files_finished_backup_dir_enabled",
	// 未完成目录同样有独立开关；不打开它，temp_path 写了也不生效，
	// 而 followTempPath 又以这个开关为前提，会误判成「未启用」。
	"temp_path": "temp_path_enabled",
}

// 反查：开关 → 它服务的目录键（dropUnknownPrefs 用来放行开关）。
var prefEnableFlagOwners = func() map[string]string {
	m := make(map[string]string, len(prefKeyEnableFlags))
	for dir, flag := range prefKeyEnableFlags {
		m[flag] = dir
	}
	return m
}()

// prefKeyVariants 返回同一个设置在不同版本下的全部键名（新旧顺序固定：
// 前端习惯的旧名字在前，5.3 的新名字在后）。写请求全部带上，读回读任意一个。
func prefKeyVariants(key string) []string {
	if newKey, ok := prefKeyAliases[key]; ok {
		return []string{key, newKey}
	}
	if oldKey, ok := prefKeyAliasesReverse[key]; ok {
		return []string{oldKey, key}
	}
	return []string{key}
}

// ---------------------------------------------------------------------------
// .../v2/app/setPreferences 的兼容处理
// ---------------------------------------------------------------------------
// VueTorrent 保存时提交的是整份 preferences，其中三类需要网关收拾：
// 老键名（5.3 已改名，发了也不生效）、本版本不认识的键（可能拖累整份保存），
// 以及 GET 里根本看不到的只写键（见 prefWriteOnlyKeys——剔掉就等于吞掉修改）。
// 都只做键名/键集合层面的确定性转换，不猜用户想保留哪个值——早先按「旧值 →
// 新值」改写路径的做法会误伤主动清空（取消勾选后保存又被改回目录），已移除。
// 旧键在场时由它决定新键与启用开关（空串 = 关），这是前端唯一能表达「取消勾选」
// 的方式，见 patchSetPreferences 里的 (1)。

// prefPathKeys 是允许经选择器落盘的路径类偏好白名单。
var prefPathKeys = map[string]bool{
	"save_path":      true,
	"temp_path":      true,
	"export_dir":     true,
	"export_dir_fin": true,
	// 5.3 的新键名，将来前端换成新名字也能直接落盘
	"torrent_files_backup_dir":          true,
	"torrent_files_finished_backup_dir": true,
}

// samePathText 比较两个路径，忽略尾部斜杠差异（qBittorrent 会自己补/去）。
func samePathText(a, b string) bool {
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

// prefKeySet 返回当前 qBittorrent 真正认识的 preferences 键集合（缓存 30 秒）。
//
// 用途：VueTorrent 保存时提交整份 preferences，其中可能含这个版本已经改名的
// 旧键（export_dir 等）。qBittorrent 对未知键不保证只是忽略——有的版本会
// 整份丢弃，用户看到的就是「点保存什么都没变」。转发前先把不认识的全剔掉。
// 拿不到 preferences 时返回 nil，调用方按「不做过滤」处理（不阻断保存）。
//
// 并发合流：缓存过期时只让一个请求去拉，其余等它写回后直接读缓存，
// 避免 N 个并发保存请求各自 GET 一次 preferences。
func (gw *Gateway) prefKeySet() map[string]bool {
	for {
		gw.prefKeysMu.Lock()
		if gw.prefKeys != nil && time.Since(gw.prefKeysAt) < 30*time.Second {
			known := gw.prefKeys
			gw.prefKeysMu.Unlock()
			return known
		}
		if gw.prefKeysRefreshing {
			wait := gw.prefKeysDone
			gw.prefKeysMu.Unlock()
			<-wait
			continue
		}
		gw.prefKeysRefreshing = true
		gw.prefKeysDone = make(chan struct{})
		gw.prefKeysMu.Unlock()
		break
	}

	var known map[string]bool
	if live, ok := gw.fetchQbtPreferences(); ok {
		known = make(map[string]bool, len(live))
		for k := range live {
			known[k] = true
		}
	}
	gw.prefKeysMu.Lock()
	if known != nil {
		gw.prefKeys = known
		gw.prefKeysAt = time.Now()
	}
	gw.prefKeysRefreshing = false
	close(gw.prefKeysDone)
	gw.prefKeysDone = nil
	gw.prefKeysMu.Unlock()
	return known
}

// prefWriteOnlyKeys 是「只写、GET preferences 永不回显」的偏好键。
//
// 下面的白名单是按 GET 的键集合建的，而 qBittorrent 的 preferencesAction 只回
// web_ui_username，从不回 web_ui_password（密码是只写字段，见 5.3.1 的
// src/webui/api/appcontroller.cpp）。不豁免它，用户在 VueTorrent 设置里改密码时
// 这个键就会被当成「本版本不认识」剔掉：保存回 200、密码没变，而且任何一层都
// 拿不到错误——这比报错难查得多。
var prefWriteOnlyKeys = map[string]bool{
	"web_ui_password": true,
}

// dropUnknownPrefs 删掉这份 qBittorrent 不认识的偏好键，返回是否有改动。
// 「启用开关」即使没出现在 GET 返回里也保留：它只对旁边的目录键有意义，
// 目录键被认下时一并发出去才是完整的一次设置。
func (gw *Gateway) dropUnknownPrefs(prefs map[string]any) bool {
	known := gw.prefKeySet()
	if known == nil {
		return false
	}
	changed := false
	for k := range prefs {
		if known[k] || prefWriteOnlyKeys[k] {
			continue
		}
		if owner, ok := prefEnableFlagOwners[k]; ok && known[owner] {
			continue
		}
		delete(prefs, k)
		changed = true
	}
	return changed
}

// syncConfForPrefs 把这次保存里的路径类偏好（含启用开关）同步进 qBittorrent.conf。
// 只处理网关自己会写的键，别的配置项一律不碰。
func (gw *Gateway) syncConfForPrefs(prefs map[string]any) {
	if _, err := gw.updateConfigText(func(cfg string) string {
		if cfg == "" {
			return ""
		}
		touched := false
		for _, newKey := range prefKeyAliases {
			for _, name := range prefKeyVariants(newKey) {
				if v, ok := prefs[name].(string); ok {
					if confKey := prefConfKeys[name]; confKey != "" {
						cfg = setConfValue(cfg, confKey, v)
						touched = true
					}
				}
				if flag := prefKeyEnableFlags[name]; flag != "" {
					if b, ok := prefs[flag].(bool); ok {
						if confKey := prefConfKeys[flag]; confKey != "" {
							cfg = setConfValue(cfg, confKey, strconv.FormatBool(b))
							touched = true
						}
					}
				}
			}
		}
		if !touched {
			return ""
		}
		return cfg
	}); err != nil {
		logf("同步 qBittorrent.conf 失败: %v", err)
	}
}

// patchSetPreferences 在转发 /api/v2/app/setPreferences 之前做三件事：
//
//  1. 键名兼容：新老键名互相补齐（export_dir ⇄ torrent_files_backup_dir），
//     旧版本忽略新键、5.3 忽略旧键，两边都发才不会有一侧静默丢值；
//     新键旁的启用开关跟着目录是否为空计算；
//  2. 剔除本版本不认识的键（见 dropUnknownPrefs）。
//  3. 把这次保存的路径类值同步进 qBittorrent.conf（见 syncConfForPrefs）。
//
// 用户提交的值一律按原样转发：这里不猜「这个空值是不是旧快照」，否则主动
// 取消勾选（提交空目录）会被当成快照而改回目录，关闭操作永远不生效。
func (gw *Gateway) patchSetPreferences(r *http.Request) {
	resetBody := func(b []byte) {
		r.Body = io.NopCloser(bytes.NewReader(b))
		r.ContentLength = int64(len(b))
		r.Header.Set("Content-Length", strconv.Itoa(len(b)))
		r.Header.Del("Transfer-Encoding")
	}
	// 超大 body 直接交给下游的 413 保护，不在这里把 64MB 读进内存。
	if r.ContentLength > maxBodyBytes {
		return
	}
	// 分块传输（ContentLength=-1）无法预判大小：按 ContentLength 未知处理，
	// 读时仍设上限；超过上限直接放弃改写、把 body 留空交给下游 413。
	body, tooBig, err := readBodyLimited(r.Body, maxBodyBytes)
	_ = r.Body.Close()
	if err != nil || tooBig {
		// 读坏了或超限：标记长度可能不可信，交给下游处理。
		r.Header.Set("Content-Length", "0")
		r.ContentLength = 0
		return
	}
	resetBody(body) // 默认原样转发；下面命中才改
	form, perr := url.ParseQuery(string(body))
	if perr != nil {
		return
	}
	rawJSON := form.Get("json")
	if rawJSON == "" {
		return
	}
	var prefs map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &prefs); err != nil {
		return
	}
	changed := false

	// (1) 键名互补：前端只会发旧键，5.3 只认新键，而且把「目录」和「启用」
	// 拆成了路径 + *_enabled 两个字段。旧键（VueTorrent 的勾选框 + 输入框）
	// 本身就是一次完整表达：空串 = 关掉，非空 = 按这个目录开着。所以旧键在场
	// 时以它为准，不看新键与开关的旧快照——否则「重新勾选」会被快照里的
	// enabled=false 压回去。
	for oldKey, newKey := range prefKeyAliases {
		oldVal, hasOld := prefs[oldKey].(string)
		newVal, hasNew := prefs[newKey].(string)
		if hasOld {
			prefs[newKey] = oldVal
			changed = true
			if flag := prefKeyEnableFlags[newKey]; flag != "" {
				prefs[flag] = strings.TrimSpace(oldVal) != ""
			}
			continue
		}
		if hasNew {
			prefs[oldKey] = newVal
			changed = true
		}
	}
	// (1.5) 剔掉这个 qBittorrent 不认识的键：别让整份保存被它们拖累。
	if gw.dropUnknownPrefs(prefs) {
		changed = true
	}
	// (1.6) WebUI 密码空白时别转发：qBittorrent 对 web_ui_password 有「至少 6 位」
	// 的硬校验，空串会让整份保存 400，连用户名、路径一起白填。VueTorrent 清空
	// 输入框时通常置 undefined（键直接消失），但别指望所有版本都这样。
	if v, ok := prefs["web_ui_password"].(string); ok && strings.TrimSpace(v) == "" {
		delete(prefs, "web_ui_password")
		changed = true
	}

	if !changed {
		return
	}
	// (2) 配置同步：网关为了兜底往 qBittorrent.conf 写过这些路径键，用户在这里
	// 清空/改掉后不跟着改，重启应用时 qBittorrent 又会按旧 conf 把目录捡回来。
	gw.syncConfForPrefs(prefs)
	patched, merr := jsonMarshalNoEscape(prefs)
	if merr != nil {
		return
	}
	form.Set("json", string(patched))
	resetBody([]byte(form.Encode()))
}

// aliasPreferences 给 GET /api/v2/app/preferences 的响应补上前端在用的旧键名。
//
// 5.3 改名后不再返回 export_dir / export_dir_fin，VueTorrent 的
// 「将 .torrent 文件复制到」就永远是空框——用户看到的正是「刚选完又变空」。
//
// 补的时候不能直接照抄新键：5.3 把它拆成「路径 + *_enabled 开关」，而且
// torrentBackupDirectory() 在没配过目录时返回默认值 "backup"、不是空串。
// 前端勾选框是按 export_dir 是否非空推导的，照抄的结果就是「取消勾选 →
// 保存 → 重开设置页又勾上了」（清空后接口仍回 "backup"）。所以关闭状态下
// 必须回空串，由开关决定勾选状态；开启时才回目录。
func aliasPreferences(data []byte) []byte {
	var prefs map[string]any
	if err := json.Unmarshal(data, &prefs); err != nil {
		return data
	}
	changed := false
	for oldKey, newKey := range prefKeyAliases {
		if _, has := prefs[oldKey]; has {
			continue
		}
		v, has := prefs[newKey]
		if !has {
			continue
		}
		prefs[oldKey] = oldPrefDirValue(prefs, newKey, v)
		changed = true
	}
	if !changed {
		return data
	}
	out, err := jsonMarshalNoEscape(prefs)
	if err != nil {
		return data
	}
	return out
}

// oldPrefDirValue 把 5.3 的「目录 + 开关」还原成旧键（export_dir 一族）的语义：
// 开关关着就是空串，开着才回目录（无论是绝对路径还是默认的 "backup"）。
// 拿不到开关字段的版本（老版 5.3 之前的 API）按「目录非空即启用」处理。
func oldPrefDirValue(prefs map[string]any, newKey string, dir any) any {
	flag := prefKeyEnableFlags[newKey]
	if flag == "" {
		return dir
	}
	on, has := prefs[flag].(bool)
	if !has || on {
		return dir
	}
	return ""
}

// ---------------------------------------------------------------------------
// /api/convert-path
// ---------------------------------------------------------------------------
// 选择器选完目录后，前端拿内部路径（/vol1/...）回填输入框，再用本接口换成
// 语义路径给用户看。纯读操作：只调用 trim.file.convertPath，不落盘、不改配置。

type convertPathResp struct {
	Success     bool   `json:"success"`
	Path        string `json:"path"`
	DisplayPath string `json:"displayPath"`
}

func (gw *Gateway) handleConvertPath(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeAPIError(w, http.StatusMethodNotAllowed, "仅支持 POST")
		return
	}
	length, ok := validatedContentLength(w, r, true)
	if !ok {
		return
	}
	body, err := readCheckedBody(r, length)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "请求体不完整")
		return
	}
	var data struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		writeAPIError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	p := strings.TrimSpace(data.Path)
	if !validReadablePath(p) {
		writeAPIError(w, http.StatusBadRequest, "路径非法")
		return
	}
	// 失败不报错：语义路径只是展示增强，最差也要把原路径回给前端。
	display := p
	lang := gw.normalizeLangTag(gw.rawSystemLanguage())
	if lang == "" {
		lang = "zh-CN"
	}
	if sem, err := gw.trimConvertPath(p, lang); err != nil {
		logf("转换语义路径失败（降级为原始路径）: %v", err)
	} else if sem != "" {
		display = sem
	}
	writeJSON(w, http.StatusOK, convertPathResp{Success: true, Path: p, DisplayPath: display})
}

// validReadablePath 校验「只用于展示/转换」的路径参数：
// 必须是绝对路径、长度受限、不含控制字符（换行会破坏下游日志与配置）。
func validReadablePath(p string) bool {
	if p == "" || len(p) > 4096 || !strings.HasPrefix(p, "/") {
		return false
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// /api/check-dir
// ---------------------------------------------------------------------------
// 选择器选完目录后，前端用它确认「应用进程真的写得进去」。
//
// 为什么需要它：fnOS 的选择通道（pick-user-file / pick-shared-file）理论上会顺手
// 把目录授权给应用用户，但实际不总成立 —— 走 pick-user-file 选了共享空间目录、
// 老系统方法缺实现、用户在授权页按了取消，都会得到「路径能拿到、但写不进去」。
// 只看路径字符串判断不出来，所以这里真的写一次：创建 → 写 1 字节 → 关闭 → 删除。
//
// 权限等价性：网关进程由 cmd/main 拉起，与 qBittorrent 用同一个 OS 用户，
// 因此探针结论就是 qBittorrent 的写权限结论。
// 探针文件用隐藏前缀 + defer 删除，不在用户目录里留垃圾。

const (
	probeFilePrefix = ".qb-pick-probe-"
	// 错误分类：前端按类别决定「换目录」还是「去授权」
	probeErrNoent    = "enoent" // 目录不存在
	probeErrNotDir   = "notdir" // 存在但不是目录
	probeErrAccess   = "eacces" // 没有写权限（多半是还没授权给应用用户）
	probeErrReadOnly = "erofs"  // 只读文件系统
	probeErrNoSpace  = "enospc" // 空间不足
	probeErrOther    = "eio"    // 其它（I/O、配额、路径过长…）
)

type checkDirResp struct {
	Success     bool   `json:"success"`
	Path        string `json:"path"`
	DisplayPath string `json:"displayPath"`
	OK          bool   `json:"ok"`
	Errno       string `json:"errno,omitempty"`
	Message     string `json:"message,omitempty"`
	HasACL      bool   `json:"hasACL"`
	// Diag 只在写探针失败时返回：应用里授权过、进程仍写不进去时，
	// 现场（进程 uid / 属主 / 哪级上级目录进不去 / ACL 原文）比一句
	// 「没有权限」有用得多。见 fsfacts_linux.go。
	Diag *checkDirDiag `json:"diag,omitempty"`
}

// checkDirDiag 是写探针失败时的权限现场。字段按平台采集，非 Linux 只有进程身份。
type checkDirDiag struct {
	Euid      int    `json:"euid"`
	Egid      int    `json:"egid"`
	Groups    []int  `json:"groups,omitempty"`
	OwnerUID  int    `json:"ownerUid"`
	OwnerGID  int    `json:"ownerGid"`
	Mode      string `json:"mode,omitempty"`
	CanWrite  bool   `json:"canWrite"`
	CanExec   bool   `json:"canExec"`
	BlockedAt string `json:"blockedAt,omitempty"`
	ACL       string `json:"acl,omitempty"`
}

func (gw *Gateway) handleCheckDir(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeAPIError(w, http.StatusMethodNotAllowed, "仅支持 POST")
		return
	}
	length, ok := validatedContentLength(w, r, true)
	if !ok {
		return
	}
	body, err := readCheckedBody(r, length)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "请求体不完整")
		return
	}
	var data struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		writeAPIError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	p := strings.TrimSpace(data.Path)
	// 这里比 convert-path 更严：会真的在目录里建文件，所以只收绝对路径、
	// 拒绝控制字符，且不接受任何相对路径（相对路径会按网关 cwd 解析）。
	if !validReadablePath(p) {
		writeAPIError(w, http.StatusBadRequest, "路径非法")
		return
	}
	p = filepath.Clean(p)

	resp := checkDirResp{Success: true, Path: p, DisplayPath: p, HasACL: true}
	// hasACL 只是辅助信息（当前登录用户对该目录的 ACL），真正的判据是下面的写探针。
	if uid := strings.TrimSpace(r.Header.Get("X-Trim-Userid")); uid != "" {
		resp.HasACL = gw.trimCheckACL(uid, p)
	}
	lang := gw.normalizeLangTag(gw.rawSystemLanguage())
	if lang == "" {
		lang = "zh-CN"
	}
	if sem, err := gw.trimConvertPath(p, lang); err != nil {
		logf("转换语义路径失败（降级为原始路径）: %v", err)
	} else if sem != "" {
		resp.DisplayPath = sem
	}
	resp.OK, resp.Errno, resp.Message = probeDirWritable(p)
	if !resp.OK {
		// 只在失败时采现场：正常选择不该多付一次 getfacl 的开销
		resp.Diag = collectCheckDirDiag(p)
	}
	writeJSON(w, http.StatusOK, resp)
}

// probeDirWritable 真的写一次目录：创建临时文件 → 写 1 字节 → 关闭 → 删除。
// 返回 (是否可写, 错误分类, 给用户看的原因)。
func probeDirWritable(dir string) (bool, string, string) {
	fi, err := os.Stat(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, probeErrNoent, "目录不存在"
		}
		code := classifyProbeErr(err)
		return false, code, describeProbeErr(code)
	}
	if !fi.IsDir() {
		return false, probeErrNotDir, "不是文件夹"
	}
	f, err := os.CreateTemp(dir, probeFilePrefix)
	if err != nil {
		code := classifyProbeErr(err)
		return false, code, describeProbeErr(code)
	}
	name := f.Name()
	// 无论成功失败都要删掉探针文件：在用户的下载目录里留垃圾比不给提示更糟
	defer func() {
		_ = f.Close()
		_ = os.Remove(name)
	}()
	if _, err := f.Write([]byte("ok")); err != nil {
		code := classifyProbeErr(err)
		return false, code, describeProbeErr(code)
	}
	if err := f.Close(); err != nil {
		code := classifyProbeErr(err)
		return false, code, describeProbeErr(code)
	}
	return true, "", ""
}

// classifyProbeErr 把底层错误归成稳定的小写代号，前端据此选择提示文案。
// 只依赖 errors.Is + 错误文本，避免引入平台相关的 errno 常量（Windows 上没有 EROFS）。
func classifyProbeErr(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return probeErrNoent
	case errors.Is(err, fs.ErrPermission):
		return probeErrAccess
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "read-only"):
		return probeErrReadOnly
	case strings.Contains(msg, "no space"):
		return probeErrNoSpace
	case strings.Contains(msg, "not a directory"):
		return probeErrNotDir
	}
	return probeErrOther
}

func describeProbeErr(code string) string {
	switch code {
	case probeErrNoent:
		return "目录不存在"
	case probeErrNotDir:
		return "不是文件夹"
	case probeErrAccess:
		return "没有写入权限"
	case probeErrReadOnly:
		return "存储空间是只读的"
	case probeErrNoSpace:
		return "存储空间已满"
	}
	return "写入失败"
}

// setQbtSavePath 通过 qBittorrent WebUI API 实时设置默认下载目录。
// withTemp 为真时把未完成目录一起改到 newPath/temp（仅当它原本就跟随保存路径）。
// 返回是否写入成功，以及最后一次 API 的状态码（0 表示连不上）。
func (gw *Gateway) setQbtSavePath(newPath string, withTemp bool) (bool, int) {
	prefs := map[string]any{"save_path": newPath}
	if withTemp {
		prefs["temp_path"] = strings.TrimRight(newPath, "/") + "/temp"
	}
	raw, err := jsonMarshalNoEscape(prefs)
	if err != nil {
		logf("编码 setPreferences 请求失败: %v", err)
		return false, 0
	}
	form := url.Values{"json": []string{string(raw)}}.Encode()
	status, _ := gw.callQbtAPI(http.MethodPost, "/api/v2/app/setPreferences", strings.NewReader(form))
	if status != http.StatusOK {
		return false, status
	}
	return true, status
}

// callQbtAPI 直接调用 qBittorrent WebUI API（绕过代理自身），返回 (status, body)。
//
// 直连 127.0.0.1 而不是 gw.targetHost：代理的转发目标是本机 qBittorrent，
// 走代理会多绕一跳，且这些调用本就不该受来源校验影响。失败返回 (0, nil)，
// 由调用方降级成 500。
//
// 鉴权：LocalHostAuth=false 时裸请求即可。但真实环境的 qBittorrent 常开着
// 「CSRF 保护」或把本地免认证关掉了，裸请求会吃到 403 ——此时静默失败会表现成
// 「设置里选的目录保存不了 / 一会儿又变回去」。所以这里补齐两件事：
//  1. 带上与本机地址一致的 Origin/Referer，满足 CSRF 的同源校验；
//  2. 401/403 时协商鉴权（Web API Key 的 Bearer，退而用登录 Cookie）后重试一次。
func (gw *Gateway) callQbtAPI(method, apiPath string, body io.Reader) (int, []byte) {
	var payload []byte
	if body != nil {
		data, err := io.ReadAll(io.LimitReader(body, 8<<20))
		if err != nil {
			logf("读取待发送的 qBittorrent API 请求体失败: %v", err)
			return 0, nil
		}
		payload = data
	}
	return gw.callQbtAPIBytes(method, apiPath, payload)
}

// qbtAuth 返回当前鉴权方式的一份完整快照。用 atomic.Value 存值类型，
// 读到的永远是同一时刻的 mode+token/cookie 组合，不会出现半新半旧。
func (gw *Gateway) qbtAuthState() qbtAuthState {
	if v, ok := gw.qbtAuth.Load().(qbtAuthState); ok {
		return v
	}
	return qbtAuthState{}
}

// setQbtAuth 原子替换整份鉴权状态。
func (gw *Gateway) setQbtAuth(st qbtAuthState) {
	gw.qbtAuth.Store(st)
}

func (gw *Gateway) callQbtAPIBytes(method, apiPath string, payload []byte) (int, []byte) {
	status, data := gw.doQbtAPI(method, apiPath, payload)
	if status != http.StatusUnauthorized && status != http.StatusForbidden {
		return status, data
	}

	// 裸请求（或上次协商的方式）被拒：重新协商一次再重试。
	// 并发请求同时吃到 401 时只协商一次（见 negotiateQbtAuth 的合流）。
	if st := gw.negotiateQbtAuth(); st.mode != "" {
		logf("qBittorrent API 需要鉴权，已切换为 %s 模式重试", st.mode)
		return gw.doQbtAPI(method, apiPath, payload)
	}
	logf("qBittorrent API 拒绝本地请求（HTTP %d），且没能协商出可用的鉴权方式", status)
	return status, data
}

func (gw *Gateway) doQbtAPI(method, apiPath string, payload []byte) (int, []byte) {
	base := "http://127.0.0.1:" + strconv.Itoa(gw.targetPort())
	var rd io.Reader
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, base+apiPath, rd)
	if err != nil {
		logf("构造 qBittorrent API 请求失败: %v", err)
		return 0, nil
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// CSRF 校验比的是 Origin/Referer 与 Host 是否一致，缺省会被当成跨站请求。
	req.Header.Set("Origin", base)
	req.Header.Set("Referer", base+"/")
	// 一次读取整份快照，之后不再回查共享状态。
	if st := gw.qbtAuthState(); st.mode != "" {
		switch st.mode {
		case "bearer":
			req.Header.Set("Authorization", "Bearer "+st.token)
		case "cookie":
			req.Header.Set("Cookie", st.cookie)
		}
	}
	resp, err := qbtAPIClient.Do(req)
	if err != nil {
		logf("调用 qBittorrent API 失败 (%s %s): %v", method, apiPath, err)
		return 0, nil
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		logf("读取 qBittorrent API 响应失败 (%s): %v", apiPath, err)
		return resp.StatusCode, nil
	}
	return resp.StatusCode, data
}

// negotiateQbtAuth 找一种能被 qBittorrent 接受的鉴权方式并缓存，返回完整快照。
// 先试 Web API Key（qBittorrent 5.2+，配置文件里就有明文），再试本地登录。
//
// 并发合流：多个请求同时吃到 401 时，只让第一个去协商，其余等它把结果写进
// 共享状态后直接读快照返回。否则 N 个并发请求会同时打 login / webapiVersion。
func (gw *Gateway) negotiateQbtAuth() qbtAuthState {
	gw.qbtNegotiateMu.Lock()
	if gw.qbtNegotiateIn {
		// 已有协商在进行：等它结束，然后直接取它写好的快照（失败时返回空）。
		gw.qbtNegotiateMu.Unlock()
		for {
			gw.qbtNegotiateMu.Lock()
			if !gw.qbtNegotiateIn {
				st := gw.qbtAuthState()
				gw.qbtNegotiateMu.Unlock()
				return st
			}
			gw.qbtNegotiateMu.Unlock()
			time.Sleep(20 * time.Millisecond)
		}
	}
	gw.qbtNegotiateIn = true
	gw.qbtNegotiateMu.Unlock()

	// 重新协商前先清空旧状态，避免协商期间别的请求继续拿旧凭据打上游。
	gw.setQbtAuth(qbtAuthState{})
	st := gw.negotiateQbtAuthOnce()
	if st.mode != "" {
		gw.setQbtAuth(st)
	}
	gw.qbtNegotiateMu.Lock()
	gw.qbtNegotiateIn = false
	gw.qbtNegotiateMu.Unlock()
	return st
}

// negotiateQbtAuthOnce 真正去问上游（无并发保护，由 negotiateQbtAuth 串行化）。
func (gw *Gateway) negotiateQbtAuthOnce() qbtAuthState {
	base := "http://127.0.0.1:" + strconv.Itoa(gw.targetPort())

	if key := strings.TrimSpace(gw.webAPIKey()); key != "" {
		req, err := http.NewRequest(http.MethodGet, base+"/api/v2/app/webapiVersion", nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Origin", base)
			req.Header.Set("Referer", base+"/")
			if resp, derr := qbtAPIClient.Do(req); derr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return qbtAuthState{mode: "bearer", token: key}
				}
			}
		}
	}

	// 退而求其次：用配置里的用户名（缺省 admin）尝试空密码登录。
	// 只在本机免认证（LocalHostAuth=false）时才可能成功，也只在那种配置下才值得试：
	// LocalHostAuth=true 时这个请求必然失败，而 qBittorrent 会把每次失败计入封禁
	// 次数（默认 5 次封 IP），等于亲手把 127.0.0.1 关进黑名单。
	if gw.localHostAuthEnabled() {
		return qbtAuthState{}
	}
	user := gw.confString(reWebUIUsername, "admin")
	form := url.Values{"username": []string{user}, "password": []string{""}}.Encode()
	req, err := http.NewRequest(http.MethodPost, base+"/api/v2/auth/login", strings.NewReader(form))
	if err != nil {
		return qbtAuthState{}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", base)
	req.Header.Set("Referer", base+"/")
	resp, err := qbtAPIClient.Do(req)
	if err != nil {
		return qbtAuthState{}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK || !strings.Contains(strings.ToLower(string(body)), "ok") {
		return qbtAuthState{}
	}
	var cookies []string
	for _, c := range resp.Cookies() {
		cookies = append(cookies, c.Name+"="+c.Value)
	}
	if len(cookies) == 0 {
		return qbtAuthState{}
	}
	return qbtAuthState{mode: "cookie", cookie: strings.Join(cookies, "; ")}
}

// confString 从 qBittorrent.conf 里按预编译正则取一个值（取不到用 fallback）。
func (gw *Gateway) confString(re *regexp.Regexp, fallback string) string {
	txt, ok := gw.readConfigText()
	if !ok {
		return fallback
	}
	if m := re.FindStringSubmatch(txt); m != nil {
		if v := strings.TrimSpace(m[1]); v != "" {
			return v
		}
	}
	return fallback
}

// fetchQbtPreferences 读一次 qBittorrent 的真实 preferences，用于确认写入是否生效。
func (gw *Gateway) fetchQbtPreferences() (map[string]any, bool) {
	status, data := gw.callQbtAPI(http.MethodGet, "/api/v2/app/preferences", nil)
	if status != http.StatusOK {
		return nil, false
	}
	var prefs map[string]any
	if err := json.Unmarshal(data, &prefs); err != nil {
		return nil, false
	}
	return prefs, true
}

// verifyPrefPath 回读 preferences 确认某个路径是否真的落进 qBittorrent。
//
// keys 是同一个设置在不同版本下的名字（见 prefKeyVariants），任一命中即算生效。
// 那次「HTTP 200 但回读不一致」并不是落盘慢，而是 5.3 改名后旧键被静默丢弃；
// 回读本身保留——它就是暴露那个问题的手段。这里只留一次短重试兜极端时序，
// 全程读不到 preferences 时返回 conclusive=false，由调用方按成功处理。
func (gw *Gateway) verifyPrefPath(keys []string, want string) (conclusive, matched bool, actual string) {
	loaded := false
	for i := 0; i < 2; i++ {
		if i > 0 {
			time.Sleep(150 * time.Millisecond)
		}
		live, ok := gw.fetchQbtPreferences()
		if !ok {
			continue
		}
		loaded = true
		// 有值就记下来当报错依据，优先取靠后的名字（新版本键名更说明问题）
		for j := len(keys) - 1; j >= 0; j-- {
			if v := prefValueText(live[keys[j]]); v != "" {
				actual = v
				break
			}
		}
		for _, k := range keys {
			if prefValueMatches(live[k], want) {
				return true, true, want
			}
		}
	}
	if actual == "" {
		// 全都读不到：当作空值回给调用方（前端据此提示「回读仍是空」）
		actual = ""
	}
	return loaded, false, actual
}

// prefValueMatches 判断 preferences 里的值与期望的路径是否一致。
// 只有字符串值才可能是路径；布尔/数字等类型一律不匹配（不能被 prefValueText
// 的字符串化绕过——"true" 这个字符串不等于 true 这个布尔值）。
func prefValueMatches(live any, want string) bool {
	s, ok := live.(string)
	if !ok {
		return false
	}
	return samePathText(s, want)
}

// prefValueText 把 preferences 里的值统一成可比较的字符串。
// 路径类偏好在这个版本里都是字符串；布尔/数字返回 Go 语法文本（"true" / "1"），
// 与 JSON 文本一致；nil 返回空串。
// 注意：只用于「展示/报错依据」；判断是否落盘用 prefValuesEqual 做类型敏感比较，
// 不能把 bool 与 string 混为一谈（"true" 与 true 不是一回事）。
func prefValueText(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "true"
		}
		return "false"
	case float64:
		if t == math.Trunc(t) && !math.IsInf(t, 0) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return string(b)
	}
}

// clipText 截断过长文本，用于拼提示（避免把整串 preferences 值塞进 toast）。
func clipText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// ---------------------------------------------------------------------------
// /api/mcp/config
// ---------------------------------------------------------------------------

func (gw *Gateway) handleMCPConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg := gw.readMCPConf()
		webuiPort := gw.targetPort()
		port := cfg.port
		if port == 0 {
			// 缺省 MCP 端口 = WebUI 端口 + 1，与子进程启动时的取值一致
			port = webuiPort + 1
		}
		writeJSON(w, http.StatusOK, mcpConfigResp{
			Success:        true,
			Enabled:        cfg.enabled,
			Port:           port,
			AllowDangerous: cfg.allowDangerous,
			// Web API Key 由前端「复制」按钮使用，只发给同源 + 带 token 的请求
			APIKey:    gw.webAPIKey(),
			WebuiPort: webuiPort,
		})
	case http.MethodPost:
		length, ok := validatedContentLength(w, r, false)
		if !ok {
			return
		}
		body, err := readCheckedBody(r, length)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "请求体格式错误")
			return
		}
		var data map[string]any
		if len(body) > 0 {
			// "null"/数组都会解成 nil 或报错，与 Python 里 data.get 抛异常等价
			if err := json.Unmarshal(body, &data); err != nil || data == nil {
				writeAPIError(w, http.StatusBadRequest, "请求体格式错误")
				return
			}
		}
		port, portErr := jsonIntValue(data["port"])
		if portErr != nil {
			writeAPIError(w, http.StatusBadRequest, "请求体格式错误")
			return
		}
		if port < 1024 || port > 65535 {
			writeAPIError(w, http.StatusBadRequest, "端口需在 1024-65535 之间")
			return
		}
		enabled := jsonTruthy(data["enabled"])
		allowDangerous := jsonTruthy(data["allowDangerous"])
		if err := gw.writeMCPConf(enabled, port, allowDangerous); err != nil {
			logf("写入 mcp.conf 失败: %v", err)
			writeAPIError(w, http.StatusInternalServerError, err.Error())
			return
		}
		gw.mcp.Ensure()
		writeJSON(w, http.StatusOK, apiOK{Success: true})
	default:
		writeAPIError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// jsonTruthy 模拟 Python 的 bool(x)：null/false/0/"" 为假，其余为真。
func jsonTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	default:
		return true
	}
}

// jsonIntValue 模拟 Python 的 int(data.get("port") or 0)。
func jsonIntValue(v any) (int, error) {
	switch x := v.(type) {
	case nil:
		return 0, nil
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case float64:
		return int(x), nil
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, nil
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, fmt.Errorf("port 不是整数: %q", x)
		}
		return n, nil
	default:
		return 0, fmt.Errorf("port 类型非法: %T", v)
	}
}

// ---------------------------------------------------------------------------
// /api/mcp/key/rotate
// ---------------------------------------------------------------------------

func (gw *Gateway) handleMCPKeyRotate(w http.ResponseWriter) {
	status, body := gw.callQbtAPI(http.MethodPost, "/api/v2/app/rotateAPIKey", nil)
	if status == http.StatusOK && len(body) > 0 {
		var resp struct {
			APIKey string `json:"apiKey"`
		}
		if err := json.Unmarshal(body, &resp); err == nil && resp.APIKey != "" {
			writeJSON(w, http.StatusOK, mcpKeyResp{Success: true, APIKey: resp.APIKey})
			return
		}
	}
	// 状态码直接用 %d：调用彻底失败时是 0，前端据此提示「应用未运行」
	writeAPIError(w, http.StatusInternalServerError,
		fmt.Sprintf("轮换失败 (HTTP %d)，需要 qBittorrent 5.2+ 且应用正在运行", status))
}
