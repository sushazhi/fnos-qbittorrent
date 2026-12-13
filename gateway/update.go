package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// 对外结构（JSON 字段名必须与前端 update-check.js 对齐，不可改）
// ---------------------------------------------------------------------------

// UpdateStatus 是 /api/update/status 的载荷主体。
// 除 updating/progress/message 外都用 omitempty：Python 版的状态字典是「走到哪
// 一步才补哪个字段」，未开始的更新不该冒出空的 latestVersion/downloadUrl。
type UpdateStatus struct {
	Updating      bool   `json:"updating"`
	Progress      int    `json:"progress"`
	Message       string `json:"message"`
	LatestVersion string `json:"latestVersion,omitempty"`
	FpkFilename   string `json:"fpkFilename,omitempty"`
	DownloadURL   string `json:"downloadUrl,omitempty"`
	ReleaseURL    string `json:"releaseUrl,omitempty"`
}

// UpdateCheckResult 是 /api/update/check 的载荷。
type UpdateCheckResult struct {
	Success        bool   `json:"success"`
	CurrentVersion string `json:"currentVersion"`
	LatestVersion  string `json:"latestVersion"`
	HasUpdate      bool   `json:"hasUpdate"`
	Changelog      string `json:"changelog"`
	PublishedAt    string `json:"publishedAt"`
	ReleaseURL     string `json:"releaseUrl"`
	FpkURL         string `json:"fpkUrl"`
	Arch           string `json:"arch"`
	Message        string `json:"message"`
}

// updateInfo 是 GitHub release 信息的内部结构，不直接对外序列化。
type updateInfo struct {
	version     string
	changelog   string
	publishedAt string
	releaseURL  string
	fpkURL      string
	fpkSize     int64
}

var (
	// errUpdateBusy / errNoPackage 让 handleAPI 能把不同失败映射成 409/400/500，
	// 而不是把所有错误都压成 500。
	errUpdateBusy = errors.New("正在更新中，请稍候")
	errNoPackage  = errors.New("未找到更新包")
)

// appName 是包标识（manifest 的 appname），与网关路径前缀 appPrefix 的末段一致。
//
// 发布资产名是 <appname>-<版本>-<架构>.fpk，CI 直接取 manifest 的 appname 拼出来。
// 以前这里写死 "qbittorrent"：appname 改成 qBittorrent-VueTorrent 之后，
// 「找更新包资产」与「从资产名提取版本号」两处匹配全部静默失效 ——
// 表现是应用内永远检测不到更新包（或更新因版本不一致被误判失败）。
// 现在统一从 appPrefix 推导，改名只需要改 core.go 一处。
var appName = path.Base(appPrefix)

// reFpkVersion 从更新包文件名里提取版本号（<包名>-<版本>-<架构>.fpk）。
//
// 不写死包名：资产名里的包名部分是 appname，改名后写死的前缀会匹配不上。
// 末尾的 -N 是打包修订号，必须一起取到：只取点分段会把 5.3.1-1 误判成 5.3.1。
var reFpkVersion = regexp.MustCompile(`-(\d[\d.]*(?:-\d+)?)-(?:amd64|arm64)\.fpk$`)

// fpkAssetMatches 判断某个 GitHub 资产是不是「本应用的指定架构更新包」。
//
// 同一个 release 里可能还挂着别的产物（旧包名的包、调试包），装错包比不更新更糟，
// 所以两边都要收紧：文件名前缀必须是本应用的 appname，后缀必须是 -<arch>.fpk。
// 大小写按不敏感比较，GitHub 资产名大小写由上传方决定。
func fpkAssetMatches(name, arch, app string) bool {
	lower := strings.ToLower(name)
	if app == "" || arch == "" {
		return false
	}
	return strings.HasPrefix(lower, strings.ToLower(app)+"-") &&
		strings.HasSuffix(lower, "-"+strings.ToLower(arch)+".fpk")
}

// ---------------------------------------------------------------------------
// Updater
// ---------------------------------------------------------------------------

