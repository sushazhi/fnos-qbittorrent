package main

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/sushazhi/fnos-qbittorrent/gateway/internal/qbtconf"
)

// 配置解析用的正则，全部在包级编译（Python L79-91 / L1313-1314 / L1460-1463）。
//
// 新式写法是 qBittorrent 5.x 的规范形式——键写在 [WebUI] 段内且不带段名前缀；
// 旧式写法 WebUI\Key= 是历史安装脚本留下的。两种都要认，否则用户改完端口/
// UI/API Key 后代理仍读旧值，表现为 502、白屏或「复制 API Key」为空。
var (
	confReSectionPort  = regexp.MustCompile(`(?m)^[ \t]*Port=(\d+)`)
	confReLegacyPort   = regexp.MustCompile(`(?m)^[ \t]*WebUI\\Port=(\d+)`)
	confReSectionAltUI = regexp.MustCompile(`(?m)^[ \t]*AlternativeUIEnabled=(\w+)`)
	confReSectionRoot  = regexp.MustCompile(`(?m)^[ \t]*RootFolder=(.*)$`)
	confReLegacyAltUI  = regexp.MustCompile(`(?m)^[ \t]*WebUI\\AlternativeUIEnabled=(\w+)`)
	confReLegacyRoot   = regexp.MustCompile(`(?m)^[ \t]*WebUI\\RootFolder=(.*)$`)
	// LocalHostAuth：true = 本机也要认证（界面上的取消勾选），false = 跳过。
	confReLocalHostAuth = regexp.MustCompile(`(?m)^[ \t]*(?:WebUI\\)?LocalHostAuth[ \t]*=[ \t]*(\S+)[ \t]*$`)
)

