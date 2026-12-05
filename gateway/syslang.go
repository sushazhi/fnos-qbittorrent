package main

import (
	"encoding/json"
	"os"
	"strings"
)

// ---------------------------------------------------------------------------
// 系统语言解析（TRIM_SYS_LANGUAGE 环境变量 → fnOS 开放 API）
// ---------------------------------------------------------------------------
// 语言值有两个用途：
//  1. 注入脚本把 fnOS 宿主语言写进 VueTorrent 的持久化设置（首屏即系统语言）；
//  2. trim.file.convertPath 的 language 参数（语义路径按系统语言显示）。
// 环境变量优先是因为它同步可用、不产生 socket 往返；开放 API 只是兜底。

// rawSystemLanguage 返回系统语言的原始值。
//
// 缓存策略与 Python 版一致：开放 API 的结果（含失败/空串）只查一次并缓存在
// gw.sysLangRaw，避免每个请求都做一次 Unix socket 往返。环境变量不进缓存——
// 它在进程生命周期内不会变化，读一次字符串比加锁便宜，也与 Python 行为一致。
//
// 注意：查询期间持有 sysLangMu。首次请求会因此阻塞最多 5s（trim 调用超时），
// 换来的是绝不重复查询；Python 版靠模块级缓存达到同样效果。
func (gw *Gateway) rawSystemLanguage() string {
	if v := strings.TrimSpace(os.Getenv("TRIM_SYS_LANGUAGE")); v != "" {
		return v
	}
	gw.sysLangMu.Lock()
	defer gw.sysLangMu.Unlock()
	if gw.sysLangDone {
		return gw.sysLangRaw
	}
	gw.sysLangDone = true
	val := ""
	if gw.trim != nil {
		raw, err := gw.trim.Call("trim.system.getPlatformConfig", nil)
		if err != nil {
			logf("读取 fnOS 系统语言失败（降级为空）: %v", err)
		} else if len(raw) > 0 {
			var data struct {
				SystemLanguage string `json:"systemLanguage"`
			}
			if err := json.Unmarshal(raw, &data); err != nil {
				logf("解析 fnOS systemLanguage 失败（降级为空）: %v", err)
			} else {
				val = strings.TrimSpace(data.SystemLanguage)
			}
		}
	}
	gw.sysLangRaw = val
	logf("fnOS API systemLanguage: %q", val)
	return val
}

// normalizeLangTag 把 POSIX 风格的语言标签归一成开放 API 期望的形式。
// 例：zh_CN.UTF-8 → zh-CN，zh_hant_TW → zh-Hant-TW，C/POSIX → 空串。
// 规则：去掉 .codeset，下划线换连字符；首段小写；两字母段当地区码大写，
// 四字母段当脚本码用 title 形式（Hant）。
func (gw *Gateway) normalizeLangTag(raw string) string {
	s := strings.TrimSpace(raw)
	if i := strings.Index(s, "."); i >= 0 {
		s = s[:i]
	}
	s = strings.ReplaceAll(s, "_", "-")
	if s == "" || s == "C" || s == "POSIX" {
		return ""
	}
	parts := make([]string, 0, 3)
	for _, p := range strings.Split(s, "-") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	out := make([]string, 0, len(parts))
	out = append(out, strings.ToLower(parts[0]))
	for _, p := range parts[1:] {
		if len(p) == 2 {
			out = append(out, strings.ToUpper(p))
			continue
		}
		out = append(out, titleSegment(p))
	}
	return strings.Join(out, "-")
}

// titleSegment 模拟 Python str.title() 的单段行为：首字母大写、其余小写。
// fnOS 的语言标签都是 ASCII，因此按字节处理；非 ASCII 字节原样保留（降级），
// 不为了极端输入引入 rune 扫描的复杂度。
func titleSegment(p string) string {
	b := []byte(p)
	for i := 0; i < len(b); i++ {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	if len(b) > 0 && b[0] >= 'a' && b[0] <= 'z' {
		b[0] -= 'a' - 'A'
	}
	return string(b)
}