// Updater 管理版本检查与更新包下载状态。
//
// 锁的划分与 Python 版一一对应：
//   - updateLock（这里叫 installMu）：串行化「检查是否在更新 → 置位」，
//     保证并发 install 请求只有一个真正开始下载；
//   - statusMu：状态读写，绝不在网络/下载期间长时间持有，否则 /api/update/status
//     轮询会被下载卡住；
//   - cacheMu：/api/update/check 的 300s 缓存。
type Updater struct {
	gw *Gateway

	installMu  sync.Mutex
	installing bool

	statusMu sync.Mutex
	status   UpdateStatus

	cacheMu  sync.Mutex
	cacheExp time.Time
	cacheVal *UpdateCheckResult
}

func newUpdater(gw *Gateway) *Updater {
	return &Updater{gw: gw}
}

// Status 返回当前更新状态快照（调用方拿到的是副本，可自由序列化）。
func (u *Updater) Status() UpdateStatus {
	u.statusMu.Lock()
	defer u.statusMu.Unlock()
	return u.status
}

// setStatus 在锁内改一个字段，避免下载 goroutine 与状态查询相互撕裂。
func (u *Updater) setStatus(fn func(*UpdateStatus)) {
	u.statusMu.Lock()
	defer u.statusMu.Unlock()
	fn(&u.status)
}

// Check 查询最新版本，结果缓存 300s（前端会轮询，且 GitHub 未认证有配额限制）。
func (u *Updater) Check() (*UpdateCheckResult, error) {
	u.cacheMu.Lock()
	if u.cacheVal != nil && time.Now().Before(u.cacheExp) {
		cached := *u.cacheVal
		u.cacheMu.Unlock()
		return &cached, nil
	}
	u.cacheMu.Unlock()

	info, err := fetchLatestVersion()
	if err != nil {
		return nil, err
	}
	cur := u.currentVersion()
	hasUpdate := compareVersion(cur, info.version) > 0
	message := "已是最新版本"
	if hasUpdate {
		message = "发现新版本"
	}
	res := &UpdateCheckResult{
		Success:        true,
		CurrentVersion: cur,
		LatestVersion:  info.version,
		HasUpdate:      hasUpdate,
		Changelog:      info.changelog,
		PublishedAt:    info.publishedAt,
		ReleaseURL:     info.releaseURL,
		FpkURL:         info.fpkURL,
		Arch:           updateArch(),
		Message:        message,
	}
	u.cacheMu.Lock()
	u.cacheVal = res
	u.cacheExp = time.Now().Add(300 * time.Second)
	u.cacheMu.Unlock()
	out := *res
	return &out, nil
}

// StartInstall 校验并启动后台下载。
//
// 返回 errUpdateBusy / errNoPackage 以便 handleAPI 映射 409/400，其余错误是 500。
// 注意这里同步做 GitHub 请求（与 Python 一致：请求失败不置 updating，避免卡死），
// 因此持有 installMu 直到状态置位完成；状态查询走 statusMu，不会被阻塞。
func (u *Updater) StartInstall() error {
	u.installMu.Lock()
	if u.installing {
		u.installMu.Unlock()
		return errUpdateBusy
	}
	u.installing = true
	info, err := fetchLatestVersion()
	if err != nil {
		u.installing = false
		u.installMu.Unlock()
		return err
	}
	if info.fpkURL == "" {
		u.installing = false
		u.installMu.Unlock()
		return errNoPackage
	}
	u.setStatus(func(s *UpdateStatus) {
		s.Updating = true
		s.Progress = 0
		s.Message = "准备更新..."
		s.LatestVersion = info.version
		s.FpkFilename = lastPathSegment(info.fpkURL)
	})
	// 先放锁再起 goroutine：performUpdate 收尾时要拿同一把锁清 installing。
	u.installMu.Unlock()
	go u.performUpdate(info)
	return nil
}

// PackagePath 返回更新包的落盘路径（文件名带 pid，多次点击不会互相覆盖）。
func (u *Updater) PackagePath() string {
	return filepath.Join(u.updateDir(), fmt.Sprintf("%s-update-%d.fpk", appName, os.Getpid()))
}

