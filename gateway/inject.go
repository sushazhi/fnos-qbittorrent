package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// HTML 注入相关的资源全部在编译期嵌入：
//
// assets/ 下四个文件是 Python 版里被拆出来的 _COMPAT_SCRIPT、_INJECT_SCRIPT_TEMPLATE、
// _SYS_LANG_SCRIPT_TEMPLATE、_BOOT_PLACEHOLDER，内容固定，放进二进制后
// 网关不再依赖 app/bin、app/ui 的部署结构（update-check.js 例外，它随前端产物更新）。
//
// 用 embed.FS 而不是四个 string 变量，是为了让 //go:embed 直接指向 assets/*，
// 新增资源时只改读取处，不必再加一条指令。
//
//go:embed assets/*
var assetsFS embed.FS

var (
	// compatScript 是旧内核浏览器的提示脚本，插入到所有 polyfill 之前。
	compatScript string
	// injectTemplate 含 4 个 %s、1 个 %%、3 个 {{PREFIX}}，由 renderInjectTemplate 渲染。
	injectTemplate string
	// sysLangTemplate 含 __KEY__/__MARK__/__LOCALES__/__RAW__ 四个占位。
	sysLangTemplate string
	// bootHTML 是首屏加载占位层（白屏时看不到反馈，用它解释加载状态）。
	bootHTML string
)

// init 里读嵌入资源，而不是在变量声明处直接调用 mustAssetString：
// 包级变量是跨文件按顺序初始化的，先初始化的变量若在失败路径里调用 logf，
// 而 log.go 的变量尚未初始化，可能踩到零值。init() 一定在所有包级变量之后执行。
func init() {
	compatScript = mustAssetString("assets/compat.js")
	injectTemplate = mustAssetString("assets/inject.js.tmpl")
	sysLangTemplate = mustAssetString("assets/syslang.js.tmpl")
	bootHTML = mustAssetString("assets/boot.html")
}

const (
	// updateCheckMarker 是 inject 模板里留给 update-check.js 的位置。
	updateCheckMarker = "/* __QB_UPDATE_CHECK__ */"
	// updateCheckFallbackJS 在文件缺失时顶上，保证注入的仍是合法 JS。
	updateCheckFallbackJS = "/* update-check.js not found */"

	// vuetorrentSettingsKey 是 VueTorrent 保存 WebUI 设置的 localStorage 键，
	// 系统语言脚本往里面写 language 字段（Python L241）。
	vuetorrentSettingsKey = "vuetorrent_webuiSettings"
	// sysLangMarkKey 记录「本脚本上一次写入的语言」，用于区分用户手选与脚本写入。
	sysLangMarkKey = "qb_syslang"
)

// 系统语言脚本的构建结果。core.go 里没有对应字段（只有 raw 值的缓存字段），
// 而构建只该发生一次，用 sync.Once 既保证唯一又免去额外的锁字段。
var (
	sysLangScriptOnce sync.Once
	sysLangScriptData []byte
)

// mustAssetString 读取嵌入资源。
//
// 嵌入文件在构建期就校验过，读失败实际不可能发生；仍然降级为空串并记日志，
// 避免因为一个资源缺失让整个模块在包初始化阶段 panic。
func mustAssetString(name string) string {
	b, err := assetsFS.ReadFile(name)
	if err != nil {
		logf("embed asset %s unreadable: %v", name, err)
		return ""
	}
	return string(b)
}

// injectScript 返回兼容性检测 + 前缀改写 + 首屏占位等脚本拼成的注入片段。
//
// 结果缓存：模板渲染和 update-check.js 读取都只做一次；该片段每处理一个
// HTML 响应就要用一次，重复渲染纯属浪费。
func (gw *Gateway) injectScript() []byte {
	gw.injectMu.Lock()
	defer gw.injectMu.Unlock()
	if gw.injectJS != nil {
		return gw.injectJS
	}
	if gw.updateJS == "" {
		gw.updateJS = readUpdateCheckJS()
	}

	// 架构/版本由平台注入，告诉前端「这是谁在跑」，与 Python L139-150 一致。
	arch := "amd64"
	if runtime.GOARCH == "arm64" {
		arch = "arm64"
	}
	// Python 用 os.environ.get("TRIM_APPVER", "0.0.0")：变量存在但为空时用空串，
	// 只有完全未设置才回落到 0.0.0，这里用 LookupEnv 保持同样语义。
	version, ok := os.LookupEnv("TRIM_APPVER")
	if !ok {
		version = "0.0.0"
	}

	rendered := renderInjectTemplate(injectTemplate, arch, version)
	rendered = bytes.ReplaceAll(rendered, []byte(updateCheckMarker), []byte(gw.updateJS))

	// picker.js 追加在注入模板之后：它自带 <script> 包裹，且在 iframe 判断之外，
	// 所以原生 WebUI 在独立标签页里也能拿到目录选择按钮（详见 picker.go）。
	out := make([]byte, 0, len(compatScript)+len(rendered)+len(pickerScript))
	out = append(out, compatScript...)
	out = append(out, rendered...)
	out = append(out, pickerScript...)
	gw.injectJS = out
	return out
}