// confNormalizeNewlines 把 CRLF / CR 统一成 LF。
//
// Python 用文本模式读配置（universal newlines），换行已被归一；Go 按字节读，
// 必须先归一，否则行尾的 `\r` 会让 `^[ \t]*Port=` 之类的锚点失配，
// 端口解析不出会让代理一直指向旧端口。
func confNormalizeNewlines(s string) string {
	if !strings.ContainsRune(s, '\r') {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

// isWebUIHeaderLine 判断一行是否为 [WebUI] 段头（允许行尾空格/制表符）。
func isWebUIHeaderLine(line string) bool {
	const header = "[WebUI]"
	if !strings.HasPrefix(line, header) {
		return false
	}
	for i := len(header); i < len(line); i++ {
		if line[i] != ' ' && line[i] != '\t' {
			return false
		}
	}
	return true
}

// confWebUISection 取出 [WebUI] 段的段体（不含段头行，止于下一个以 '[' 开头的行）。
//
// 等价于 Python 的 _RE_WEBUI_SECTION：
//
//	^\[WebUI\][ \t]*$(.*?)(?=^\[|\Z)   # MULTILINE | DOTALL
//
// RE2 不支持前瞻，这里改为逐行扫描。段体从段头行的下一行开始，因此不会把
// 段头里的字样误当成键；找不到段头返回 ("", false)，调用方再走旧式回退。
func confWebUISection(text string) (string, bool) {
	start := -1
	for pos := 0; pos <= len(text); {
		lineEnd := strings.IndexByte(text[pos:], '\n')
		line := text[pos:]
		nextPos := -1
		if lineEnd >= 0 {
			line = text[pos : pos+lineEnd]
			nextPos = pos + lineEnd + 1
		}
		if start < 0 {
			if isWebUIHeaderLine(line) {
				if nextPos < 0 {
					// 段头就是最后一行：段体为空
					return "", true
				}
				start = nextPos
			}
		} else if strings.HasPrefix(line, "[") {
			return text[start:pos], true
		}
		if nextPos < 0 {
			break
		}
		pos = nextPos
	}
	if start >= 0 {
		return text[start:], true
	}
	return "", false
}

// parseConfigPort 从 qBittorrent.conf 解析 WebUI 端口（Python L1574-1592）。
//
// 优先 [WebUI] 段内的规范写法 Port=，回退到历史遗留的 WebUI\Port=。
// 解析不出来时返回 (0, false)，调用方保留当前端口，不瞎猜：
// 猜错会连到别的服务上，比保持原状更危险。
func parseConfigPort(text string) (int, bool) {
	text = confNormalizeNewlines(text)
	if body, ok := confWebUISection(text); ok {
		if m := confReSectionPort.FindStringSubmatch(body); m != nil {
			if p, err := strconv.Atoi(m[1]); err == nil && p > 1 && p < 65536 {
				return p, true
			}
		}
	}
	if m := confReLegacyPort.FindStringSubmatch(text); m != nil {
		if p, err := strconv.Atoi(m[1]); err == nil && p > 1 && p < 65536 {
			return p, true
		}
	}
	return 0, false
}

// parseConfigAPIKey 解析 qBittorrent 5.2 的 Web API Key，解析不到返回空串。
//
// 规范写法是 [WebUI] 段内的裸键 APIKey=，历史写法是 WebUI\APIKey= /
// WebUI\WebAPIKey=；两种都要认，否则 MCP 鉴权与「复制 API Key」都拿到空值。
func parseConfigAPIKey(text string) string {
	// 与 MCP 服务共用同一份解析实现（gateway/internal/qbtconf），
	// 避免「复制 API Key」和 MCP 鉴权读到不同结果。
	return qbtconf.ParseAPIKey(text)
}

// parseConfigUI 解析 UI 相关配置，返回 (AlternativeUIEnabled, RootFolder)。
//
// 同样要同时认 [WebUI] 段内的裸键和历史的 WebUI\xxx 写法：否则 uiSignature
// 恒为常量，用户在 WebUI 里切换备用 UI / 改 RootFolder 后首页缓存不失效，
// 会一直返回旧界面（Python L1466-1482）。
func parseConfigUI(text string) (alt, root string) {
	text = confNormalizeNewlines(text)
	altFound, rootFound := false, false
	if body, ok := confWebUISection(text); ok {
		if m := confReSectionAltUI.FindStringSubmatch(body); m != nil {
			alt, altFound = m[1], true
		}
		if m := confReSectionRoot.FindStringSubmatch(body); m != nil {
			root, rootFound = m[1], true
		}
	}
	// 与 Python 一致：按「正则有没有命中」回退，而不是按值是否为空——
	// 段内写了空的 RootFolder= 也是有效配置，不该被旧式值覆盖。
	if !altFound {
		if m := confReLegacyAltUI.FindStringSubmatch(text); m != nil {
			alt = m[1]
		}
	}
	if !rootFound {
		if m := confReLegacyRoot.FindStringSubmatch(text); m != nil {
			root = m[1]
		}
	}
	return alt, strings.TrimSpace(root)
}

// confStripControl 去掉会把一行拆成两行的字符。
//
// 配置是逐行解析的，键值里混进 CR/LF/NUL 就等于往配置里注入任意键
// （例如把 WebUI\LocalHostAuth 改成 false），必须先在源头清掉（Python L1248-1249）。
func confStripControl(s string) string {
	if !strings.ContainsAny(s, "\r\n\x00") {
		return s
	}
	return strings.NewReplacer("\r", "", "\n", "", "\x00", "").Replace(s)
}

// setConfValue 覆盖或新增配置键，返回新的配置文本（Python L1245-1273）。
//
// 只在 BitTorrent / Preferences 段内替换同名键：qBittorrent.conf 里不同段可能
// 有同名键，跨段替换会改坏 WebUI 段。找不到时按 Python 的策略追加——
// 末尾已是段尾（以 ']' 结尾）且存在 [BitTorrent] 就直接接上，否则补空行 + 新段头，
// 避免把键写到所有段的外面（那样 qBittorrent 根本读不到）。
func setConfValue(cfg, key, value string) string {
	key = confStripControl(key)
	value = confStripControl(value)

	text := confNormalizeNewlines(cfg)
	lines := strings.Split(text, "\n")
	// Python 是 str.splitlines() + "\n".join()：末尾换行会被吃掉，这里保持一致
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}

	out := make([]string, 0, len(lines)+3)
	section := ""
	found := false
	for _, line := range lines {
		if strings.HasPrefix(line, "[") {
			section = strings.Trim(strings.TrimSpace(line), "[]")
			out = append(out, line)
			continue
		}
		if (section == "BitTorrent" || section == "Preferences") && strings.HasPrefix(line, key+"=") {
			out = append(out, key+"="+value)
			found = true
			continue
		}
		out = append(out, line)
	}

	if !found {
		if strings.HasSuffix(strings.TrimSpace(text), "]") && strings.Contains(text, "[BitTorrent]") {
			out = append(out, key+"="+value)
		} else {
			out = append(out, "", "[BitTorrent]", key+"="+value)
		}
	}
	return strings.Join(out, "\n")
}

// confValue 读配置文本里某个键在 [BitTorrent] / [Preferences] 段内的值。
// 只读本应用会写的段，避免同名键跨段误读；取不到返回空串。
func confValue(cfg, key string) string {
	section := ""
	for _, line := range strings.Split(confNormalizeNewlines(cfg), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			section = strings.Trim(trimmed, "[]")
			continue
		}
		if section != "BitTorrent" && section != "Preferences" {
			continue
		}
		if strings.HasPrefix(trimmed, key+"=") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, key+"="))
		}
	}
	return ""
}