// PackageName 返回下载时使用的文件名（优先用 GitHub 资产名）。
func (u *Updater) PackageName() string {
	u.statusMu.Lock()
	name := u.status.FpkFilename
	version := u.status.LatestVersion
	u.statusMu.Unlock()
	if name != "" {
		return name
	}
	if version == "" {
		version = u.currentVersion()
	}
	return appName + "-" + version + ".fpk"
}

// performUpdate 是后台更新流程：按「直连 → 各加速源」顺序下载，逐个校验。
func (u *Updater) performUpdate(info updateInfo) {
	// 无论成功失败都要复位：否则「正在更新中」会永久卡住后续 install 请求
	defer func() {
		u.setStatus(func(s *UpdateStatus) { s.Updating = false })
		u.installMu.Lock()
		u.installing = false
		u.installMu.Unlock()
	}()

	fpkURL := info.fpkURL
	fpkPath := u.PackagePath()

	// URL 里的版本号与 API 返回值必须一致：加速源可能缓存旧包，
	// 装错版本比不更新更糟，直接失败。
	if m := reFpkVersion.FindStringSubmatch(lastPathSegment(fpkURL)); m != nil && m[1] != info.version {
		u.markFailed(info.releaseURL, fmt.Sprintf("版本信息不一致: API 返回 %s, 更新包 URL 指向 %s", info.version, m[1]))
		return
	}

	u.setStatus(func(s *UpdateStatus) {
		s.Message = "正在准备更新..."
		s.Progress = 5
	})

	urls := make([]string, 0, len(updateMirrors)+1)
	urls = append(urls, fpkURL)
	for _, mirror := range updateMirrors {
		urls = append(urls, mirror+fpkURL)
	}

	sourceLabel := ""
	lastError := ""
	success := false
	for idx, downloadURL := range urls {
		// 首包/连接超时：直连用短超时快速判定被墙，加速源给常规值
		probeTimeout := 30 * time.Second
		if idx == 0 {
			sourceLabel = "直连 GitHub"
			u.setStatus(func(s *UpdateStatus) { s.Message = "正在直连下载更新包..." })
			probeTimeout = directProbeTimeout
		} else {
			label := fmt.Sprintf("加速源 %d/%d（%s）", idx, len(updateMirrors), mirrorHostName(updateMirrors[idx-1]))
			sourceLabel = label
			msg := "直连不可用，切换到" + label + "..."
			u.setStatus(func(s *UpdateStatus) { s.Message = msg })
		}
		u.setStatus(func(s *UpdateStatus) { s.Progress = 10 })

		ok, errText := u.downloadFPK(downloadURL, fpkPath, sourceLabel, probeTimeout)
		if !ok {
			lastError = sourceLabel + " 失败：" + errText
			continue
		}
		// 下载已结束但校验还要几秒，先给明确文案，否则界面像卡在下载百分比上
		u.setStatus(func(s *UpdateStatus) { s.Message = "下载完成，正在校验更新包完整性..." })
		if valid, reason := validateFPK(fpkPath); !valid {
			lastError = "文件校验失败: " + reason
			_ = os.Remove(fpkPath)
			continue
		}
		if info.fpkSize > 0 {
			st, statErr := os.Stat(fpkPath)
			if statErr != nil || st.Size() != info.fpkSize {
				actual := int64(0)
				if st != nil {
					actual = st.Size()
				}
				lastError = fmt.Sprintf("文件大小不匹配: 期望 %d 字节, 实际 %d 字节", info.fpkSize, actual)
				_ = os.Remove(fpkPath)
				continue
			}
		}
		success = true
		break
	}

	if !success {
		// 所有源都失败：给出可操作的降级路径，而不是只说「下载失败」
		release := info.releaseURL
		if release == "" {
			release = "https://github.com/" + updateRepo + "/releases/latest"
		}
		reason := lastError
		if reason == "" {
			reason = "下载失败"
		}
		u.markFailed(info.releaseURL, fmt.Sprintf(
			"%s。请前往 %s 手动下载 fpk 后，在 应用中心 → 手动安装 上传", reason, release))
		return
	}

	u.setStatus(func(s *UpdateStatus) {
		s.Message = fmt.Sprintf("已通过「%s」下载完成！请点击下方按钮下载 fpk，然后前往 应用中心 → 手动安装 上传", sourceLabel)
		s.Progress = 100
		s.Updating = false
		s.DownloadURL = appPrefix + "/api/update/download"
	})
}

