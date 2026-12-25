# qBittorrent for fnOS

**功能强大的BitTorrent下载工具**，飞牛NAS版，接入统一网关。

![qBittorrent](https://img.shields.io/badge/qBittorrent-5.3.2-blue?style=flat-square&logo=qbittorrent)
![VueTorrent](https://img.shields.io/badge/VueTorrent-2.40.0-purple?style=flat-square&logo=vue.js)
![Platform](https://img.shields.io/badge/Platform-fnOS_1.2.0401+-green?style=flat-square&logo=nas)
![MCP](https://img.shields.io/badge/MCP-%E2%9C%93%20AI%E6%8E%A5%E5%85%A5-8A2BE2?style=flat-square)
![License](https://img.shields.io/badge/License-GPL--2.0-blue?style=flat-square)

---

## ✨ 特色功能

| 功能 | 说明 |
|------|------|
| 🌐 **统一网关** | 接入fnOS网关，通过系统地址直接访问，无需配置端口 |
| 🔓 **自动免登录** | 网关用 qBittorrent 的 Web API Key 替浏览器完成 API 鉴权，与「跳过身份验证」开关、WebUI 密码都无关 |
| 🎨 **智能适配** | VueTorrent iframe打开，原生WebUI自动弹出新标签页并关闭app窗口；顶栏提供纯图标快捷入口（选择/打开下载目录、新标签页、MCP 设置） |
| 📡 **完整BT协议** | 支持BitTorrent v1/v2，DHT/PEX/LSD P2P网络 |
| 📰 **RSS订阅** | 支持RSS自动下载，订阅管理 |
| 🔍 **搜索引擎** | 内置多引擎搜索，聚合结果 |
| ⚡ **速度控制** | 灵活的速度限制和队列管理 |
| 📁 **文件管理** | 顺序下载、选择性下载、文件优先级 |
| 📂 **目录选择** | VueTorrent（飞牛桌面窗口）里的目录/文件路径输入框一键调用 fnOS 文件夹选择器（含语义路径提示）；原生 WebUI 不提供该按钮，直接手输路径 |
| 🛡️ **IP过滤** | 支持IP过滤列表和加密协议 |
| 🔄 **动态端口** | WebUI改端口后代理自动跟随，无需重启 |
| 🤖 **MCP AI 接入** | 内置 MCP Server，DeepSeek Harness / Hermes / QwenPaw / OpenClaw 等 AI 客户端可直接管理下载任务 |

---

## 🎨 界面说明

| 使用的WebUI | 行为 |
|------------|------|
| **VueTorrent** | 在fnOS iframe 中正常打开，窗口顶栏提供纯图标快捷入口（选择下载目录、打开下载目录、新标签页打开、MCP 设置）；移动端悬浮按钮提供对应快捷操作 |
| **qBittorrent原生WebUI** | iframe 中自动弹出新标签页，原 app 窗口自动关闭 |

VueTorrent 为默认WebUI，如需切换至原生WebUI请在应用设置中选择「qBittorrent 原生」，或在 qBittorrent 设置中关闭「使用备用WebUI」。原生 WebUI 通过网关登录时，提交的账号密码会转发给 qBittorrent 完成真实校验并透传 `SID` Cookie；免登录模式下空凭据的误触登录/注销仍由网关就地应答，避免触发失败登录封禁。

> ⚠️ **弹窗提醒**：原生WebUI自动打开新标签页依赖 `window.open()`。请在浏览器中**允许 fnOS 站点弹出窗口**，否则 `window.open()` 会被拦截。拦截后会在窗口头部显示"新标签页打开"按钮，需手动点击打开。

### 📂 fnOS 文件夹选择器

网关注入层给 **VueTorrent** 的目录/文件输入框加了文件夹按钮，点它直接打开 fnOS 宿主的文件夹选择器，选完自动回填：

| 位置 | 覆盖字段 |
|------|----------|
| VueTorrent | 设置 → 下载（默认保存路径、未完成路径、复制 .torrent 到、已完成复制到、监视文件夹）、添加种子（保存路径、下载路径）、移动种子（设置位置）、类别、RSS 规则、创建种子 |

- 在 fnOS 桌面 iframe 里：直接调用宿主 JS SDK，选择器原地弹出；宿主方法不可用时回退到授权窗口。
- 选择时会自动把该目录授权给应用用户，因此 qBittorrent 进程随后可以正常写入；提示条会用 fnOS 文件管理器的显示名（如 `存储空间1/admin 的文件/下载`）回显。
- 明确排除 **选项 → WebUI → 静态文件位置**（改到别处会让 VueTorrent 直接 404）。
- 只允许在**经由统一网关**打开的页面使用；直接用 `http://<NAS_IP>:8080` 访问时没有该按钮。

**原生 WebUI 没有这个按钮**。它是独立标签页，拿不到宿主桥；平台的 `pickUserFile` 在应用已有授权目录时会直接把已授权目录返回（官方文档原话），换不动目录；按路径申请授权实测回「参数错误」。所以原生页面的路径框保持原样，直接手输绝对路径即可（例如 `/vol1/1000/scripts`），需要新目录授权请到 系统设置 → 应用 → qBittorrent → 访问权限 添加。

详见 [docs/folder-picker.md](docs/folder-picker.md)。

---

## 🏗️ 网关架构

```
用户浏览器 → fnOS网关(5666) → qBittorrent-VueTorrent.sock → Go反向代理 → 127.0.0.1:8080 → qbittorrent-nox
```

代理与 MCP 服务全部由 Go 实现（`gateway/`，纯静态二进制，**运行时不需要 Python**），
原 Python 版 `gateway-proxy.py` / `qbt_password.py` / `mcp-server.py` 均已移除；
口令哈希、端口探测与 Web API Key 校验由网关二进制的 `password-hash` / `probe-port` / `verify-api-key` 子命令承担。

代理功能：
- 自动剥离 `/app/qBittorrent-VueTorrent` 路径前缀
- 免登录由网关注入 Web API Key 实现：转发 `/api/v2/*` 时带上 `Authorization: Bearer <Web API Key>`，Key 只在服务端使用，也不依赖 `LocalHostAuth`
- 注入只作用于 `/api/v2/*`（跳过 `auth/*`，静态资源不带 Key）；浏览器送来的 `Authorization` / `X-API-Key` 一律丢弃
- 原生 WebUI：带非空账号密码的 `POST /api/v2/auth/login` 转发给 qBittorrent 校验并透传 `Set-Cookie: SID`；空凭据的登录/注销误触由网关就地应答；原生 UI 首页按 Cookie 会话变化，不做 HTML 缓存（VueTorrent 首页仍缓存）
- 首页加载失败兜底：boot 脚本对 12s 未挂载 / 15s 硬超时给出兜底与诊断面板（`#qb-boot-diag`），避免长期停在加载遮罩
- Key 先探测后使用，被上游拒绝时立即熔断并退回原行为，不会把免登录从可用变不可用
- 启动自检（`verify-api-key`）：默认「不跳过本机认证」时若 Key 确定失效，自动退回 `LocalHostAuth=false` 并重启一次，避免锁死
- 拦截 `fetch`/`XMLHttpRequest`/`WebSocket` 中的绝对路径请求
- 重写HTML中的 `src`/`href`/`action` 绝对路径
- WebSocket Upgrade 透传（原始TCP双向tunnel）
- 非HTML响应保留gzip压缩透传，HTML响应解压重写
- 动态读取配置文件端口，WebUI改端口后自动生效
- 静态资源按字节数上限做 LRU 缓存（内容哈希资源改写为 immutable 长缓存）
- 目录选择器注入（`picker.js`）：只给 VueTorrent 的路径输入框挂 fnOS 文件夹选择器按钮（原生 WebUI 不注入按钮），并托管授权回调页（`__qb-pick-callback.html`）

---

## 📦 安装与更新

> **系统要求**：fnOS v1.2.0401+（需要统一网关与开放 API 支持，目录选择器依赖该版本）

### 手动安装/更新

1. 打开 **应用中心** → 左下角 **手动安装**
2. 选择对应架构的fpk文件：
   - x86设备：`qBittorrent-VueTorrent-5.3.2-0-amd64.fpk`
   - ARM设备：`qBittorrent-VueTorrent-5.3.2-0-arm64.fpk`

或命令行：

```bash
appcenter-cli install-local qBittorrent-VueTorrent-5.3.2-0-arm64.fpk
```

---

## 🏗️ 本地构建

统一使用跨平台 Python 构建脚本 `build.py`，**在 Windows / Linux / macOS 上命令完全一致**，仅需安装 Python 3.8+ 与 Go 1.21+（Go 用于交叉编译网关代理与 MCP 服务，`build.py` 会自动按目标架构编译）。

```bash
# 基本用法（默认从 manifest 读取版本，默认架构 arm64）
python build.py

# 指定版本与架构（版本形态 x.y.z-N：前三段是上游版本，N 是打包修订号）
python build.py --version 5.3.2-0 --arch amd64
python build.py --version 5.3.2-0 --arch arm64

# 强制重新下载所有依赖
python build.py --force
```

**参数说明**：

| 参数 | 说明 | 默认值 |
|------|------|--------|
| `--version, -v` | 打包版本号（覆盖 manifest） | 读取 manifest |
| `--arch, -a` | 目标架构 `arm64` / `amd64` | `arm64` |
| `--force, -f` | 强制重新下载所有依赖 | 关闭 |
| `--cert` / `--key` | 开发者证书/私钥路径；给出时先 `fnpack cert import` 再打包 | 省略则沿用本机已导入的证书 |

**构建特性**：
- **跨平台**：一份脚本在 Windows / Linux / macOS 通用，自动检测平台并选择对应的官方 `fnpack` 构建工具（`windows-amd64` / `linux-amd64` / `linux-arm` / `darwin-amd64` / `darwin-arm64`）；默认 **fnpack 1.3.4**（可用 `FNPACK_VERSION` 回退旧版本）
- **签名打包**：Linux / macOS 上先用 `fnpack cert import -key developer.key -crt developer.crt` 导入开发者证书，`build.py` 检测到证书就会自动签名；没证书自动退回 `--nosign` 出未签名包（本地调试可用，上架应用中心必须签名）。**Windows 本地构建固定 `--nosign`**：fnpack 在 Windows 上把文件写成 0666，打包后修可执行位会破坏签名，签名包请走 CI（Linux）
- **零外部依赖**：下载用内置 `urllib`，解压用内置 `zipfile`，无需安装 `curl` / `unzip` / `jq`
- **自动编译网关代理**：按 `--arch` 交叉编译 `gateway/`（`CGO_ENABLED=0`，纯静态，无 glibc 依赖），产物写入 `app/bin/qbittorrent-gateway-<arch>`
- 自动获取对应版本的qBittorrent-nox和VueTorrent
- 智能代理策略：直连优先、加速源兜底。先直连 `github.com`，用 15 秒短超时（`DIRECT_PROBE_TIMEOUT`）探测连接与首包；探测失败才按 `gh-proxy.com` → `v4.gh-proxy.org` → `ghfast.top` → `ghproxy.imciel.com` 顺序切换。直连可用时享满速，被墙时最多只损失一次探测的时间
- 构建产物输出到项目根目录：`qBittorrent-VueTorrent-<版本>-<架构>.fpk`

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
python scripts/test_webui_cred.py           # WebUI 账号密码「后写者赢」判定（需要 bash）
python scripts/test_profile_acl.py
python scripts/test_version_scheme.py
python scripts/test_vuetorrent_sync.py
python scripts/test_migrate_from_legacy.py    # 包名改名的旧数据迁移（需要 bash）
```

> 其余 `scripts/test_*.py` / `verify_*.py` 需要真机或 NAS 凭据（`QBT_NAS_HOST` / `QBT_NAS_USER` / `QBT_NAS_PASS`），不在 CI 中运行；目录选择器的前端回归 `scripts/test_picker_js.mjs` 需要本地安装 jsdom（缺省时打印 skip 并返回 0）。

---

## 🔄 升级与数据保留

- **升级前**：自动将数据备份到共享目录
- **升级后**：自动从备份恢复数据
- **卸载时**：可选择保留或删除数据

---

## 🏷️ 包名变更与旧数据继承（历史兼容）

应用包标识（`manifest` 的 `appname`）已从 `qbittorrent` 改为 `qBittorrent-VueTorrent`。
fnOS 按包标识区分应用，**新包对它来说是一个全新应用**，不会自动继承旧包的目录，
所以安装包里带了一段迁移逻辑，在安装的第一步把老用户的数据接过来：

| 位置 | 旧包（`appname=qbittorrent`） | 新包（`appname=qBittorrent-VueTorrent`） | 处理方式 |
|------|------|------|------|
| 应用私有数据 | `@appdata/qbittorrent` | `@appdata/qBittorrent-VueTorrent` | **安装时自动复制**，旧目录原样保留不删 |
| 下载文件 | `@appshare/qbittorrent` | 仍指向 `@appshare/qbittorrent` | **原地不动**（种子里记的是绝对路径，搬动会打断做种） |
| 网关访问路径 | `/app/qbittorrent` | `/app/qBittorrent-VueTorrent` | 旧入口随旧包一起消失，桌面图标自动指向新路径 |

> 📦 **版本号**：旧包名最后发布为 `v5.3.1-1`；新包从 `5.3.1-2` 起沿用同一上游版本线，当前版本为 `5.3.2-0`。tag `v5.3.1-1` 属于
> 旧包名的发布，同一个 tag 不能复用（Release 资产也还挂在那个 tag 上）；新包作为「新应用」
> 首发，沿用同一上游版本线、只递增打包修订号，与仓库既有发版规则一致。安装包文件名也随之
> 变成 `qBittorrent-VueTorrent-<版本>-<架构>.fpk`（fnOS 应用中心按包名匹配上传文件）。

迁移的是 profile 里的用户数据：`qBittorrent.conf`（WebUI 端口、凭证、保存路径等）、
`mcp.conf`、`qBittorrent/data/BT_backup`（种子与 fastresume）、GeoDB 等；
**不带**旧实例的运行时状态（`.locks`、`config/lockfile`），否则新包会误判「已有实例在跑」
或「另一个升级进程在运行」。

迁移有两个数据源，按优先级自动选：

1. 旧包的活动数据目录 `@appdata/qbittorrent`（旧包还装着、且当前用户读得到时的常见情况）；
2. **用户手工投放到 `@appshare/qbittorrent/` 的快照** —— 免 root、免终端，长期有效的兜底通道。

### ⚠️ 为什么需要第 2 条：fnOS 的跨应用用户隔离

包名一改，fnOS 就把新旧包当成**两个应用、以不同 uid 运行**（实测：旧包 `qbittorrent`
= uid 989，新包 = uid 979）。而 `@appdata/<包名>` 是 posix ACL，`other=0`，named user
里只有旧包自己的 uid —— **新包进程根本读不到旧目录**。这不是脚本能绕过的：

| 位置 | ACL 类型 | 新应用用户（979）能读吗 |
|---|---|---|
| `@appdata/qbittorrent` | posix，`other=0`，named user 仅 981/989 | ❌ 不能 |
| `@appshare/qbittorrent` | trimacl，`perm=10191` 里**含 979** | ✅ 能 |

`@appshare/qbittorrent` 之所以对新应用可读，是因为 [`config/resource`](config/resource)
的 `data-share` 声明了这个共享目录，fnOS 会把新应用用户一并授权进去；而且它**不随卸载消失**。
所以它既是数据来源，也是唯一长期可靠的投放点。

> 早期版本在「读不到」时把 `ls` 的失败当成「目录为空」，静默 `exit 0` —— 用户装完只看到
> 空任务列表、日志里连一句警告都没有（真机 `.migrate.log` 只有 `START` + `SKIP no-legacy-source`
> 两行，216 字节）。现在改为 `probe_source()` 显式区分「读不到」与「真的为空」，
> 读不到时**返回非 0 并把下面的操作步骤打进安装日志**。

### 用户侧操作（不需要 root、不需要终端）

旧数据没能自动迁移时，在 fnOS 里点几下即可：

1. 打开 **文件管理**，进入共享目录 `@appshare/qbittorrent`
2. 把旧应用的 profile 目录（`qBittorrent/`，含 `config/` 与 `data/BT_backup/`）整个复制进去，
   放到 `.legacy-import/qBittorrent/`（也可用 `manual-backup/` 或 `.migrate-previous/`）
3. 回 **应用中心**把 qBittorrent 停止再启动 —— 安装/启动钩子会自动完成迁移

脚本按 `.legacy-import` → `manual-backup` → `.migrate-previous` → `.data_backup` → 共享根目录
的顺序查找含 `qBittorrent/` 子目录的快照。**不要投放到 `.data_backup`**：那是本应用升级流程
自己的备份目录，升级时会被 `rm -rf` 清空（只剩历史兼容用的读取顺序，不再建议使用）。
旧 profile 若在文件管理器里看不到，先在旧应用里（系统设置 → 应用 → qBittorrent → 允许访问的
文件夹）授权该目录即可。

安全边界（全部锁在 `scripts/test_migrate_from_legacy.py` 里）：

- **幂等**：新目录已有真实任务（`BT_backup` 非空）就跳过，覆盖安装不会冲掉用户数据；
- **空壳也迁移**：新目录只有安装流程生成的默认配置时仍继续迁移，否则「先装新包、再补救」就永久没机会；
- **删数据后重装还能迁回来**：迁移成功会在 `@appshare/qbittorrent/.migrated_to_qBittorrent-VueTorrent`
  留一份记录（谁/何时/从哪/搬了多少项），卸载时若用户选择「删除数据」会连同这份记录一起清掉；
  即使记录残留，只要新目录里没有下载任务，迁移也照常导入 —— 绝不把「重装」变成空任务列表
  （真机事故：20:31 迁移成功 → 20:39 卸载删数据 → 20:40 / 20:45 两次重装全被判「已迁移过」而跳过）；
- **旧数据只读**：整个过程只读旧目录/快照，迁移失败/跳过时一个字节都不动；
- **读不到必须报错**：`probe_source()` 把「权限不足」与「目录为空」分开，前者返回非 0
  并打印上面的操作步骤，绝不静默跳过；
- **下载目录沿用**：迁移带来的是老用户长期使用验证过的配置，`install_callback` 不会用安装向导的
  默认值把用户改过的保存路径冲掉。

> ⚠️ **历史四段版本 `5.3.1.0` 的存量设备看不到 `5.3.1-2`**，这不是本项目新代码的问题：
> 那批设备跑的是**旧包里的**比较器（`v5.3.1.0` 的 `compareVersions()` 只比到较短的一侧，
> 四段对三段直接判「更旧」，还会把 `5.3.1-2` 解析成 `5.3.1`），代码不在本仓库可改范围。
>
> 新代码里**不需要「版本归一化」**：第 4 段为 `0` 的四段版本补零后等价于 `5.3.1-0`，
> 本来就不会挡住 `5.3.1-N`（`TestCompareVersion` 里有这几行），而 `5.3.1.1` 这类真正更高的
> 历史版本按点分规则保持更高，也不该给它降级。
>
> 要覆盖那批设备只有两条路：① 发一个四段版本（旧比较器按「段数更多」判为更新）——fnpack
> 1.3.x 拒收四段，只能打包后回写，**产物必须未签名**，不能上架；② 让用户手动安装一次
> （推荐：包名也变了，本来就要手动装一次）。fnOS 应用中心自身的升级判定同样不受本仓库
> 控制，要它也认只能发第三段更高的版本（如 `5.3.2-1`）。

排查与手工操作：

```bash
# 迁移到底跑没跑、跑到哪一步（运行记录在共享目录，卸载删数据后依然能查）
cat /vol1/@appshare/qbittorrent/.migrate.log
cat /vol1/@appshare/qbittorrent/.migrated_to_qBittorrent-VueTorrent
cat /var/apps/qBittorrent-VueTorrent/var/.migrated_from_qbittorrent

# 手工重跑（--force 忽略「已迁移」判定与迁移记录）
bash /var/apps/qBittorrent-VueTorrent/cmd/migrate_from_qbittorrent --force
```

> ⏳ **退役条件（与上游版本绑定）**：`cmd/migrate_from_qbittorrent` 里的
> `MIGRATE_UNTIL_UPSTREAM` 写的是 `5.3.2`。语义是「**上游发布 5.3.1 之后的第二个版本时退役**」：
> 当前上游版本线是 `5.3.1`，按 `x.y.z` 节奏第一个是 `5.3.2`、第二个是 `5.3.3`；
> 脚本按「上游 > 截止版本 即退役」判定，所以
> `5.3.1` / `5.3.2`（含 `-N`）仍生效，`5.3.3` / `5.3.10` / `5.4.0` 起自动退役
> （上游若跳过 `5.3.2` 直接发 `5.4.0`，属更保守的提前退役）。

**退役清单（一次做完，缺一项就会出现「代码删了、文档还在」）**：

| # | 位置 | 动作 |
|---|---|---|
| 1 | `cmd/migrate_from_qbittorrent` | 删除整个脚本 |
| 2 | `cmd/install_init` 的 `[1] 旧包名数据迁移` 段、`cmd/install_callback` 的兜底调用段 | 删除调用（含注释） |
| 3 | `cmd/upgrade_init` 的迁移段（含「必须在备份之前」的注释） | 删除调用 |
| 4 | `scripts/test_migrate_from_legacy.py`、`.github/workflows/build-and-release.yml` 测试清单里的那一行 | 删除 |
| 5 | **README（本节）** | 删除「退役条件」与「退役清单」两块 |
| 6 | **README（「🏷️ 包名变更与旧数据继承」）** | 删除「迁移的是 profile 里的用户数据…」「迁移有两个数据源…」「为什么需要第 2 条」「用户侧操作」「安全边界（…）」各段与「排查与手工操作」代码块；**保留**旧/新目录对照表与版本号说明（供历史排查） |
| 7 | **README（「历史四段版本 `5.3.1.0`」提示）** | 删除该引用块 |
| 8 | **README（「🧪 本地回归测试」）** | 删除 `python scripts/test_migrate_from_legacy.py` 一行 |
| 9 | **README（「📁 项目结构」）** | 删除 `cmd/` 下的 `migrate_from_qbittorrent` 一行 |

> 这条线是**被 CI 强制**的：`scripts/test_migrate_from_legacy.py` 会核对 manifest 的上游版本
> 与脚本里的截止常量 —— 上游升到 `5.3.3` 之后还留着迁移脚本，测试直接失败并打印上面这份
> 清单，不会出现「忘了删、带着过期兼容代码发版」。
> 脚本自己在安装/升级时越过截止线也会打印退役提醒并跳过，不会静默继续。

---

## 💻 默认配置

| 项目 | 默认值 |
|------|--------|
| 系统版本 | fnOS v1.2.0401+ |
| 访问地址 | `http://<NAS_IP>:5666/app/qBittorrent-VueTorrent/` |
| WebUI 监听地址 | `0.0.0.0`（所有 **IPv4** 接口） |
| WebUI 端口 | `8080` |
| LocalHostAuth | `true`（等价于**取消勾选**「对本地主机上的客户端跳过身份验证」；注意配置键与界面语义相反：`true` 才是「本机也要认证」） |
| Web API Key | 自动生成并写入 `[WebUI]` 段，格式 `qbt_` + 28 位；网关与 MCP 共用，**不要外泄** |

> 🔓 网关模式下无需手动登录：网关用 Web API Key 替浏览器完成 `/api/v2` 鉴权，因此**勾不勾「跳过身份验证」、知不知道 WebUI 密码都不影响**桌面访问。默认值取「不跳过」（`LocalHostAuth=true`），把 `8080` 对本机其他进程也关上；万一 Key 失效，启动自检会自动退回 `false`，不会把人锁在登录页外。
>
> 存量安装在**升级时**会把该键对齐到这个默认值（一次性）；之后在 WebUI 里自己改的勾选，安装、保存设置都不会覆盖。
>
> ⚠️ **关于 IPv6**：默认监听地址 `0.0.0.0` 仅绑定 IPv4 接口，**无法通过 IPv6 地址访问**。如需 IPv6 访问，在 qBittorrent **设置 → WebUI → IP 地址绑定** 中改为 `*`（或留空，`*` 与留空等价，绑定所有 IPv4 + IPv6 接口），保存后重启应用，即可用 `http://[IPv6地址]:8080/` 访问。详见下方「外部访问」。

### 🔐 免登录的实现与安全前提

qBittorrent 没有「信任上游网关身份」这种模式，它只认自己的 WebUI 会话，所以统一网关认证并不能直接让 WebUI 免登录。本应用的做法是**服务端代认证**：

1. 启动时在 `[WebUI] APIKey=` 写入一个 `qbt_` + 28 位的 Web API Key（已有合规值则不动，历史生成的不合规值会被替换）。
2. 转发 `/api/v2/*` 时注入 `Authorization: Bearer <Key>`；WebUI 静态文件本身不需要会话，前端只在 API 401/403 时才显示登录页，因此登录页不再出现。
3. Key 先探测 `/api/v2/app/webapiVersion` 确认可用才注入；被上游 401/403 拒绝时立即熔断 2 分钟并退回原鉴权行为，避免改坏配置后整页报错。
4. 启动时再自检一次（`qbittorrent-gateway verify-api-key <port> <key>`）：Key 被 qBittorrent 明确拒绝（401/403）就说明「不跳过本机认证 + Key 失效 = 会锁在登录页」，此时自动把 `LocalHostAuth` 改回 `false` 并重启 qBittorrent，把「打不开」降级成「免登录暂时失效」。连不上/超时不算失效，不会去改配置。
5. 只要 Key 可用，`/api/v2/auth/logout` 与**空凭据的** `POST /api/v2/auth/login` 由网关就地应答（`200 Ok.`），不转发给 qBittorrent：VueTorrent 点「注销」后弹出的登录框、或直接点它的关闭按钮（只带空凭据）都不会变成一次失败登录——否则 qBittorrent 会按失败次数封 IP（默认 5 次），点几下就把自己锁在门外。**带非空用户名+密码的登录请求会原样转发给 qBittorrent** 校验并透传 `Set-Cookie: QBT_SID_<port>`，用于原生 WebUI 或手动登录场景；Key 不可用时登录/注销都照旧转发。

安全上刻意收紧的几处：

| 约束 | 原因 |
|------|------|
| 只注入 `/api/v2/*`，且跳过 `/api/v2/auth/*` | 带 Bearer 访问非 API 路径会被 qBittorrent 直接 404；`auth/*` 本就禁止 Bearer 会话调用（登录/登出/轮换 Key 留给用户自己） |
| `auth/login` 按凭据区分处理：空凭据由网关代答、带账号密码转发校验并透传 SID；`auth/logout` 在 Key 可用时由网关代答 | 原生 WebUI 需要真实 `SID` Cookie 才能进入主界面，不能被网关伪造的「Ok.」挡住；同时关掉免登录下误触登录导致的失败计数 |
| 丢弃浏览器送来的 `Authorization` / `X-API-Key` | 防止前端覆盖网关凭据，也避免 Key 经由请求头外泄 |
| Key 不进页面 / cookie / 响应头 | 网关只在服务端使用它；但 qBittorrent 自己会在 WebUI 设置的「Web API Key」里展示（`web_ui_api_key`），所以要把它当密码对待 |
| 熔断 + 兜底 | Key 不可用时行为与旧版本完全一致，不会因为一次配置漂移把用户锁在登录页外 |
| 默认不跳过本机认证 | `LocalHostAuth=true`：直连 `127.0.0.1:8080` 也要求凭据，同机其他进程无法白拿管理员；免登录只走网关这一条路 |

需要知道的边界：网关只监听应用私有 Unix socket（权限 0660），经它进来的请求已经过 fnOS 会话校验；能读 `qBittorrent.conf` 或能连这个 socket 的本机进程，本来就有能力控制 qBittorrent，这一层不因本次改动而改变。

### 🔑 WebUI 账号密码：两个入口都能改

账号密码有两个地方可以改，**都生效，互不覆盖**：

| 入口 | 位置 |
|------|------|
| 飞牛应用设置 | 应用中心 → qBittorrent → 设置 → 用户名 / 密码 |
| qBittorrent 自己的 WebUI | VueTorrent → 设置 → WebUI → 验证 → 用户名 / 密码 |

规则是「后写者赢」：

- 应用设置里的**密码留空 = 保持不变**，填了才写；用户名留空也保持不变，填写则修改为新用户名（飞牛设置表单不会预填当前用户名，页面上会标注「可选，留空保持不变」）。
- 应用侧会把自己上次写进 `qBittorrent.conf` 的用户名 / 密码哈希记在
  `/vol1/@appdata/qBittorrent-VueTorrent/.webui_cred_applied`（权限 600，只存哈希不存明文）。
  保存应用设置时先和这个记录比较：相同说明你没在应用设置里改过，**conf 现值（可能刚在 WebUI 里改过）保持不动**；不同才写入并更新记录。
- 因此「在 VueTorrent 里改密码无效、一保存设置又变回去」这个问题不存在了：那条路径只在应用设置里的值**真的变了**时才写。

几个容易踩的点：

- **重装/覆盖安装不再重置密码**：只有 `qBittorrent.conf` 里没有密码哈希时（全新安装）才生成随机强密码；已有密码一律保留。以前每次安装都重新生成随机密码，会让所有外部客户端（MoviePilot、PT 工具等）存的密码集体失效，它们持续用旧密码登录，攒满失败次数后还会把 `127.0.0.1` 封掉（默认 5 次 / 1 小时）。
- **想改回和上次完全相同的密码**：哈希一致会被判定为「没变」，不会写。改成一个不同的密码再改回来即可；或删除 `.webui_cred_applied` 后保存一次设置（会按当前 conf 重新补种，仍然不覆盖），最直接的是在 WebUI 里改。
- 记录文件缺失（老版本升级上来）时，首次保存设置只补种记录、不改动账号密码，并会打印一行提示——再保存一次即可写入。
- 升级时记录文件随 `TRIM_PKGVAR` 保留；若确实丢失，`upgrade_callback` 会按当前配置补种。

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
- WebUI/API 仍受 qBittorrent 用户名+密码保护（SSO 模式下为随机内部凭证），需先通过 `auth/login` 获取 cookie 才能调用 API。默认 `LocalHostAuth=true`，**局域网直连（含同机进程）一律要给凭据**，只有经网关的桌面入口是免登录的。
- ⚠️ **Web API Key 与密码等价**：它是一把无需用户名的全权凭据（`Authorization: Bearer <key>` 即可直接调 API），MCP 设置面板里会显示。因此监听 `0.0.0.0` 时，凡是拿到这个 Key 的人都能绕过 WebUI 登录；不要把面板截图/Key 外发。怀疑泄露时在 **设置 → WebUI → Web API Key** 里轮换，网关会随配置变化自动读到新值、无需重启；如果把 Key 删空，桌面入口会暂时退回登录页，下次启动应用会自动重新生成一个并恢复免登录。
- 局域网直连 `:8080` 的请求不经过网关，**不会被注入 Key**，仍然按 WebUI 自己的鉴权规则执行。
- 如需脚本/自动化调用，可参考 [qBittorrent WebUI API 文档](https://github.com/qbittorrent/qBittorrent/wiki/WebUI-API-(qBittorrent-5.0))，例如：

```bash
# 登录获取 cookie
curl -s -c cookies.txt -d "username=<用户>&password=<密码>" \
  "http://<NAS_IP>:8080/api/v2/auth/login"

# 使用 cookie 调用 API
curl -s -b cookies.txt "http://<NAS_IP>:8080/api/v2/torrents/info"
```

> ⚠️ **安全提醒**：监听所有接口意味着 WebUI 会暴露到局域网，务必使用强密码。若仅需本机/网关访问，可手动把 `qBittorrent.conf` 中 `[WebUI]` 段内的 `Address` 改回 `127.0.0.1` 后重启应用（qBittorrent 5.x 的写法；旧版本是 `[Preferences]` 段里的 `WebUI\Address`）。

### 🧱 只放行局域网与 Docker 网段（推荐）

`Address=0.0.0.0` 是为了让 MoviePilot、PT Depiler 这类工具能从局域网/容器里连上 `8080`。既然端口对外了，就用防火墙把来源收窄到「本机回环 + 你的局域网段 + Docker 网段」，其余一律丢弃。

先确认实际网段，别照抄示例：

```bash
ip -4 addr show | grep -w inet                 # 局域网网段，如 192.168.1.0/24
docker network inspect bridge -f '{{.IPAM.Config}}'   # 默认 bridge，通常 172.17.0.0/16
docker network ls                              # 有自定义网络时，逐个 inspect 取网段
```

iptables 写法（`QBT_WEBUI` 专用链，顺序即优先级）：

```bash
# 1) 建链并清空旧规则
sudo iptables -N QBT_WEBUI 2>/dev/null || sudo iptables -F QBT_WEBUI

# 2) 白名单：本机回环、局域网、Docker 网段
sudo iptables -A QBT_WEBUI -i lo -j RETURN
sudo iptables -A QBT_WEBUI -s 192.168.1.0/24  -j RETURN
sudo iptables -A QBT_WEBUI -s 172.17.0.0/16   -j RETURN   # 默认 bridge
sudo iptables -A QBT_WEBUI -s 172.18.0.0/16   -j RETURN   # 自定义 bridge（按需增删）
sudo iptables -A QBT_WEBUI -j DROP

# 3) 挂到 INPUT 最前面，保证先于其它放行规则生效
sudo iptables -C INPUT -p tcp --dport 8080 -j QBT_WEBUI 2>/dev/null \
  || sudo iptables -I INPUT 1 -p tcp --dport 8080 -j QBT_WEBUI

# 4) 持久化（fnOS 基于 Debian）
sudo apt install -y iptables-persistent && sudo netfilter-persistent save
```

几个必须注意的点：

- **规则要插在 INPUT 最前面**：fnOS 自带的放行规则若排在前面，你的 DROP 链永远不会被匹配。
- **Docker 发布的端口不受 INPUT 约束**：qBittorrent 是本机进程直接监听 `8080`，上面的写法有效；若哪天改成容器 `-p 8080:8080`，过滤要写在 `DOCKER-USER` 链里，否则 INPUT 规则形同虚设。
- **重启后复查一次**：部分系统组件会重刷 iptables，升级或重启后执行 `sudo iptables -S INPUT | head -3` 确认 `QBT_WEBUI` 还挂在第一位。
- **验证**：从被允许的机器访问 `http://<NAS_IP>:8080/` 应正常弹出登录页；从不被允许的网段访问应直接超时/拒绝（而不是看到登录页）。
- 路由器上**不要**把 `8080` 做端口映射；需要外网访问就走 fnOS 网关（`5666`）或 VPN。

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

### 各客户端配置示例

上面的 `mcpServers` JSON 适用于 Cursor / Windsurf / 部分 GUI 客户端。但各家客户端对**传输方式**的写法不一致，直接套用会连不上，按下面改：

**Codex CLI**（`~/.codex/config.toml`）

```toml
[mcp_servers.qbittorrent]
url = "http://<NAS_IP>:8081/mcp"
bearer_token_env_var = "QBT_MCP_TOKEN"      # 先 export 这个环境变量
# 不想用环境变量就换成静态头：
# http_headers = { Authorization = "Bearer <你的API Key>" }
```

**OpenClaw**（`openclaw mcp set` 或配置文件）

```json
{
  "qbittorrent": {
    "transport": "streamable-http",
    "url": "http://<NAS_IP>:8081/mcp",
    "headers": { "Authorization": "Bearer <你的API Key>" }
  }
}
```

> ⚠️ `transport` 必须显式写成 `streamable-http`。省略时 OpenClaw 默认走 **legacy SSE**（`GET /mcp`），本服务不支持 SSE，会直接 405。

**QwenPaw**（控制台 → 智能体 → MCP → 创建客户端，粘贴 JSON）

```json
{
  "mcpServers": {
    "qbittorrent": {
      "transport": "streamable_http",
      "url": "http://<NAS_IP>:8081/mcp",
      "headers": { "Authorization": "Bearer <你的API Key>" }
    }
  }
}
```

> QwenPaw 的传输名是下划线 `streamable_http`，不认 `type: "http"`。

**Hermes**（`~/.hermes/config.yaml`）

```yaml
mcp_servers:
  qbittorrent:
    url: "http://<NAS_IP>:8081/mcp"
    headers:
      Authorization: "Bearer <你的API Key>"
```

验证：`hermes mcp test qbittorrent`（退出码 0 表示连通并列出工具）。

**DeepSeek Harness（dsh）**：支持 streamable HTTP + 自定义请求头，在 `$DSH_HOME/cordis.patch.yml` 里按 `transport` + `url` + `Authorization` 头配置即可。

### 协议兼容性说明

服务端为**无状态**实现（Streamable HTTP），对接任何客户端前可对照：

| 行为 | 说明 |
|------|------|
| `POST /mcp` | 唯一入口；地址写成 `/mcp/` 也接受 |
| 鉴权 | `Authorization: Bearer <Key>` 或 `X-Api-Key: <Key>`，缺失/错误回 401 |
| 会话 | **不签发 `Mcp-Session-Id`**，客户端回传该头也不会报错 |
| SSE | 不支持 `GET /mcp` 订阅（405），响应一律 `application/json` |
| `DELETE /mcp` | 405（无会话可终止）——部分客户端据此判断"不支持会话"，属正常 |
| 请求体 | 支持 `Content-Length` 与 `chunked`（流式 body）两种发送方式 |
| 协议版本 | 支持 `2025-03-26` / `2025-06-18`，客户端请求较老版本时回落到 `2025-03-26` |
| 批量请求 | 支持 JSON-RPC batch（数组） |
| 并发 | 同时最多 32 个请求，超限回 503 |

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

> `manifest` 的 `changelog` **只保留最新版本这一条**：每次同步都会整行覆盖，不会把历史版本的更新内容一直累加。GitHub Release 说明取自这一条；应用版本更新由 fnOS 应用中心统一分发。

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
- **产物名与发布资产名跟随 appname**：`<appname>-<版本>-<架构>.fpk`（当前即 `qBittorrent-VueTorrent-<版本>-<架构>.fpk`）。fnOS 应用中心按包名匹配上传的文件，`build.py` 与 CI 都从 `manifest` 的 appname 推导，**不要在任何一处写死包名**。
- 发版前可在真机预检升级判定：`fnos-cli app install-fpk qBittorrent-VueTorrent-5.3.2-0-arm64.fpk --volume-id <id> --dry-run --yes`，确认输出里 `canUpgrade` 为 true。
- 应用更新统一通过 fnOS 应用中心发布和安装；GitHub Release 仅用于项目构建产物与版本说明。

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
├── gateway/                       # 网关代理 Go 源码
│   ├── main.go / server.go        # 进程入口、HTTP 服务与自检
│   ├── proxy.go                   # 反向代理核心（转发/重试）
│   ├── ws.go                      # WebSocket 隧道
│   ├── inject.go                  # HTML 注入与资源嵌入
│   ├── picker.go                  # 文件夹选择器注入与授权回调页
│   ├── cache.go                   # 静态资源 LRU 缓存
│   ├── config.go                  # qBittorrent.conf 解析
│   ├── api.go                     # 代理自有 /api 端点
│   ├── mcp.go                     # MCP 子进程托管
│   ├── password.go / probe.go     # password-hash / probe-port 子命令
│   ├── apiauth.go                 # Web API Key 代认证：注入范围、探测、熔断、verify-api-key
│   ├── trim.go / syslang.go       # fnOS 开放 API 客户端、系统语言
│   ├── log.go                     # 日志
│   ├── internal/qbtconf/          # qBittorrent.conf 的 API Key 解析（与 MCP 共用）
│   ├── cmd/mcp/                   # MCP 服务（JSON-RPC + 工具实现 + HTTP 层）
│   └── assets/                    # 注入用 JS/HTML 资源（含选择器与回调页）
├── cmd/                           # 应用生命周期脚本（启动/安装/配置/升级/卸载）
│   ├── main                       # 启动/停止/重启/状态
│   ├── install_* / upgrade_*      # 安装校验、升级备份与恢复
│   ├── config_* / uninstall_*     # 配置读写、卸载清理
│   ├── migrate_from_qbittorrent   # 旧包名（appname=qbittorrent）数据迁移，见「包名变更」一节（临时，到期退役）
│   ├── profile_acl.sh             # 权限/锁自愈
│   ├── webui_cred.sh              # WebUI 账号密码「后写者赢」判定（应用设置 ↔ WebUI 互不覆盖）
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

