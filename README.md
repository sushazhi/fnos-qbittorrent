# qBittorrent for fnOS

**功能强大的BitTorrent下载工具**，飞牛NAS版，接入统一网关。

![qBittorrent](https://img.shields.io/badge/qBittorrent-5.3.1--1-blue?style=flat-square&logo=qbittorrent)
![VueTorrent](https://img.shields.io/badge/VueTorrent-2.38.0-purple?style=flat-square&logo=vue.js)
![Platform](https://img.shields.io/badge/Platform-fnOS_1.2.0401+-green?style=flat-square&logo=nas)
![MCP](https://img.shields.io/badge/MCP-%E2%9C%93%20AI%E6%8E%A5%E5%85%A5-8A2BE2?style=flat-square)
![License](https://img.shields.io/badge/License-GPL--2.0-blue?style=flat-square)

---

## ✨ 特色功能

| 功能 | 说明 |
|------|------|
| 🌐 **统一网关** | 接入fnOS网关，通过系统地址直接访问，无需配置端口 |
| 🔓 **自动免登录** | 网关模式下跳过WebUI登录，统一网关已保证身份认证 |
| 🎨 **智能适配** | VueTorrent iframe打开，原生WebUI自动弹出新标签页并关闭app窗口 |
| 📡 **完整BT协议** | 支持BitTorrent v1/v2，DHT/PEX/LSD P2P网络 |
| 📰 **RSS订阅** | 支持RSS自动下载，订阅管理 |
| 🔍 **搜索引擎** | 内置多引擎搜索，聚合结果 |
| ⚡ **速度控制** | 灵活的速度限制和队列管理 |
| 📁 **文件管理** | 顺序下载、选择性下载、文件优先级 |
| 📂 **目录选择** | VueTorrent 与原生 WebUI 的目录/文件路径输入框一键调用 fnOS 文件夹选择器（含语义路径提示） |
| 🛡️ **IP过滤** | 支持IP过滤列表和加密协议 |
| 🔔 **更新检测** | 自动检测GitHub最新版本，VueTorrent与原生WebUI均支持，按架构匹配 |
| 🔄 **动态端口** | WebUI改端口后代理自动跟随，无需重启 |
| 🤖 **MCP AI 接入** | 内置 MCP Server，DeepSeek Harness / Hermes / QwenPaw / OpenClaw 等 AI 客户端可直接管理下载任务 |

---

## 🎨 界面说明

| 使用的WebUI | 行为 |
|------------|------|
| **VueTorrent** | 在fnOS iframe 中正常打开，窗口头部提供"新标签页打开"按钮 |
| **qBittorrent原生WebUI** | iframe 中自动弹出新标签页，原 app 窗口自动关闭 |

VueTorrent 为默认WebUI，如需切换至原生WebUI请在 qBittorrent 设置中关闭"使用备用WebUI"。

> ⚠️ **弹窗提醒**：原生WebUI自动打开新标签页依赖 `window.open()`。请在浏览器中**允许 fnOS 站点弹出窗口**，否则 `window.open()` 会被拦截。拦截后会在窗口头部显示"新标签页打开"按钮，需手动点击打开。

### 📂 fnOS 文件夹选择器

网关注入层给两个 WebUI 的目录/文件输入框都加了一个文件夹按钮，点它直接打开 fnOS 宿主的文件夹选择器，选完自动回填：

| 位置 | 覆盖字段 |
|------|----------|
| VueTorrent | 设置 → 下载（默认保存路径、未完成路径、复制 .torrent 到、已完成复制到、监视文件夹）、添加种子（保存路径、下载路径）、移动种子（设置位置）、类别、RSS 规则、创建种子 |
| 原生 WebUI | 选项 → 下载/日志（默认保存路径、临时路径、种子备份目录 ×2、日志路径、监视文件夹）、添加种子（保存位置、未完成路径）、设置位置、创建种子源目录，以及 SSL 证书/密钥等 `.pathFile` 文件字段 |

- 在 fnOS 桌面 iframe 里：直接调用宿主 JS SDK，选择器原地弹出。
- 在新标签页里（原生 WebUI 默认）：走 fnOS 授权路由，弹出一个授权窗口，完成后自动回填，不会打断当前页面。
- 选择时会自动把该目录授权给应用用户，因此 qBittorrent 进程随后可以正常写入；提示条会用 fnOS 文件管理器的显示名（如 `存储空间1/admin 的文件/下载`）回显。
- 明确排除 **选项 → WebUI → 静态文件位置**（改到别处会让 VueTorrent 直接 404）。
- 只允许在**经由统一网关**打开的页面使用；直接用 `http://<NAS_IP>:8080` 访问时没有该按钮。

详见 [docs/folder-picker.md](docs/folder-picker.md)。

---

## 🏗️ 网关架构

```
用户浏览器 → fnOS网关(5666) → qbittorrent.sock → Go反向代理 → 127.0.0.1:8080 → qbittorrent-nox
```

代理与 MCP 服务全部由 Go 实现（`gateway/`，纯静态二进制，**运行时不需要 Python**），
原 Python 版 `gateway-proxy.py` / `qbt_password.py` / `mcp-server.py` 均已移除；
口令哈希与端口探测由网关二进制的 `password-hash` / `probe-port` 子命令承担。

代理功能：
- 自动剥离 `/app/qbittorrent` 路径前缀
- `LocalHostAuth=false` + 代理从127.0.0.1转发 → 自动跳过WebUI登录
- 拦截 `fetch`/`XMLHttpRequest`/`WebSocket` 中的绝对路径请求
- 重写HTML中的 `src`/`href`/`action` 绝对路径
- WebSocket Upgrade 透传（原始TCP双向tunnel）
- 非HTML响应保留gzip压缩透传，HTML响应解压重写
- 动态读取配置文件端口，WebUI改端口后自动生效
- 静态资源按字节数上限做 LRU 缓存（内容哈希资源改写为 immutable 长缓存）
- 统一更新检测脚本注入（`update-check.js`），VueTorrent（构建注入）与原生WebUI（网关注入）共用
- 目录选择器注入（`picker.js`）：给两个 WebUI 的路径输入框挂 fnOS 文件夹选择器按钮，并托管独立标签页的授权回调页（`__qb-pick-callback.html`）

---

## 📦 安装与更新

> **系统要求**：fnOS v1.2.0401+（需要统一网关与开放 API 支持，目录选择器依赖该版本）

### 手动安装/更新

1. 打开 **应用中心** → 左下角 **手动安装**
2. 选择对应架构的fpk文件：
   - x86设备：`qbittorrent-5.3.1-1-amd64.fpk`
   - ARM设备：`qbittorrent-5.3.1-1-arm64.fpk`

或命令行：

```bash
appcenter-cli install-local qbittorrent-5.3.1-1-arm64.fpk
```

---

## 🏗️ 本地构建

统一使用跨平台 Python 构建脚本 `build.py`，**在 Windows / Linux / macOS 上命令完全一致**，仅需安装 Python 3.8+ 与 Go 1.21+（Go 用于交叉编译网关代理与 MCP 服务，`build.py` 会自动按目标架构编译）。

```bash
# 基本用法（默认从 manifest 读取版本，默认架构 arm64）
python build.py

# 指定版本与架构（版本形态 x.y.z-N：前三段是上游版本，N 是打包修订号）
python build.py --version 5.3.1-2 --arch amd64
python build.py --version 5.3.1-2 --arch arm64

# 强制重新下载所有依赖
python build.py --force
```

**参数说明**：

| 参数 | 说明 | 默认值 |
|------|------|--------|
| `--version, -v` | 打包版本号（覆盖 manifest） | 读取 manifest |
| `--arch, -a` | 目标架构 `arm64` / `amd64` | `arm64` |
| `--force, -f` | 强制重新下载所有依赖 | 关闭 |

**构建特性**：
- **跨平台**：一份脚本在 Windows / Linux / macOS 通用，自动检测平台并选择对应的官方 `fnpack` 构建工具（`windows-amd64` / `linux-amd64` / `linux-arm` / `darwin-amd64` / `darwin-arm64`）；默认 **fnpack 1.3.4**（可用 `FNPACK_VERSION` 回退旧版本）
- **签名打包**：Linux / macOS 上先用 `fnpack cert import -key developer.key -crt developer.crt` 导入开发者证书，`build.py` 检测到证书就会自动签名；没证书自动退回 `--nosign` 出未签名包（本地调试可用，上架应用中心必须签名）。**Windows 本地构建固定 `--nosign`**：fnpack 在 Windows 上把文件写成 0666，打包后修可执行位会破坏签名，签名包请走 CI（Linux）
- **零外部依赖**：下载用内置 `urllib`，解压用内置 `zipfile`，无需安装 `curl` / `unzip` / `jq`
- **自动编译网关代理**：按 `--arch` 交叉编译 `gateway/`（`CGO_ENABLED=0`，纯静态，无 glibc 依赖），产物写入 `app/bin/qbittorrent-gateway-<arch>`
- 自动获取对应版本的qBittorrent-nox和VueTorrent
- 智能代理策略：直连优先、加速源兜底。先直连 `github.com`，用 15 秒短超时（`DIRECT_PROBE_TIMEOUT`）探测连接与首包；探测失败才按 `gh-proxy.com` → `v4.gh-proxy.org` → `ghfast.top` → `ghproxy.imciel.com` 顺序切换。直连可用时享满速，被墙时最多只损失一次探测的时间
- 统一更新检测脚本（`app/ui/update-check.js`），同时服务于VueTorrent与原生WebUI
- 构建产物输出到项目根目录：`qbittorrent-<版本>-<架构>.fpk`

### 🧪 本地回归测试

CI 在下载二进制之前会先跑格式检查、Go 单测与不依赖真机的 Python 回归测试，本地可同样执行：

```bash
# Go 网关 / MCP：格式、vet、单测
cd gateway
gofmt -l .            # 输出为空才通过（gofmt 本身不改退出码）
go vet ./...
go test ./...
```

```bash
# shell / cmd 层回归（纯标准库，用临时目录与桩程序，无需 NAS 凭据）
python scripts/test_main_start_recovery.py
python scripts/test_config_key_forms.py
python scripts/test_profile_acl.py
python scripts/test_version_scheme.py
python scripts/test_vuetorrent_sync.py
```

> 其余 `scripts/test_*.py` / `verify_*.py` 需要真机或 NAS 凭据（`QBT_NAS_HOST` / `QBT_NAS_USER` / `QBT_NAS_PASS`），不在 CI 中运行；目录选择器的前端回归 `scripts/test_picker_js.mjs` 需要本地安装 jsdom（缺省时打印 skip 并返回 0）。

---

## 🔄 升级与数据保留

- **升级前**：自动将数据备份到共享目录
- **升级后**：自动从备份恢复数据
- **卸载时**：可选择保留或删除数据

---

## 💻 默认配置

| 项目 | 默认值 |
|------|--------|
| 系统版本 | fnOS v1.2.0401+ |
| 访问地址 | `http://<NAS_IP>:5666/app/qbittorrent/` |
| WebUI 监听地址 | `0.0.0.0`（所有 **IPv4** 接口） |
| WebUI 端口 | `8080` |
| LocalHostAuth | `false`（允许从非本机发起认证） |

> 🔓 网关模式下无需手动登录，统一网关已保证用户身份认证
>
> ⚠️ **关于 IPv6**：默认监听地址 `0.0.0.0` 仅绑定 IPv4 接口，**无法通过 IPv6 地址访问**。如需 IPv6 访问，在 qBittorrent **设置 → WebUI → IP 地址绑定** 中改为 `*`（或留空，`*` 与留空等价，绑定所有 IPv4 + IPv6 接口），保存后重启应用，即可用 `http://[IPv6地址]:8080/` 访问。详见下方「外部访问」。

### 🌐 WebUI / API 外部访问

qBittorrent WebUI 默认监听 `0.0.0.0`（所有 **IPv4** 接口），除 fnOS 网关入口外，也可通过局域网地址直接访问 WebUI 及 WebUI API：

```
http://<NAS_IP>:8080/               # WebUI（IPv4）
http://<NAS_IP>:8080/api/v2/...     # WebUI API（如 auth/login、torrents/info 等）
```

> 🌐 **IPv6 访问**：默认 `0.0.0.0` 不绑定 IPv6 接口，纯 IPv6 环境下会无法访问。开启方式：在 qBittorrent **设置 → WebUI → IP 地址绑定** 中改为 `*`（或留空，绑定所有 IPv4 + IPv6 接口，与留空等价），保存后重启应用即可用 `http://[IPv6地址]:8080/` 访问。该改动不影响 fnOS 桌面 iframe 访问（网关代理始终从本机 `127.0.0.1:8080` 转发）。
>
> 🔒 **安全提醒**：改为 `*` 后 WebUI 会同时监听 IPv6，若 NAS 拥有公网 IPv6 地址，WebUI 将直接暴露到互联网。请务必使用强密码，并在路由器/防火墙限制来源，避免被全网扫描访问。

- 网关代理（`qbittorrent-gateway`）从本机 `127.0.0.1:8080` 转发，改动监听地址不影响 fnOS 桌面 iframe 访问。
- WebUI/API 仍受 qBittorrent 用户名+密码保护（SSO 模式下为随机内部凭证），需先通过 `auth/login` 获取 cookie 才能调用 API。
- 如需脚本/自动化调用，可参考 [qBittorrent WebUI API 文档](https://github.com/qbittorrent/qBittorrent/wiki/WebUI-API-(qBittorrent-5.0))，例如：

```bash
# 登录获取 cookie
curl -s -c cookies.txt -d "username=<用户>&password=<密码>" \
  "http://<NAS_IP>:8080/api/v2/auth/login"

# 使用 cookie 调用 API
curl -s -b cookies.txt "http://<NAS_IP>:8080/api/v2/torrents/info"
```

> ⚠️ **安全提醒**：监听所有接口意味着 WebUI 会暴露到局域网，务必使用强密码。若仅需本机/网关访问，可手动把 `qBittorrent.conf` 中 `[WebUI]` 段内的 `Address` 改回 `127.0.0.1` 后重启应用（qBittorrent 5.x 的写法；旧版本是 `[Preferences]` 段里的 `WebUI\Address`）。

---

## 🤖 MCP 服务（AI 客户端接入）

应用内置 **qBittorrent MCP Server**（Streamable HTTP 传输，零第三方依赖），让 AI 客户端（DeepSeek Harness / Hermes / QwenPaw / OpenClaw 等）通过 MCP 协议直接管理下载任务：

```
AI 客户端 ──HTTP POST /mcp (JSON-RPC 2.0)──> MCP Server (:8081) ──> 127.0.0.1:8080 qBittorrent WebUI API
```

### 快速开始

1. 打开应用窗口，点击**标题栏 MCP 图标**进入「MCP 服务设置」
2. 勾选 **启用 MCP 服务**，点击 **保存并生效**
3. 复制面板中的 **MCP 连接地址** 与 **Web API Key**
4. 在 AI 客户端中按以下格式添加：

```json
{
  "mcpServers": {
    "qbittorrent": {
      "type": "http",
      "url": "http://<NAS_IP>:8081/mcp",
      "headers": {
        "Authorization": "Bearer <你的API Key>"
      }
    }
  }
}
```

### 设置面板

| 选项 | 说明 |
|------|------|
| **启用 MCP 服务** | 开启后由代理自动拉起/热重启 MCP 子进程 |
| **服务端口** | 默认 `WebUI端口 + 1`（即 `8081`），可自定义（1024–65535） |
| **Web API Key** | 客户端鉴权密钥，支持一键复制 / **重新生成**（旧 Key 立即失效） |
| **MCP 连接地址** | 客户端接入 URL，一键复制 |
| **允许高危操作** | 高危操作开关，详见下文 |

### 🛡️ 高危操作开关

为防止 AI 误操作，**删除 / 停止 / 开始** 任务默认**禁用**，关闭状态下 MCP 仅提供只读查询与添加任务能力：

| 开关状态 | 可用能力 |
|----------|----------|
| 关闭（默认） | 查看版本/状态/任务列表/详情、添加任务，以及通用 API 透传中的低风险写操作（改分类/标签/限速/RSS 等） |
| 开启 | 上述全部 + 停止 / 开始 / 删除任务，以及通用 API 透传的全部写操作 |

- 开关在「MCP 服务设置」面板中切换，**保存即热重启生效**，无需重启应用
- 禁用期间：高危工具不会出现在 `tools/list` 的正常列表描述中（带"已被管理员禁用"标注），直接调用也会收到明确的错误提示
- 持久化于 `mcp.conf`（与 `qBittorrent.conf` 同目录），重启后保持

### 工具清单

| 工具 | 说明 | 高危 |
|------|------|:----:|
| `qb_app_info` | qBittorrent 版本与 MCP 服务信息 | |
| `qb_global_status` | 全局传输状态（速度 / 总量 / 连接状态） | |
| `qb_list_torrents` | 列出下载任务（按状态 / 分类 / 标签过滤、排序、限量） | |
| `qb_torrent_detail` | 单任务详情（属性 + 文件列表） | |
| `qb_add_torrent` | 添加下载任务（磁力链接 / .torrent 地址，可指定目录与分类） | |
| `qb_start_torrents` | 开始（恢复）任务 | 🟠 |
| `qb_stop_torrents` | 停止（暂停）任务 | 🟠 |
| `qb_delete_torrents` | 删除任务（可选同时删除文件） | 🟠 |
| `qb_api_request` | **通用 API 透传**：调用任意 qBittorrent WebUI API 端点，完整覆盖官方 API（含搜索插件、RSS、日志、统计等无专属封装的能力） | 视端点 |

### 通用 API 透传（`qb_api_request`）

qBittorrent WebUI API 有 100+ 端点，除上述专属工具外，`qb_api_request` 可调用**任意** `/api/v2` 端点，实现完整接入：

```json
// tools/call 参数示例：查看所有分类
{ "name": "qb_api_request", "arguments": { "method": "GET", "path": "torrents/categories" } }

// 示例：通过搜索插件搜索资源
{ "name": "qb_api_request", "arguments": {
    "method": "POST", "path": "search/start",
    "params": { "pattern": "Ubuntu", "category": "all", "plugins": "enabled" } } }
```

安全约束：

| 规则 | 说明 |
|------|------|
| `GET` 查询 | 始终允许 |
| 低风险写操作 | 添加任务、分类/标签管理、限速、优先级、RSS 管理等，始终允许 |
| 其余写操作 | 需开启「允许高危操作」（与专属高危工具同一开关） |
| 敏感端点 | `auth/*`、`app/setPreferences`、`app/rotateAPIKey` 等一律禁止透传，防止 AI 破坏鉴权配置 |

### 鉴权说明

- 请求头支持 `Authorization: Bearer <key>` 或 `X-Api-Key: <key>` 两种方式
- Key 即 qBittorrent **Web API Key**（可在 VueTorrent：设置 → WebUI → Web API Key 查看），每次请求实时读取，**轮换后立即生效，无需重启**
- 未配置 API Key 时仅允许来自 `127.0.0.1` 的请求

> 💡 更多技术细节可查看 MCP 服务源码 `gateway/cmd/mcp/`（`main.go` / `server.go` / `rpc.go` / `tools.go`）。

---

## 📋 更新日志

详见 [GitHub Releases](https://github.com/sushazhi/fnos-qbittorrent/releases)



---

## 🔄 自动同步上游版本

仓库配置了 GitHub Actions 工作流 **Monthly Upstream Sync**（`.github/workflows/monthly-upstream-sync.yml`），每月末同时检查两个上游的最新 release：[`userdocs/qbittorrent-nox-static`](https://github.com/userdocs/qbittorrent-nox-static)（qBittorrent）与 [`VueTorrent/VueTorrent`](https://github.com/VueTorrent/VueTorrent)（WebUI）。

- **每月最后一天**（UTC 00:00 / 北京时间 08:00）自动执行
- **qBittorrent 有更新** → 自动改写 `manifest`（`version` + `changelog`）→ 提交推送 → 打标签 → 触发构建并发布 Release
- **仅 VueTorrent 有更新** → 更新 `vuetorrent.version`、递增打包修订号、改写 `changelog`、同步 README 顶部徽章 → 同一个提交推送 → 打标签 → 构建发布
- **都无更新** → 不产生任何提交；但会检查当前版本是否已完整发布，若缺少远端标签或 GitHub Release 则自动补发（自愈上次的部分失败）

> `manifest` 与 `vuetorrent.version` 共同描述「这个版本号对应的包内容」，两者始终进同一个提交，避免 tag 指向一半旧一半新的状态。构建默认按 `vuetorrent.version` 下载 WebUI（不再取 latest），同一个 tag 隔几天重建得到的包内容一致。

> `manifest` 的 `changelog` **只保留最新版本这一条**：每次同步都会整行覆盖，不会把历史版本的更新内容一直累加。GitHub Release 说明与 App 内「发现新版本」提示都取自这一条。

> GitHub Actions 的 cron 无法直接表达「每月最后一天」，因此工作流用 `cron: '0 0 28-31 * *'` 触发，再在运行时判断「明天是否为 1 号」来收敛到真正的月末；被排队延迟到次月 1–3 号的运行也按上月末补跑。

也可在 Actions 页面手动触发该工作流，`force` 可强制产生一次 qBittorrent 更新（测试用，仅手动触发有效），`dry_run` 只改写 `manifest` / `vuetorrent.version` 而不提交。

**qBittorrent 版本判定规则**：

| 上游情况 | 处理 |
| --- | --- |
| 上游 qBittorrent 版本更高 | `version = <上游版本>-1`（如 `5.4.0-1`），changelog 记为「同步上游版本」 |
| qBittorrent 相同但上游 libtorrent 更高 | 重新打包，修订号 +1（如 `5.3.1-1` → `5.3.1-2`），changelog 记为「重新打包」 |
| qBittorrent 相同但上游 libtorrent 更低或相同 | 无更新，跳过（降级不触发新版本） |
| 其余 | 无更新，跳过 |

**VueTorrent 版本判定规则**（以 `vuetorrent.version` 为锁定版本）：

| 情况 | 处理 |
| --- | --- |
| 上游 latest 比锁定版本新，且本轮 qBittorrent 无更新 | `vuetorrent.version` 改为 latest，打包修订号 +1，changelog 记为「VueTorrent 升级 x → y」 |
| 上游 latest 比锁定版本新，且本轮 qBittorrent 也有更新 | 版本号已由 qBittorrent 更新推进到 `<qbt>-1`，不再重复递增修订号，只把 VueTorrent 变化补进 changelog |
| 上游 latest 与锁定版本相同 | 不更新 |
| 上游 latest 低于锁定版本（上游撤回 release 等） | 不回退锁定版本，只输出告警 |

**版本号规则（`x.y.z-N`）**：前三段始终等于上游 qBittorrent 版本（构建与 CI 靠它匹配上游 release tag），`-N` 是本仓库的打包修订号，同一版本线内每重新打包一次就 +1。

- fnOS 应用中心按**数值**比较修订号：`5.3.1-2 > 5.3.1-1`、`5.3.1-10 > 5.3.1-9` 都成立（不是字符串比较）。
- `-N` 只压得过同一版本线内的包，压不过已安装的同前缀四段版本（`5.3.1-99 < 5.3.1.1`）；历史上发布过四段的版本线，只能靠抬高前三段越过。
- 不再使用四段 `x.y.z.N`：fnpack 1.3.x 会直接拒绝该形态，无法签名打包；`-N` 是 fnpack 原生接受的形态。
- 发版前可在真机预检升级判定：`fnos-cli app install-fpk qbittorrent-5.3.1-1-arm64.fpk --volume-id <id> --dry-run --yes`，确认输出里 `canUpgrade` 为 true。
- 网关（`gateway/update.go`）与前端（`app/ui/update-check.js`）的版本比较按同一规则实现，应用内「发现新版本」与 fnOS 应用中心的判定一致。

---

## 📁 项目结构

```
fnos-qbittorrent/
├── app/
│   ├── bin/                       # 构建产物（不入库）
│   │   ├── qbittorrent-nox        # qBittorrent 守护进程
│   │   ├── qbittorrent-gateway-*  # Go 反向代理（按架构命名）
│   │   └── qbittorrent-mcp-*      # Go MCP Server（AI 客户端接入，按架构命名）
│   └── ui/
│       ├── vuetorrent/            # VueTorrent WebUI（按 vuetorrent.version 下载）
│       ├── config                 # 应用入口配置
│       ├── images/                # 应用图标
│       └── update-check.js        # 更新检测脚本
├── gateway/                       # 网关代理 Go 源码
│   ├── main.go / server.go        # 进程入口、HTTP 服务与自检
│   ├── proxy.go                   # 反向代理核心（转发/重试）
│   ├── ws.go                      # WebSocket 隧道
│   ├── inject.go                  # HTML 注入与资源嵌入
│   ├── picker.go                  # 文件夹选择器注入与授权回调页
│   ├── cache.go                   # 静态资源 LRU 缓存
│   ├── config.go                  # qBittorrent.conf 解析
│   ├── api.go                     # 代理自有 /api 端点
│   ├── update.go                  # 更新检测与 fpk 下载
│   ├── mcp.go                     # MCP 子进程托管
│   ├── password.go / probe.go     # password-hash / probe-port 子命令
│   ├── trim.go / syslang.go       # fnOS 开放 API 客户端、系统语言
│   ├── log.go                     # 日志
│   ├── internal/qbtconf/          # qBittorrent.conf 的 API Key 解析（与 MCP 共用）
│   ├── cmd/mcp/                   # MCP 服务（JSON-RPC + 工具实现 + HTTP 层）
│   └── assets/                    # 注入用 JS/HTML 资源（含选择器与回调页）
├── cmd/                           # 应用生命周期脚本（启动/安装/配置/升级/卸载）
│   ├── main                       # 启动/停止/重启/状态
│   ├── install_* / upgrade_*      # 安装校验、升级备份与恢复
│   ├── config_* / uninstall_*     # 配置读写、卸载清理
│   ├── profile_acl.sh             # 权限/锁自愈
│   └── upgrade_lock.sh            # 升级锁
├── config/
│   ├── privilege                  # 权限配置
│   └── resource                   # 资源映射
├── wizard/                        # 安装 / 配置 / 卸载 / 升级向导
├── scripts/
│   ├── check_upstream.py          # qBittorrent 上游版本检查（月度同步）
│   ├── check_vuetorrent.py        # VueTorrent 上游版本检查与修订号递增
│   └── test_*.py / verify_*.py    # 本地回归测试（部分需真机凭据）
├── docs/                          # CI_CD.md、folder-picker.md、README.md
├── .github/workflows/             # Build and Release / Monthly Upstream Sync
├── build.py                       # 跨平台构建脚本（Windows/Linux/macOS）
├── manifest                       # 应用清单
├── vuetorrent.version             # VueTorrent 版本锁定（构建与 CI 的事实来源）
├── THIRD_PARTY_LICENSES.md
└── README.md
```

---

## 🙏 项目引用

本项目构建于以下优秀的开源项目之上：

| 项目 | 说明 | 许可证 |
|------|------|--------|
| [**qBittorrent**](https://github.com/qbittorrent/qBittorrent) | 核心 BT 下载引擎 (`qbittorrent-nox`) | [GPL-2.0](https://github.com/qbittorrent/qBittorrent/blob/master/COPYING) |
| [**VueTorrent**](https://github.com/VueTorrent/VueTorrent) | 现代 WebUI 界面 | [MIT](https://github.com/VueTorrent/VueTorrent/blob/master/LICENSE) |
| [**userdocs/qbittorrent-nox-static**](https://github.com/userdocs/qbittorrent-nox-static) | 静态编译的 qBittorrent-nox 二进制 | [GPL-2.0](https://github.com/userdocs/qbittorrent-nox-static/blob/main/LICENSE) |

### 致谢

- [@userdocs](https://github.com/userdocs) — 提供跨平台静态编译的 qBittorrent-nox
- [@VueTorrent](https://github.com/VueTorrent) — 优秀的现代化 qBittorrent WebUI

---

## 📄 许可证

本项目基于 [GPL-2.0](LICENSE) 许可证开源。

本项目包含 [qBittorrent](https://github.com/qbittorrent/qBittorrent)（GPL-2.0）及 [VueTorrent](https://github.com/VueTorrent/VueTorrent)（MIT）的分发版本。

