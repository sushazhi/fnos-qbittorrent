package main

import (
	"os"
	"strings"
	"testing"
	"unicode/utf16"
)

// 本文件是「qBittorrent 契约」守卫：升级捆绑的 qbittorrent-nox 之后跑一次，
// 任何被改名/删除的偏好键都会在这里立刻暴露，而不是等到用户发现「设置存不住」。
//
// 用法（二进制不在仓库里，所以默认跳过）：
//
//	$env:QBITTORRENT_NOX_BIN = "..\.local-build\app\bin\qbittorrent-nox"
//	go test ./gateway -run TestQbtBinaryPreferenceKeys -v
//
// 为什么扫二进制而不是查文档：qBittorrent 对不认识的偏好键是「静默忽略并回
// 200」，只有把字符串表翻出来、确认名字真的在二进制里，才能证明它会被接受。
// 字符串在 Qt 里是 UTF-16（u"..."_s），少数是 ASCII，两种都要看。

// qbtPrefKeysWeWrite 是网关与配置兜底会写进 qBittorrent 的全部偏好键 / 配置键。
// 新增写入路径时务必同步登记，否则契约守卫覆盖不到。
var qbtPrefKeysWeWrite = []string{
	// WebUI JSON 偏好键（setPreferences / preferences）
	"save_path",
	"temp_path",
	"torrent_files_backup_dir",
	"torrent_files_backup_enabled",
	"torrent_files_finished_backup_dir",
	"torrent_files_finished_backup_dir_enabled",
	// qBittorrent.conf 键（QSettings 用 / 分隔分组）
	"Session/DefaultSavePath",
	"Session/TempPath",
	"Session/TorrentBackupDirectory",
	"Session/TorrentBackupEnabled",
	"Session/FinishedTorrentBackupDirectory",
	"Session/FinishedTorrentBackupDirectoryEnabled",
	"WebUI/APIKey",
	"WebUI/LocalHostAuth",
	"WebUI/Port",
	"WebUI/Username",
	"WebUI/Password_PBKDF2",
}

func TestQbtBinaryPreferenceKeys(t *testing.T) {
	bin := os.Getenv("QBITTORRENT_NOX_BIN")
	if bin == "" {
		t.Skip("未设置 QBITTORRENT_NOX_BIN，跳过 qBittorrent 契约检查")
	}
	raw, err := os.ReadFile(bin)
	if err != nil {
		t.Fatalf("读二进制失败: %v", err)
	}
	ascii := string(raw)
	wide := utf16String(raw)
	for _, key := range qbtPrefKeysWeWrite {
		if strings.Contains(ascii, key) || strings.Contains(wide, key) {
			continue
		}
		t.Errorf("捆绑的 qBittorrent 里没有 %q：它已被改名或删除，"+
			"写入会被静默忽略（HTTP 200 但不生效）。请先确认新名字，再更新网关的别名表。", key)
	}
}

// utf16String 把二进制按 UTF-16LE 解出可搜索的文本（Qt 的 QString 字面量）。
func utf16String(raw []byte) string {
	units := make([]uint16, 0, len(raw)/2)
	for i := 0; i+1 < len(raw); i += 2 {
		units = append(units, uint16(raw[i])|uint16(raw[i+1])<<8)
	}
	return string(utf16.Decode(units))
}