// confWriteMu 保护 qBittorrent.conf 的「读 → 改 → 写」三步。
// 网关里有多条路径会改同一份配置（set-save-path、set-pref-path、setPreferences
// 同步兜底），不加锁时并发请求会互相覆盖：A 读到旧内容、B 也读到旧内容，
// 谁后写谁赢，另一条的改动就丢了。qBittorrent 自己也在写这份文件，那是跨进程的
// 事，不在本锁职责内，但至少网关内部不再自相踩踏。
var confWriteMu sync.Mutex

// updateConfigText 原子地完成一次配置读改写：callback 拿到当前全文（读不到时
// 传入空串），返回新全文；返回空串表示「不改」。
// 写失败时保留原文件不动（先写临时文件再改名，避免写一半把配置写坏）。
// 返回 (是否改动, error)。
func (gw *Gateway) updateConfigText(callback func(current string) string) (bool, error) {
	confWriteMu.Lock()
	defer confWriteMu.Unlock()
	if gw.configPath == "" {
		return false, nil
	}
	current, _ := gw.readConfigText()
	next := callback(current)
	if next == "" || next == current {
		return false, nil
	}
	tmp := gw.configPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(next), 0o644); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	if err := os.Rename(tmp, gw.configPath); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, nil
}

// readConfigText 读取配置文件全文（换行已归一）。
//
// 配置路径为空或读失败时返回 ("", false)，调用方降级为「无配置」而不是报错：
// 端口、UI 签名、API Key 都是可选增强，缺了也要能让页面打开。
func (gw *Gateway) readConfigText() (string, bool) {
	if gw.configPath == "" {
		return "", false
	}
	b, err := os.ReadFile(gw.configPath)
	if err != nil {
		logf("read config %s failed: %v", gw.configPath, err)
		return "", false
	}
	return confNormalizeNewlines(string(b)), true
}

// uiSignature 返回「备用 UI 开关 + RootFolder」组成的首页缓存签名。
//
// 按配置文件 mtime 缓存：首页 HTML 缓存 key 里带签名，用户在 qBittorrent
// WebUI 里切换备用 UI 或改 RootFolder 后（代理进程不重启）签名变化即换缓存条目，
// 否则会一直命中旧页面（Python L1485-1506）。
func (gw *Gateway) uiSignature() string {
	if gw.configPath == "" {
		return ""
	}
	info, err := os.Stat(gw.configPath)
	if err != nil {
		return ""
	}
	mtime := info.ModTime()

	gw.uiSigMu.Lock()
	defer gw.uiSigMu.Unlock()
	if gw.uiSigOK && mtime.Equal(gw.uiSigAt) {
		return gw.uiSig
	}

	txt, ok := gw.readConfigText()
	if !ok {
		return ""
	}
	alt, root := parseConfigUI(txt)
	sig := alt + "|" + root
	gw.uiSig = sig
	gw.uiSigAt = mtime
	gw.uiSigOK = true
	return sig
}