// renderInjectTemplate 单次扫描渲染 inject 模板。
//
// 不能用 fmt.Sprintf：模板里除 4 个 %s 外还有 CSS 的 `50%%`，而 Sprintf 遇到
// 多余的参数会生成 %!(EXTRA ...)、遇到未知动词会写乱码，和 Python 的 % 运算符
// 语义并不一致（Python 里 %% 是转义）。这里只实现两条规则：
//
//	%% -> %
//	%s -> 依次取 arch、version、appPrefix、appPrefix
//
// 其余字节原样输出；参数用尽后残留的 %s 也原样保留，绝不 panic（请求路径红线）。
// 最后替换 {{PREFIX}}：它不是 % 占位符，Python 版是模板里预先写死的字面占位。
func renderInjectTemplate(tmpl, arch, version string) []byte {
	args := [...]string{arch, version, appPrefix, appPrefix}
	out := make([]byte, 0, len(tmpl)+2*len(appPrefix))
	next := 0
	for i := 0; i < len(tmpl); i++ {
		c := tmpl[i]
		if c != '%' || i+1 >= len(tmpl) {
			out = append(out, c)
			continue
		}
		switch tmpl[i+1] {
		case '%':
			out = append(out, '%')
			i++ // 吃掉第二个 %
		case 's':
			if next < len(args) {
				out = append(out, args[next]...)
				next++
			} else {
				out = append(out, "%s"...)
			}
			i++ // 吃掉 s
		default:
			// 未知动词按字面保留，避免把后面的脚本内容吃掉
			out = append(out, c)
		}
	}
	return bytes.ReplaceAll(out, []byte("{{PREFIX}}"), []byte(appPrefix))
}

// readUpdateCheckJS 读取 UI 目录下的 update-check.js（只在首次构建注入脚本时读）。
//
// 该文件随前端产物发布、不在二进制里：路径为可执行文件目录的 ../ui/update-check.js
// （Python 用脚本自身的 __file__ 定位，Go 用可执行文件路径等价替换）。
// 读不到时用占位注释，页面照常工作，只是检查更新按钮不生效。
func readUpdateCheckJS() string {
	exe, err := os.Executable()
	if err != nil {
		logf("locate executable for update-check.js failed: %v", err)
		return updateCheckFallbackJS
	}
	p := filepath.Join(filepath.Dir(exe), "..", "ui", "update-check.js")
	b, err := os.ReadFile(p)
	if err != nil {
		logf("read %s failed, update check disabled: %v", p, err)
		return updateCheckFallbackJS
	}
	return string(b)
}

