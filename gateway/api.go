package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 代理自有 /api 端点
// ---------------------------------------------------------------------------
// 这些端点由代理直接处理（不经过 qBittorrent 自己的鉴权），因此必须自己做
// 来源校验；其余 /api/* 一律原样转发给 qBittorrent，不能在这里拦截，
// 否则 VueTorrent 自己的 API 调用全被挡掉。

// ownedAPIs 是 handleAPI 唯一下接管的端点集合。
var ownedAPIs = map[string]bool{
	"/api/download-path":   true,
	"/api/set-save-path":   true,
	"/api/convert-path":    true,
	"/api/check-dir":       true,
	"/api/mcp/config":      true,
	"/api/mcp/key/rotate":  true,
	"/api/update/check":    true,
	"/api/update/install":  true,
	"/api/update/status":   true,
	"/api/update/download": true,
}

// bodyConsumingAPIs 会自己把请求体读掉；其余 POST 端点不读 body 就直接回复，
// 需要显式断开连接（见 handleAPI 中的说明）。
var bodyConsumingAPIs = map[string]bool{
	"/api/set-save-path": true,
	"/api/convert-path":  true,
	"/api/check-dir":     true,
	"/api/mcp/config":    true,
}

// reSavePath 匹配 qBittorrent.conf 里的默认保存路径（新旧两种写法）。
var reSavePath = regexp.MustCompile(`(?m)^(?:Session\\DefaultSavePath|Downloads\\SavePath)=(.*)$`)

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

type updateInstallResp struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// updateStatusResp 把状态结构直接展开在顶层（Python 用 {"success": True, **status}）。
type updateStatusResp struct {
	Success bool `json:"success"`
	UpdateStatus
}

// ---------------------------------------------------------------------------
// 入口
// ---------------------------------------------------------------------------

// handleAPI 只处理代理自有端点；未命中返回 false，交给 B 转发给 qBittorrent。
func (gw *Gateway) handleAPI(w http.ResponseWriter, r *http.Request, rawPath string) bool {
	if !ownedAPIs[rawPath] {
		return false
	}
	// 更新包下载走 <a download> 普通导航，无法携带自定义头，只校验来源
	needToken := rawPath != "/api/update/download"
	if !gw.apiGuardOK(r, needToken) {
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
	case "/api/update/check":
		gw.handleUpdateCheck(w)
	case "/api/update/install":
		gw.handleUpdateInstall(w, r)
	case "/api/update/status":
		writeJSON(w, http.StatusOK, updateStatusResp{Success: true, UpdateStatus: gw.updater.Status()})
	case "/api/update/download":
		gw.handleUpdateDownload(w)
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
		// 少数端点由浏览器直接导航访问（如更新包下载），带不了自定义头；
		// 对这些端点只做来源校验，不放宽到「任意跨站请求」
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

	// 持久化：写配置文件，重启后仍生效
	if cfg, ok := gw.readConfigText(); ok {
		cfg = setConfValue(cfg, `Session\DefaultSavePath`, newPath)
		cfg = setConfValue(cfg, `Session\TempPath`, newPath+"/temp/")
		if err := os.WriteFile(gw.configPath, []byte(cfg), 0o644); err != nil {
			writeAPIError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	// 实时生效：调 qBittorrent API，失败时给出可执行的提示而不是整体失败
	applied := gw.setQbtSavePath(newPath)
	note := ""
	if !applied {
		note = "配置已保存，但实时应用失败，可能需重启应用生效"
	}
	writeJSON(w, http.StatusOK, savePathResp{
		Success: true,
		Path:    newPath,
		Applied: applied,
		Note:    note,
	})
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
func (gw *Gateway) setQbtSavePath(newPath string) bool {
	// 用结构体而不是 map：保证 json.dumps 的键顺序与 Python 一致（便于比对日志）
	prefs := struct {
		SavePath string `json:"save_path"`
		TempPath string `json:"temp_path"`
	}{
		SavePath: newPath,
		TempPath: filepath.Join(newPath, "temp"),
	}
	raw, err := jsonMarshalNoEscape(prefs)
	if err != nil {
		logf("编码 setPreferences 请求失败: %v", err)
		return false
	}
	form := url.Values{"json": []string{string(raw)}}.Encode()
	status, _ := gw.callQbtAPI(http.MethodPost, "/api/v2/app/setPreferences", strings.NewReader(form))
	return status == http.StatusOK
}

// callQbtAPI 直接调用 qBittorrent WebUI API（绕过代理自身），返回 (status, body)。
//
// 直连 127.0.0.1 而不是 gw.targetHost：代理的转发目标是本机 qBittorrent，
// 走代理会多绕一跳，且这些调用本就不该受来源校验影响。失败返回 (0, nil)，
// 由调用方降级成 500。
func (gw *Gateway) callQbtAPI(method, apiPath string, body io.Reader) (int, []byte) {
	target := "http://127.0.0.1:" + strconv.Itoa(gw.targetPort()) + apiPath
	req, err := http.NewRequest(method, target, body)
	if err != nil {
		logf("构造 qBittorrent API 请求失败: %v", err)
		return 0, nil
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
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

// ---------------------------------------------------------------------------
// /api/update/*
// ---------------------------------------------------------------------------

func (gw *Gateway) handleUpdateCheck(w http.ResponseWriter) {
	res, err := gw.updater.Check()
	if err != nil {
		logf("update/check failed: %v", err)
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (gw *Gateway) handleUpdateInstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAPIError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	switch err := gw.updater.StartInstall(); {
	case err == nil:
		writeJSON(w, http.StatusOK, updateInstallResp{Success: true, Message: "开始下载更新"})
	case errors.Is(err, errUpdateBusy):
		writeAPIError(w, http.StatusConflict, err.Error())
	case errors.Is(err, errNoPackage):
		writeAPIError(w, http.StatusBadRequest, err.Error())
	default:
		logf("update/install failed: %v", err)
		writeAPIError(w, http.StatusInternalServerError, err.Error())
	}
}

func (gw *Gateway) handleUpdateDownload(w http.ResponseWriter) {
	pkgPath := gw.updater.PackagePath()
	fi, statErr := os.Stat(pkgPath)
	if statErr != nil || fi.IsDir() {
		writeAPIError(w, http.StatusNotFound, "更新包不存在，请先点击一键更新")
		return
	}
	f, err := os.Open(pkgPath)
	if err != nil {
		logf("打开更新包失败: %v", err)
		writeAPIError(w, http.StatusNotFound, "更新包不存在，请先点击一键更新")
		return
	}
	defer f.Close()

	// Python 版同样不加引号：文件名来自 GitHub 资产名，已是安全字符集
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename="+gw.updater.PackageName())
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	w.WriteHeader(http.StatusOK)
	// 头部已发出，之后出错只能记日志（无法再改响应）
	if _, err := io.CopyBuffer(w, f, make([]byte, 64<<10)); err != nil {
		logf("发送更新包中断: %v", err)
	}
}
