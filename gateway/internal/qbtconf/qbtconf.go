// Package qbtconf 负责从 qBittorrent.conf 文本里解析 Web API Key。
//
// qBittorrent 5.x 把键写在 [WebUI] 段内且不带前缀（APIKey=xxx），旧版本与
// 安装脚本写过 WebUI\APIKey= 的形式，两种都必须认：只认其中一种会读不到
// 真实 Key，鉴权恒失败，对外表现为 401。
package qbtconf

import (
	"regexp"
	"strings"
)

var (
	// [WebUI] 段内的裸键：WebAPIKey= / APIKey=
	reSectionAPIKey = regexp.MustCompile(`(?m)^[ \t]*(?:WebAPIKey|APIKey)=(.+)$`)
	// 历史写法：WebUI\WebAPIKey= / WebUI\APIKey=
	reLegacyAPIKey = regexp.MustCompile(`(?m)^[ \t]*WebUI\\(?:WebAPIKey|APIKey)=(.+)$`)
)

// ParseAPIKey 从配置文本解析 Web API Key；解析不到返回空串。
func ParseAPIKey(text string) string {
	text = normalizeNewlines(text)
	if body, ok := webUISection(text); ok {
		if m := reSectionAPIKey.FindStringSubmatch(body); m != nil {
			return strings.TrimSpace(m[1])
		}
	}
	if m := reLegacyAPIKey.FindStringSubmatch(text); m != nil {
		return strings.TrimSpace(m[1])
	}
	return ""
}

// webUISection 返回 [WebUI] 段的段体（不含段头，止于下一个以 '[' 开头的行）。
//
// 手写扫描而不是正则：Go 的 RE2 不支持 `(?=^\[|\Z)` 这类前瞻断言，
// 而 Python 版正是用前瞻切出段体的。
func webUISection(text string) (string, bool) {
	start := -1
	for pos := 0; pos <= len(text); {
		line := text[pos:]
		next := -1
		if i := strings.IndexByte(line, '\n'); i >= 0 {
			line = line[:i]
			next = pos + i + 1
		}
		if start < 0 {
			if isWebUIHeader(line) {
				if next < 0 {
					// 段头就是最后一行：段体为空
					return "", true
				}
				start = next
			}
		} else if strings.HasPrefix(line, "[") {
			return text[start:pos], true
		}
		if next < 0 {
			break
		}
		pos = next
	}
	if start >= 0 {
		return text[start:], true
	}
	return "", false
}

// isWebUIHeader 判断一行是否为 [WebUI] 段头（允许行尾空格/制表符）。
func isWebUIHeader(line string) bool {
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

// normalizeNewlines 把 CRLF/CR 归一成 LF。
//
// 按行匹配的正则里 `^` 只认 `\n`：Windows 下写过配置的机器若保留 `\r`，
// 段头与键都会失配（表现为明明有 Key 却一直 401）。
func normalizeNewlines(s string) string {
	if !strings.ContainsRune(s, '\r') {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}