// sysLangScript 返回首屏系统语言注入脚本（构建一次后复用）。
//
// 四个占位都按 JSON 字面量替换（等价 Python 的 json.dumps）：语言原始值来自
// 环境变量或后端 API，可能带引号/反斜杠，手工拼引号会直接破坏脚本语法。
func (gw *Gateway) sysLangScript() []byte {
	sysLangScriptOnce.Do(func() {
		raw := gw.rawSystemLanguage()

		// VueTorrent 2.x 支持的 locale（Python L243-246，顺序保持一致）
		locales := []string{
			"cs", "de", "en", "es", "fr", "hu", "it", "ja", "ko", "nl", "pl", "ru",
			"tr", "uk", "pt-BR", "ro-RO", "zh-Hans", "zh-Hant",
		}
		keyJSON := jsonStringLiteral(vuetorrentSettingsKey)
		markJSON := jsonStringLiteral(sysLangMarkKey)
		localesJSON, err := json.Marshal(locales)
		if err != nil {
			// []string 编码不会失败；退化为空数组，让脚本里的 mapLang 永远返回空
			localesJSON = []byte("[]")
		}
		rawJSON := jsonStringLiteral(raw)

		s := sysLangTemplate
		s = strings.Replace(s, "__KEY__", string(keyJSON), 1)
		s = strings.Replace(s, "__MARK__", string(markJSON), 1)
		s = strings.Replace(s, "__LOCALES__", string(localesJSON), 1)
		s = strings.Replace(s, "__RAW__", string(rawJSON), 1)
		sysLangScriptData = []byte(s)

		// 语言映射（zh-CN -> zh-Hans 等）由注入脚本自己完成，这里只记录原始值，
		// 方便排查「界面语言不对」时到底是宿主没给语言还是映射失败。
		logf("inject: system language raw=%q", raw)
	})
	return sysLangScriptData
}

// jsonStringLiteral 把字符串编码成 JSON 字面量（等价 Python json.dumps(str)）。
func jsonStringLiteral(s string) []byte {
	b, err := json.Marshal(s)
	if err != nil {
		// 字符串编码不会失败；退化为空串字面量，避免下发残缺脚本
		return []byte(`""`)
	}
	return b
}

// apiTokenTag 返回代理自有 /api 端点的调用凭证引导脚本。
//
// token 每次进程启动随机生成、随页面下发：攻击者能发起跨站 POST，但读不到
// 页面内容就取不到 token，从而挡掉 CSRF（Python L425-427）。
func (gw *Gateway) apiTokenTag() []byte {
	lit := jsonStringLiteral(gw.apiToken)
	out := make([]byte, 0, len(lit)+40)
	out = append(out, "<script>window.__qbtToken="...)
	out = append(out, lit...)
	out = append(out, ";</script>"...)
	return out
}

// rewriteHTML 注入脚本并改写 HTML 里的根相对路径（Python L1549-1563）。
//
// 顺序不能调整：先插 </head> 前的内容，再做属性路径改写，最后插 </body> 前的
// token 与占位层。Python 版就是这个顺序，而 boot.html 自己带 <script>，
// 若放到改写之前，脚本里的字符串也有被改写的风险。
func (gw *Gateway) rewriteHTML(data []byte) []byte {
	// 1) token + 系统语言脚本 + 兼容性/前缀改写脚本放在 </head> 之前。
	//
	// token 必须排在最前面：注入脚本一执行就会调用 /api/download-path 等自有端点，
	// 而这些端点要求 X-Qbt-Token。token 原来注入在 </body>，头部脚本执行时它还
	// 不存在，请求必然 403（页面不报错但拿不到下载目录/ACL 信息）。
	//
	// 系统语言脚本必须早于 VueTorrent 的 <script type="module"> 执行，首屏才是系统语言。
	head := []byte("</head>")
	headInjected := false
	if idx := bytes.Index(data, head); idx >= 0 {
		out := make([]byte, 0, len(data)+4096)
		out = append(out, data[:idx]...)
		out = append(out, gw.apiTokenTag()...)
		out = append(out, gw.sysLangScript()...)
		out = append(out, gw.injectScript()...)
		out = append(out, data[idx:]...)
		data = out
		headInjected = true
	}

	// 1b) 没有 </head> 的页面（qBittorrent 的 views/*.html 片段、极简页）：
	//     token 和注入脚本仍要落地，否则这些页面既没有目录选择器、调用自有
	//     API 也会 403。优先插到 <body ...> 之后，连 body 都没有就放最前面。
	if !headInjected {
		inject := make([]byte, 0, len(pickerScript)+1024)
		inject = append(inject, gw.apiTokenTag()...)
		inject = append(inject, gw.sysLangScript()...)
		inject = append(inject, gw.injectScript()...)
		if at := bodyOpenTagEnd(data); at >= 0 {
			out := make([]byte, 0, len(data)+len(inject))
			out = append(out, data[:at]...)
			out = append(out, inject...)
			out = append(out, data[at:]...)
			data = out
		} else {
			out := make([]byte, 0, len(data)+len(inject))
			out = append(out, inject...)
			out = append(out, data...)
			data = out
		}
	}

	// 2) 绝对路径改写：/foo -> /app/qbittorrent/foo
	data = rewriteHTMLAttrs(data)

	// 3) 首屏占位放在 </body> 之前；没有 </body>（片段/异常页面）就追加。
	//    占位层只对 VueTorrent 注入：它靠「#app 出现子节点」判定首屏就绪，而
	//    qBittorrent 原生 WebUI 的根节点是 #desktop、没有 #app —— 注入了就永远
	//    不会隐藏，表现为原生界面一直停在「正在加载」（被遮罩盖住）。
	tail := make([]byte, 0, len(bootHTML)+64)
	if bytes.Contains(data, []byte(`id="app"`)) {
		tail = append(tail, bootHTML...)
	}

	if idx := bytes.Index(data, []byte("</body>")); idx >= 0 {
		out := make([]byte, 0, len(data)+len(tail))
		out = append(out, data[:idx]...)
		out = append(out, tail...)
		out = append(out, data[idx:]...)
		return out
	}
	return append(data, tail...)
}