// markFailed 统一写失败状态（文案前缀与 Python 的 except 分支一致）。
func (u *Updater) markFailed(releaseURL, reason string) {
	u.setStatus(func(s *UpdateStatus) {
		s.Message = "更新失败: " + reason
		s.Progress = 0
		s.Updating = false
		s.ReleaseURL = releaseURL
	})
}

// ---------------------------------------------------------------------------
// 下载
// ---------------------------------------------------------------------------

// downloadFPK 把更新包下载到 dest：先写 dest+".part"，成功后再 os.Rename 落盘，
// 这样 /api/update/download 永远不会把半截文件当成品发出去。
//
// 两个超时都必须有：
//   - probeTimeout 同时约束「建立连接」和「首包/读空闲」，让被墙的直连快速失败切源
//     （旧实现放最后或白等 120s 都是这个原因）；
//   - totalDownloadTimeout 约束整段下载，避免极慢连接长期占着后台 goroutine。
//
// Go 的 http.Client 没有「单次读取超时」，因此用一个可重置的定时器在无数据时取消
// 整个请求，再按「是否已收到首包 / 已耗时」区分超时类型，文案与 Python 对齐。
func (u *Updater) downloadFPK(rawURL, dest, sourceLabel string, probeTimeout time.Duration) (bool, string) {
	tmp := dest + ".part"
	_ = os.Remove(tmp)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idleTimer := time.AfterFunc(probeTimeout, cancel)
	defer idleTimer.Stop()
	totalTimer := time.AfterFunc(totalDownloadTimeout, cancel)
	defer totalTimer.Stop()

	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: probeTimeout}).DialContext,
		TLSHandshakeTimeout:   probeTimeout,
		ResponseHeaderTimeout: probeTimeout,
		DisableKeepAlives:     true,
		DisableCompression:    true,
	}
	// 必须跟随 3xx：GitHub 的 browser_download_url 与各加速源都是重定向到 CDN
	client := &http.Client{Transport: transport}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return false, "连接失败: " + err.Error()
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")

	resp, err := client.Do(req)
	if err != nil {
		return false, classifyNetError(err, probeTimeout)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Sprintf("服务器返回 HTTP %d", resp.StatusCode)
	}
	total := resp.ContentLength
	if total > fpkMaxSize {
		return false, fmt.Sprintf("文件过大 (%.1fMB > %.1fMB)",
			float64(total)/(1<<20), float64(fpkMaxSize)/(1<<20))
	}
	if total < 0 {
		// 服务端没给 Content-Length（chunked）：按 Python 的 0 处理，只显示已下载量
		total = 0
	}

	f, err := os.Create(tmp)
	if err != nil {
		return false, "下载中断: " + err.Error()
	}
	abort := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}

	var downloaded int64
	var firstByteAt time.Time
	start := time.Now()
	buf := make([]byte, 64<<10)
	probeSecs := int(probeTimeout / time.Second)

	for {
		elapsed := time.Since(start)
		if elapsed > totalDownloadTimeout {
			abort()
			return false, fmt.Sprintf("下载超时 (已耗时 %ds，超过限制 %ds)",
				int(elapsed.Seconds()), int(totalDownloadTimeout.Seconds()))
		}
		if firstByteAt.IsZero() && elapsed > probeTimeout {
			abort()
			return false, fmt.Sprintf("首包超时 (%ds 内无数据)", probeSecs)
		}
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if firstByteAt.IsZero() {
				firstByteAt = time.Now()
			}
			// 首包已到说明线路可用，把空闲超时放宽到常规读超时，
			// 避免慢速大文件在两次 recv 之间被误杀
			idleTimer.Reset(30 * time.Second)
			if _, werr := f.Write(buf[:n]); werr != nil {
				abort()
				return false, "下载中断: " + werr.Error()
			}
			downloaded += int64(n)
			if downloaded > fpkMaxSize {
				abort()
				return false, "下载内容超过大小限制"
			}
			if total > 0 {
				u.setStatus(func(s *UpdateStatus) {
					s.Progress = 10 + int(float64(downloaded)/float64(total)*50)
					s.Message = fmt.Sprintf("%s：正在下载 %.1fMB/%.1fMB", sourceLabelOr(sourceLabel),
						float64(downloaded)/(1<<20), float64(total)/(1<<20))
				})
			} else {
				u.setStatus(func(s *UpdateStatus) {
					s.Message = fmt.Sprintf("%s：正在下载 %.1fMB", sourceLabelOr(sourceLabel),
						float64(downloaded)/(1<<20))
				})
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			abort()
			return false, u.downloadErrText(readErr, start, firstByteAt, probeTimeout)
		}
	}

	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return false, "下载中断: " + err.Error()
	}
	if downloaded == 0 {
		_ = os.Remove(tmp)
		return false, "下载文件为空"
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return false, "下载中断: " + err.Error()
	}
	return true, ""
}

