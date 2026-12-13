# qBittorrent for fnOS

**功能强大的BitTorrent下载工具**，飞牛NAS版，接入统一网关。

![qBittorrent](https://img.shields.io/badge/qBittorrent-5.3.1--2-blue?style=flat-square&logo=qbittorrent)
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
| 📂 **目录选择** | VueTorrent（飞牛桌面窗口）里的目录/文件路径输入框一键调用 fnOS 文件夹选择器（含语义路径提示）；原生 WebUI 不提供该按钮，直接手输路径 |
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
口令哈希与端口探测由网关二进制的 `password-hash` / `probe-port` 子命令承担。

代理功能：
- 自动剥离 `/app/qBittorrent-VueTorrent` 路径前缀
- `LocalHostAuth=false` + 代理从127.0.0.1转发 → 自动跳过WebUI登录
- 拦截 `fetch`/`XMLHttpRequest`/`WebSocket` 中的绝对路径请求
- 重写HTML中的 `src`/`href`/`action` 绝对路径
- WebSocket Upgrade 透传（原始TCP双向tunnel）
- 非HTML响应保留gzip压缩透传，HTML响应解压重写
- 动态读取配置文件端口，WebUI改端口后自动生效
- 静态资源按字节数上限做 LRU 缓存（内容哈希资源改写为 immutable 长缓存）
- 统一更新检测脚本注入（`update-check.js`），VueTorrent（构建注入）与原生WebUI（网关注入）共用
- 目录选择器注入（`picker.js`）：只给 VueTorrent 的路径输入框挂 fnOS 文件夹选择器按钮（原生 WebUI 不注入按钮），并托管授权回调页（`__qb-pick-callback.html`）

---

## 📦 安装与更新

> **系统要求**：fnOS v1.2.0401+（需要统一网关与开放 API 支持，目录选择器依赖该版本）

### 手动安装/更新

1. 打开 **应用中心** → 左下角 **手动安装**
2. 选择对应架构的fpk文件：
   - x86设备：`qBittorrent-VueTorrent-5.3.1-2-amd64.fpk`
   - ARM设备：`qBittorrent-VueTorrent-5.3.1-2-arm64.fpk`

或命令行：

```bash
appcenter-cli install-local qBittorrent-VueTorrent-5.3.1-2-arm64.fpk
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
| `--cert` / `--key` | 开发者证书/私钥路径；给出时先 `fnpack cert import` 再打包 | 省略则沿用本机已导入的证书 |

**构建特性**：
- **跨平台**：一份脚本在 Windows / Linux / macOS 通用，自动检测平台并选择对应的官方 `fnpack` 构建工具（`windows-amd64` / `linux-amd64` / `linux-arm` / `darwin-amd64` / `darwin-arm64`）；默认 **fnpack 1.3.4**（可用 `FNPACK_VERSION` 回退旧版本）
- **签名打包**：Linux / macOS 上先用 `fnpack cert import -key developer.key -crt developer.crt` 导入开发者证书，`build.py` 检测到证书就会自动签名；没证书自动退回 `--nosign` 出未签名包（本地调试可用，上架应用中心必须签名）。**Windows 本地构建固定 `--nosign`**：fnpack 在 Windows 上把文件写成 0666，打包后修可执行位会破坏签名，签名包请走 CI（Linux）
- **零外部依赖**：下载用内置 `urllib`，解压用内置 `zipfile`，无需安装 `curl` / `unzip` / `jq`
- **自动编译网关代理**：按 `--arch` 交叉编译 `gateway/`（`CGO_ENABLED=0`，纯静态，无 glibc 依赖），产物写入 `app/bin/qbittorrent-gateway-<arch>`
- 自动获取对应版本的qBittorrent-nox和VueTorrent
- 智能代理策略：直连优先、加速源兜底。先直连 `github.com`，用 15 秒短超时（`DIRECT_PROBE_TIMEOUT`）探测连接与首包；探测失败才按 `gh-proxy.com` → `v4.gh-proxy.org` → `ghfast.top` → `ghproxy.imciel.com` 顺序切换。直连可用时享满速，被墙时最多只损失一次探测的时间
- 统一更新检测脚本（`app/ui/update-check.js`），同时服务于VueTorrent与原生WebUI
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

> 📦 **版本号**：最近已发布的 tag 是 `v5.3.1-1`（旧包名），本包为 `5.3.1-2`。tag `v5.3.1-1` 属于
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
- **产物名与发布资产名跟随 appname**：`<appname>-<版本>-<架构>.fpk`（当前即 `qBittorrent-VueTorrent-<版本>-<架构>.fpk`）。fnOS 应用中心按包名匹配上传的文件、网关的应用内更新也按 appname 匹配 release 资产，`build.py`、CI 与 `gateway/update.go` 都从 `manifest` 的 appname 推导，**不要在任何一处写死包名**。
- 发版前可在真机预检升级判定：`fnos-cli app install-fpk qBittorrent-VueTorrent-5.3.1-2-arm64.fpk --volume-id <id> --dry-run --yes`，确认输出里 `canUpgrade` 为 true。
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
│   ├── migrate_from_qbittorrent   # 旧包名（appname=qbittorrent）数据迁移，见「包名变更」一节（临时，到期退役）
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