// bodyOpenTagEnd 返回 <body ...> 起始标签结束位置（'=' 之后的下一个字节下标）。
// 找不到返回 -1。大小写不敏感（qBittorrent 用 <body>，但不要假设）。
func bodyOpenTagEnd(data []byte) int {
	// 不做整页 ToLower：HTML 可能几百 KB，白拷一份不划算。
	idx := bytes.Index(data, []byte("<body"))
	if idx < 0 {
		idx = bytes.Index(data, []byte("<BODY"))
	}
	if idx < 0 {
		return -1
	}
	end := bytes.IndexByte(data[idx:], '>')
	if end < 0 {
		return -1
	}
	return idx + end + 1
}

// rewriteHTMLAttrs 把根相对路径改写成带应用前缀的路径。
//
// 对应 Python 的 _RE_HTML_ATTR = (src|href|action)=(["'])/(?!/?(?:app|cgi)/)，
// 替换为 \1=\2/app/qbittorrent/。RE2 没有前瞻，这里手写扫描：
// 命中「属性名 + 引号 + /」后，再看 '/' 之后是否已经是 app/ 或 cgi/ 前缀，
// 已带前缀的保持原样，避免出现 /app/qbittorrent/app/qbittorrent/... 的双前缀。
func rewriteHTMLAttrs(data []byte) []byte {
	prefix := []byte(appPrefix + "/")
	out := make([]byte, 0, len(data)+64)
	for i := 0; i < len(data); {
		// 首字节过滤：只有以 s/h/a 开头的属性才可能是 src/href/action
		nameLen := 0
		switch data[i] {
		case 's':
			if bytes.HasPrefix(data[i:], []byte("src=")) {
				nameLen = 4
			}
		case 'h':
			if bytes.HasPrefix(data[i:], []byte("href=")) {
				nameLen = 5
			}
		case 'a':
			if bytes.HasPrefix(data[i:], []byte("action=")) {
				nameLen = 7
			}
		}
		if nameLen == 0 {
			out = append(out, data[i])
			i++
			continue
		}
		q := i + nameLen
		if q+1 >= len(data) || (data[q] != '"' && data[q] != '\'') || data[q+1] != '/' {
			// 不是「=引号+根相对路径」的形式，逐字节前进继续找
			out = append(out, data[i])
			i++
			continue
		}
		if hasAppOrCGIPrefix(data[q+2:]) {
			out = append(out, data[i])
			i++
			continue
		}
		out = append(out, data[i:q+1]...) // 属性名 + '=' + 引号（不含被替换掉的 '/'）
		out = append(out, prefix...)      // /app/qbittorrent/
		i = q + 2                         // 匹配到 quote 后的那个 '/' 为止，后面继续逐字节拷贝
	}
	return out
}

// hasAppOrCGIPrefix 判断 '/' 之后的字节是否已带 app/ 或 cgi/ 前缀，
// 即 Python 前瞻 (?!/?(?:app|cgi)/) 的否定条件。
func hasAppOrCGIPrefix(rest []byte) bool {
	if len(rest) > 0 && rest[0] == '/' {
		rest = rest[1:] // 前瞻里的 /? 可选斜杠
	}
	return bytes.HasPrefix(rest, []byte("app/")) || bytes.HasPrefix(rest, []byte("cgi/"))
}