// downloadErrText 把下载中的读错误翻译成可读原因（区分首包超时/总超时/中断）。
func (u *Updater) downloadErrText(err error, start time.Time, firstByteAt time.Time, probeTimeout time.Duration) string {
	elapsed := time.Since(start)
	if firstByteAt.IsZero() && elapsed >= probeTimeout {
		return fmt.Sprintf("首包超时 (%ds 内无数据)", int(probeTimeout/time.Second))
	}
	if elapsed >= totalDownloadTimeout {
		return fmt.Sprintf("下载超时 (已耗时 %ds，超过限制 %ds)",
			int(elapsed.Seconds()), int(totalDownloadTimeout.Seconds()))
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return fmt.Sprintf("连接超时 (%ds)", int(probeTimeout/time.Second))
		}
		// 空闲定时器取消了请求：说明 30s 内没有任何数据
		return "下载中断: 读取超时 (30s 内无数据)"
	}
	return "下载中断: " + err.Error()
}

// classifyNetError 把连接阶段错误翻译成可读原因（文案对齐 Python 的分支）：
// 超时 → 连接超时；传输层失败 → 网络错误；其余 → 连接失败。
func classifyNetError(err error, probeTimeout time.Duration) string {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return fmt.Sprintf("连接超时 (%ds)", int(probeTimeout/time.Second))
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return fmt.Sprintf("连接超时 (%ds)", int(probeTimeout/time.Second))
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return "网络错误: " + ue.Err.Error()
	}
	return "连接失败: " + err.Error()
}

func sourceLabelOr(label string) string {
	if label != "" {
		return label
	}
	return "下载中"
}

// ---------------------------------------------------------------------------
// 校验
// ---------------------------------------------------------------------------