// webAPIKey 读取 qBittorrent.conf 里的 Web API Key。
//
// 现在它是转发路径上的热数据（每个 /api/v2 请求都要问一次，用来给浏览器
// 代认证），必须按配置文件 mtime 缓存，不能每个请求都读盘；mtime 一变
// （面板里轮换、手工改）立刻重读，不用重启网关。
//
// 读盘失败时沿用上次结果而不是清空：配置目录一时读不到不该让所有 API
// 突然变成 401。
func (gw *Gateway) webAPIKey() string {
	if gw.configPath == "" {
		return ""
	}
	info, err := os.Stat(gw.configPath)
	if err != nil {
		return gw.cachedAPIKey()
	}
	mtime := info.ModTime()

	gw.apiKeyMu.Lock()
	defer gw.apiKeyMu.Unlock()
	if !gw.apiKeyAt.IsZero() && mtime.Equal(gw.apiKeyAt) {
		return gw.apiKeyVal
	}
	txt, ok := gw.readConfigText()
	if !ok {
		return gw.apiKeyVal
	}
	gw.apiKeyVal = parseConfigAPIKey(txt)
	gw.apiKeyAt = mtime
	return gw.apiKeyVal
}

// cachedAPIKey 只读缓存值，供读配置失败时降级使用。
func (gw *Gateway) cachedAPIKey() string {
	gw.apiKeyMu.Lock()
	defer gw.apiKeyMu.Unlock()
	return gw.apiKeyVal
}

// localHostAuthEnabled 判断配置里的 WebUI/LocalHostAuth 是否为 true
// （true = 「不跳过本机认证」，即界面上的取消勾选）。
//
// 用途只有一个：决定还要不要试「用配置里的用户名 + 空密码登录」这条兜底。
// LocalHostAuth=true 时这条路径必然失败，而 qBittorrent 会把每次失败计入
// 封禁次数（默认 5 次封 IP），试一次就等于给 127.0.0.1 记一笔，比不试更糟。
// 读不到配置时按 qBittorrent 的默认值 true 处理：宁可少试，不可多记。
func (gw *Gateway) localHostAuthEnabled() bool {
	txt, ok := gw.readConfigText()
	if !ok {
		return true
	}
	re := confReLocalHostAuth
	if m := re.FindStringSubmatch(txt); m != nil {
		return !strings.EqualFold(strings.TrimSpace(m[1]), "false")
	}
	return true
}

// isStaticCacheable 判断请求是否可进静态资源缓存。
//
// 先去掉 query 再判扩展名：VueTorrent 的静态资源常带 ?v=xxx，把查询串算进
// 扩展名判断会让这类资源全部落不进缓存路径（Python L1509-1520）。
// /api/ 一律不进缓存：它是有副作用的动态接口。
func (gw *Gateway) isStaticCacheable(method, rawPath string) bool {
	if method != "GET" {
		return false
	}
	clean := rawPath
	if i := strings.IndexByte(clean, '?'); i >= 0 {
		clean = clean[:i]
	}
	if strings.HasPrefix(clean, "/api/") {
		return false
	}
	idx := strings.LastIndexByte(clean, '.')
	if idx < 0 {
		return false
	}
	switch strings.ToLower(clean[idx+1:]) {
	case "js", "css", "png", "jpg", "jpeg", "gif", "svg", "ico",
		"woff", "woff2", "ttf", "eot":
		return true
	}
	return false
}

// isHomePath 判断是否为 HTML 首页入口（同样先忽略 query）。
func (gw *Gateway) isHomePath(rawPath string) bool {
	clean := rawPath
	if i := strings.IndexByte(clean, '?'); i >= 0 {
		clean = clean[:i]
	}
	return clean == "/" || clean == "/index.html"
}