// validateFPK 真正打开一次压缩包并确认内含 manifest（fnOS 包必需）。
//
// 只比对魔数不够：错误页/镜像返回的 HTML 可能被截断成看似合法的头，或者包本身
// 已损坏。这里 fail closed，坏包不交给安装器。
//
// 与 Python 的差异：zip 分支不额外做 CRC 全量校验（testzip），只按目录确认
// manifest 是否存在——CRC 校验要整包解压，对 100MB 更新的收益不抵代价，而
// 大小一致性由调用方与 GitHub API 返回值比对。
func validateFPK(fpkPath string) (bool, string) {
	f, err := os.Open(fpkPath)
	if err != nil {
		return false, "无法解析更新包: " + err.Error()
	}
	head := make([]byte, 4)
	n, readErr := io.ReadFull(f, head)
	_ = f.Close()
	if readErr != nil && n == 0 {
		return false, "无法解析更新包: " + readErr.Error()
	}
	head = head[:n]

	if bytes.HasPrefix(head, []byte{0x1f, 0x8b}) {
		gzFile, err := os.Open(fpkPath)
		if err != nil {
			return false, "无法解析更新包: " + err.Error()
		}
		defer gzFile.Close()
		gz, err := gzip.NewReader(gzFile)
		if err != nil {
			return false, "无法解析更新包: " + err.Error()
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		found := false
		// 与 Python 一样只看前 5000 个条目，避免恶意/异常大包拖住请求
		for i := 0; i < 5000; i++ {
			hdr, err := tr.Next()
			if err != nil {
				if err == io.EOF {
					break
				}
				return false, "无法解析更新包: " + err.Error()
			}
			if path.Base(hdr.Name) == "manifest" {
				found = true
				break
			}
		}
		if !found {
			return false, "压缩包内缺少 manifest，可能不是有效的 fpk"
		}
		return true, ""
	}

	if bytes.HasPrefix(head, []byte("PK\x03\x04")) {
		zr, err := zip.OpenReader(fpkPath)
		if err != nil {
			return false, "无法解析更新包: " + err.Error()
		}
		defer zr.Close()
		for _, zf := range zr.File {
			if path.Base(zf.Name) == "manifest" {
				return true, ""
			}
		}
		return false, "压缩包内缺少 manifest，可能不是有效的 fpk"
	}

	return false, fmt.Sprintf("内容异常 (%q)", head)
}

// ---------------------------------------------------------------------------
// 版本 / GitHub / 目录
// ---------------------------------------------------------------------------

// compareVersion 比较两个应用版本号，返回值语义与 Python 版一致：
// 1 表示 v2 比 v1 新，-1 表示更旧，0 表示相同。
//
// 版本形态是 x.y.z 或 x.y.z-N（N 为打包修订号）。fnOS 应用中心的判定规则是：
// 点分段按数值比较（缺位补 0），点分段全部相同后再比 -N（N 默认 0）。因此
// 5.3.1-2 > 5.3.1-1、5.3.1-10 > 5.3.1-9；而 5.3.1-9 < 5.3.1.1 —— 四段的历史
// 版本点分段更大，-N 只在同一版本线内生效。
//
// 历史四段 5.3.1.0 不需要额外归一化：它的第 4 段是 0，补零比较后等价于 5.3.1-0，
// 自然小于 5.3.1-2（见 TestCompareVersion）。真正看不到更新的是**已经装在用户机器上
// 的旧包**——那版比较器只比到较短的一侧、四段对三段直接判「更旧」，代码不在本仓库
// 可改范围，只能让这批用户手动安装一次。
//
// 非数字点分段或 -N 不是纯数字时按 0 处理：Python 会抛 ValueError 让接口 500，
// 这里选择降级，保证版本号里混入异常后缀时仍能给出结果。
func compareVersion(v1, v2 string) int {
	p1, r1 := splitVersion(v1)
	p2, r2 := splitVersion(v2)
	n := len(p1)
	if len(p2) > n {
		n = len(p2)
	}
	for i := 0; i < n; i++ {
		a, b := 0, 0
		if i < len(p1) {
			a = p1[i]
		}
		if i < len(p2) {
			b = p2[i]
		}
		if b > a {
			return 1
		}
		if b < a {
			return -1
		}
	}
	if r2 > r1 {
		return 1
	}
	if r2 < r1 {
		return -1
	}
	return 0
}

// splitVersion 把 "5.3.1-2" 拆成点分段 [5,3,1] 与修订号 2；没有 -N 时修订号为 0。
func splitVersion(v string) ([]int, int) {
	v = strings.TrimSpace(v)
	rev := 0
	if i := strings.IndexByte(v, '-'); i >= 0 {
		if n, err := strconv.Atoi(strings.TrimSpace(v[i+1:])); err == nil {
			rev = n
		}
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			n = 0
		}
		out = append(out, n)
	}
	return out, rev
}

// updateArch 决定挑哪个架构的 fpk；fnOS 上只可能是 amd64/arm64。
func updateArch() string {
	if runtime.GOARCH == "arm64" {
		return "arm64"
	}
	return "amd64"
}

// fetchLatestVersion 拉取 GitHub 最新 release，并挑出当前架构的 fpk 资产。
func fetchLatestVersion() (updateInfo, error) {
	var info updateInfo
	reqURL := updateAPI + "/repos/" + updateRepo + "/releases/latest"
	req, err := http.NewRequest(http.MethodGet, reqURL, nil)
	if err != nil {
		return info, err
	}
	req.Header.Set("User-Agent", "fnos-qbittorrent-updater")
	req.Header.Set("Accept", "application/vnd.github.v3+json")
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return info, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return info, fmt.Errorf("GitHub API 返回 HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return info, err
	}
	var data struct {
		TagName     string `json:"tag_name"`
		Body        string `json:"body"`
		PublishedAt string `json:"published_at"`
		HTMLURL     string `json:"html_url"`
		Assets      []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
			Size               int64  `json:"size"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return info, fmt.Errorf("解析 GitHub 响应失败: %w", err)
	}
	info.version = strings.TrimLeft(data.TagName, "v")
	info.changelog = data.Body
	info.publishedAt = data.PublishedAt
	info.releaseURL = data.HTMLURL

	idx := -1
	for i, a := range data.Assets {
		if fpkAssetMatches(a.Name, updateArch(), appName) {
			idx = i
			break
		}
	}
	if idx < 0 {
		// 架构专属包缺失时退而求其次：取第一个属于本应用的 .fpk。
		// 这里仍要求文件名前缀是本应用的 appname：同一个 release 可能挂着
		// 签名包/调试包/旧包名的包，装错包比不更新更糟。
		lowerPrefix := strings.ToLower(appName) + "-"
		for i, a := range data.Assets {
			lower := strings.ToLower(a.Name)
			if strings.HasSuffix(lower, ".fpk") && strings.HasPrefix(lower, lowerPrefix) {
				idx = i
				break
			}
		}
	}
	if idx >= 0 {
		info.fpkURL = data.Assets[idx].BrowserDownloadURL
		info.fpkSize = data.Assets[idx].Size
	}
	return info, nil
}

// currentVersion 读取当前安装版本：fnOS manifest 的 version= 优先，
// 最后回退 TRIM_APPVER 环境变量（与 Python 的多路径探测一致）。
func (u *Updater) currentVersion() string {
	paths := make([]string, 0, 3)
	if dest := os.Getenv("TRIM_APPDEST"); dest != "" {
		paths = append(paths, filepath.Join(dest, "manifest"))
	}
	if u.gw != nil && u.gw.configPath != "" {
		paths = append(paths, filepath.Join(filepath.Dir(u.gw.configPath), "..", "manifest"))
	}
	// 生命周期目录按 appname 推导，不再写死旧包名 qbittorrent：
	// appname 改名后旧路径不存在，这一路兜底会静默失效，只剩 TRIM_APPVER 可用。
	paths = append(paths, filepath.Join("/var/apps", path.Base(appPrefix), "manifest"))
	for _, p := range paths {
		if v, ok := readManifestVersion(p); ok {
			return v
		}
	}
	if v := os.Getenv("TRIM_APPVER"); v != "" {
		return v
	}
	return "0.0.0"
}

// readManifestVersion 从 fnOS manifest（key=value 行）里取 version。
func readManifestVersion(manifestPath string) (string, bool) {
	text, err := os.ReadFile(manifestPath)
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(text), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "version") {
			continue
		}
		_, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		return strings.TrimSpace(v), true
	}
	return "", false
}

// updateDir 返回更新包落盘目录：优先应用数据目录下的私有子目录（0700），
// 创建失败才退回系统临时目录。
//
// 放在配置目录旁边而不是写死 /tmp：/tmp 所有人可写，存在被别人预置文件
// 顶替更新包的竞态；pid 参与文件名的原因见 PackagePath。
func (u *Updater) updateDir() string {
	base := ""
	if u.gw != nil && u.gw.configPath != "" {
		base = filepath.Dir(u.gw.configPath)
	}
	if base == "" {
		return os.TempDir()
	}
	dir := filepath.Join(base, ".update")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		logf("创建更新目录失败，回退临时目录: %v", err)
		return os.TempDir()
	}
	return dir
}

// lastPathSegment 取 URL 最后一段（等价于 Python 的 rsplit('/', 1)[-1]）。
func lastPathSegment(u string) string {
	if i := strings.LastIndex(u, "/"); i >= 0 {
		return u[i+1:]
	}
	return u
}

// mirrorHostName 把加速源 URL 归一成可读主机名（用于进度文案）。
func mirrorHostName(mirror string) string {
	host := mirror
	if i := strings.Index(host, "//"); i >= 0 {
		host = host[i+2:]
	}
	return strings.TrimRight(host, "/")
}
