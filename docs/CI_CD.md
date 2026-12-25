# GitHub Actions 使用指南

本文档说明如何使用 qBittorrent for fnOS 项目的 GitHub Actions 工作流。

## 概述

项目配置了两个 GitHub Actions 工作流文件：

1. **Build and Release**（`.github/workflows/build-and-release.yml`）- 构建 .fpk 包；推送 `v*` 标签时同时创建 GitHub Release
2. **Monthly Upstream Sync**（`.github/workflows/monthly-upstream-sync.yml`）- 每月最后一天检查并同步上游 qBittorrent 与 VueTorrent 版本

> 发布（Release）不是独立文件，而是 `build-and-release.yml` 里的 `release` job，仅在标签构建时运行。

## Monthly Upstream Sync 工作流

### 触发条件

- **定时**：每月最后一天（UTC 00:00，即北京时间 08:00）
- **手动触发**：`workflow_dispatch`，支持 `force`（强制产生一次更新，仅手动触发有效）与 `dry_run`（只改 manifest、不提交）两个开关

### 功能

- ✅ 每月最后一天检查上游 `userdocs/qbittorrent-nox-static` 最新版本
- ✅ 有更新：改写 `manifest` 的 `version` 与 `changelog` → 提交推送 → 打 tag → 触发构建发布
  - `changelog` 为**整行覆盖**，只保留最新版本这一条，不会累加历史版本的更新内容
- ✅ 同时检查上游 `VueTorrent/VueTorrent` 最新版本：比仓库锁定的 `vuetorrent.version` 新时，
  **递增打包修订号**（`5.3.1-1` → `5.3.1-2`）并更新锁定文件，随同一个提交发布
  - 与 qBittorrent 更新同轮时不重复递增修订号（版本号已由上游 qbt 更新推进到 `<qbt>-1`）
  - 只更新 VueTorrent 时同样会顺手更新 README 顶部的 VueTorrent 徽章
- ✅ 无更新：不产生任何提交；但仍会检查「manifest 当前版本是否已完整发布」
- ✅ 自愈：若发现 manifest 版本**缺少远端 tag**或**缺少 GitHub Release**（上次运行部分失败），会补打 tag 并重新触发一次构建发布，避免永久漏发

### 「每月最后一天」的实现方式

GitHub Actions 的 cron 是标准 5 段表达式，**无法直接表达「每月最后一天」**，因此采用官方推荐的组合写法：

```yaml
on:
  schedule:
    - cron: '0 0 28-31 * *'   # 每月 28~31 日都触发
```

再在 job 内用运行时判断收敛到真正的最后一天：

```bash
TOMORROW=$(date -u -d "+1 day" +%d)
if [ "${TOMORROW}" = "01" ]; then ... # 今天是本月最后一天
```

这样可正确覆盖 31 天月、30 天月、平年 2 月（28 日）与闰年 2 月（29 日），且不会出现「重跑」。

> 注意：受 GitHub 定时任务排队延迟影响，触发时间可能晚于 UTC 00:00；若被延迟到次月 1-3 号才执行，guard 会把这种运行同样按「上月末」处理并继续执行，避免整月静默跳过。重复执行是安全的，因为下游的 tag / Release 检查是幂等的。另外，仓库连续 60 天无提交活动时 GitHub 会自动停用定时工作流，需在 Actions 页面重新启用。

### 版本判定规则

| 上游情况 | 处理 |
| --- | --- |
| 上游 qBittorrent 版本 > manifest 前 3 段 | 有新版本，`version = <上游版本>-1`（如 `5.4.0-1`），changelog 记为「同步上游版本」 |
| 上游 qBittorrent 相同，libtorrent 高于 manifest 记录 | 重新打包，修订号 +1（如 `5.3.1-1` → `5.3.1-2`），changelog 记为「重新打包」 |
| 上游 qBittorrent 相同，libtorrent 低于或等于 manifest 记录 | 无更新，跳过（降级不会触发新版本） |
| 其余 | 无更新，跳过 |

> 版本号形态是 `x.y.z-N`：前三段是上游 qBittorrent 版本线（构建与 CI 靠它匹配上游 release tag），`-N` 是本仓库的打包修订号。fnOS 应用中心按数值比较 `-N`（`5.3.1-2 > 5.3.1-1`），但 `-N` 压不过同前缀的四段历史版本（`5.3.1-99 < 5.3.1.1`）。四段写法 `x.y.z.N` 已被 fnpack 1.3.x 拒绝（无法签名），不再使用。

> 若 `manifest` 的 changelog 中缺少 libtorrent 记录，libtorrent 规则无法生效，脚本会输出 `::warning::` 提示，避免上游 libtorrent 升级被静默漏掉。

### VueTorrent 版本同步（`vuetorrent.version`）

VueTorrent 是打进 `app/ui/vuetorrent/` 的 WebUI，发版节奏与 qBittorrent 无关。它的「包内版本」由仓库根目录的 `vuetorrent.version` 锁定（单行版本号，如 `2.40.0`）：

- **构建侧**：`build-and-release.yml` 默认读这个文件决定下载哪个 VueTorrent 版本，不再默认取 `latest`。这样同一个 tag 隔几天重建得到的是同一个 WebUI，manifest/changelog 里写的版本和包内文件也对得上。
- **同步侧**：月度同步工作流用 `scripts/check_vuetorrent.py` 比对「上游 latest」与「锁定版本」，每月一次。

| 情况 | 处理 |
| --- | --- |
| 上游 latest > `vuetorrent.version`，且本轮 qBittorrent 无更新 | 递增打包修订号（`5.3.1-1` → `5.3.1-2`），changelog 记为「VueTorrent 升级 x -> y」 |
| 上游 latest > `vuetorrent.version`，且本轮 qBittorrent 有更新 | 版本号已由 qBittorrent 更新推到 `<qbt>-1`，这里只把 VueTorrent 变化追加为 changelog 第 2 条，不再递增修订号 |
| 上游 latest == `vuetorrent.version` | 不动 |
| 上游 latest < `vuetorrent.version`（上游撤回 release 等） | 只输出 `::warning::`，不回退锁定版本 |

> 上游 API 失败时脚本以退出码 3 结束，让整个月度任务变红：宁可人工重跑一次，也不静默把旧 WebUI 留在包里（每月只跑一次，静默漏发要等用户反馈才会发现）。

> `vuetorrent.version` 字段必须随 `manifest` 进同一个提交——两者共同描述「这个版本号对应的包内容」，拆成两个提交会出现 tag 指向一半旧一半新的状态。

### 打包签名（fnpack 1.3.4）

`build-and-release.yml` 使用 **fnpack 1.3.4**（1.3.3 的 Windows 版打包收尾会 `sync` 只读句柄而失败，已修）。1.3.x 起 `fnpack build` 默认对 fpk 签名：

- 仓库 Secrets 配置 `FNPACK_KEY`（开发者私钥 PEM）与 `FNPACK_CRT`（开发者证书 PEM）时，workflow 先 `fnpack cert import` 再打包，产物带 `META-INF/signature.json` / `checksums.json` / `developer.crt`；workflow 会校验签名文件确实存在。
- 缺任一 secret 时退回 `--nosign` 并输出 `::warning::`——未签名包能手动安装调试，但**不能提交应用中心上架**。
- 可执行位必须在**打包前**补（workflow 对 `cmd/*`、`app/bin/*` 执行 `chmod +x`）：打包后改写归档会改变 `app.tgz` 的 sha256，`checksums.json` 与签名随之失效。

### 为什么用 `gh workflow run` 而不是靠标签推送自动触发

GitHub 有一条重要限制：**用默认的 `GITHUB_TOKEN` 推送的事件（包括标签推送）不会再次触发其它 workflow**（防止递归）。因此同步工作流在推送标签后，会显式调用：

```bash
gh workflow run build-and-release.yml --ref "v<new_version>" -f "qbt_release_tag=<upstream_tag>"
```

`workflow_dispatch` 事件不受该递归限制，所以构建与发布能被可靠触发。这也意味着工作流需要 `actions: write` 权限。

其中 `-f qbt_release_tag=...` 会把同步工作流解析出的上游 tag 直接传给构建，保证「下载的二进制」与「manifest/changelog 记录的版本」严格一致。若不传（例如补发路径），构建侧会退化为按 qBittorrent 版本前缀匹配并取 libtorrent 最高的一条。

VueTorrent 版本同理：dispatch 前用 `git show "<tag>:vuetorrent.version"` 从该 tag 里读出锁定版本再传下去。这样补发历史 tag 时也是按那个版本构建，不会把当前最新的 WebUI 塞进旧版本的包；早于版本锁定机制的老 tag 没有这个文件，退回不传参、由构建侧按 `latest` 处理。

> 如果希望「推标签自动触发构建」而不显式 dispatch，则需改用 Personal Access Token（PAT）来推送标签，但那样会与显式 dispatch 一起造成重复构建，故本项目采用显式 dispatch 的确定性方案。

### 脚本

版本检查逻辑封装在 `scripts/check_upstream.py`（仅用标准库，可本地直接运行）：

```bash
# 只检查
python3 scripts/check_upstream.py

# 检查并改写 manifest
python3 scripts/check_upstream.py --write

# 强制产生一次更新（测试用）
python3 scripts/check_upstream.py --force --write
```

VueTorrent 版本检查封装在 `scripts/check_vuetorrent.py`（同样只用标准库）：

```bash
# 只检查（打印上游 latest 与锁定版本）
python3 scripts/check_vuetorrent.py

# 检查并改写 manifest / vuetorrent.version
python3 scripts/check_vuetorrent.py --write

# 模拟「与 qBittorrent 更新同轮」（不重复递增修订号）
python3 scripts/check_vuetorrent.py --qbt-updated true --write

# 离线指定上游版本（调试用，跳过网络请求）
python3 scripts/check_vuetorrent.py --latest 2.39.0 --write
```

退出码：`0` 检查成功（无论是否有更新）、`2` manifest / `vuetorrent.version` 缺失或无法解析、`3` 无法获取上游 release、`4` 上游 latest 版本号无法解析。

## Build and Release 工作流

### 触发条件

- 推送 `v*` 标签（例如 `v5.3.1-3`）
- 创建 Pull Request 到 `main` / `develop` / `test`
- 手动触发（默认使用 `vuetorrent.version` 锁定的版本，也可手动指定）
- 被 Monthly Upstream Sync 通过 `gh workflow run` 触发（此时 `github.ref` 为该 tag，因此也会创建 Release）

### 功能

- ✅ 支持多架构（amd64, arm64）
- ✅ 从 userdocs 静态构建下载 qBittorrent-nox（musl 静态链接），版本由 `manifest` 决定
- ✅ 交叉编译 Go 网关代理（`gateway/` → `app/bin/qbittorrent-gateway-<arch>`，`CGO_ENABLED=0` 纯静态）
- ✅ 集成 VueTorrent WebUI 与更新检查脚本
  - 版本由仓库根目录 `vuetorrent.version` 锁定（手动触发时可用 `vuetorrent_version` 输入覆盖，填 `latest` 表示跟随上游最新，不推荐）
  - 打包后断言包内 `version.txt` 与请求版本一致，避免「更新日志写着新版本、界面还是旧版」
- ✅ 创建 .fpk 包格式
- ✅ 上传构建产物（保留30天）
- ✅ 标签构建时自动创建 GitHub Release
- ✅ 校验下载到的二进制版本与 `manifest` 一致（不一致直接失败，避免产出「包名与内容不符」的包）

### Go 网关代理的构建与测试

代理的转发/注入热路径由 `gateway/` 下的 Go 代码实现（原 Python 版已移除）。CI 在构建产物前会：

1. `actions/setup-go` 安装 Go（`go.mod` 要求 1.21+）
2. 在 `gateway/` 里执行 `gofmt -l`（有未格式化文件直接失败）、`go vet ./...`、`go test ./...`
3. 按 matrix 的 `arch` 交叉编译：`GOARCH=<arch> CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w" -o app/bin/qbittorrent-gateway-<arch> .`

本地 `python build.py` 也会做同样的事（需要本机有 Go 1.21+），产物落在 `.local-build/app/bin/`。


### 环境配置

- **二进制来源**: userdocs/qbittorrent-nox-static (musl 静态)
- **qBittorrent / libtorrent 版本**: 以仓库根目录 `manifest` 为准（当前 5.3.1，对应上游 libtorrent 2.1.3）
- **VueTorrent 版本**: 以仓库根目录 `vuetorrent.version` 为准（当前 2.40.0）；老 tag 没有该文件时退回 `latest`
- **上游 tag**: 优先由调用方通过 `qbt_release_tag` 传入；未传时按 `manifest` 的 qBittorrent 版本匹配，并取 libtorrent 最高的一条

### 构建产物

每次构建会生成：
- `qBittorrent-VueTorrent-{version}-{arch}.fpk` - fnOS 安装包（amd64 与 arm64 各一个）
- `qbittorrent-nox` - 二进制文件（构建过程中使用）

### 下载构建产物

1. 访问 GitHub Actions 页面
2. 选择对应的 workflow run
3. 在 "Artifacts" 部分下载所需产物

### 手动触发构建

1. 进入 Actions 标签
2. 选择 "Build and Release qBittorrent for fnOS" 工作流
3. 点击 "Run workflow"
4. 可选填写 VueTorrent 版本（留空则使用仓库锁定的 `vuetorrent.version`；填 `latest` 会跟随上游最新，产物不可复现）
5. 可选填写 `qbt_release_tag`（上游 tag，如 `release-5.2.4_v2.0.15`；留空则按 `manifest` 版本自动匹配 libtorrent 最高的一条）
6. 点击 "Run workflow" 按钮

> 架构由 workflow 内的 matrix 决定（arm64 + amd64 并行构建），无需手动选择。

## Release 发布

Release 由 `build-and-release.yml` 中的 `release` job 负责，**没有单独的 `release.yml`**。

### 触发条件

- `build` job 成功完成，且当前 ref 是 `v*` 标签（`if: startsWith(github.ref, 'refs/tags/v')`）

### 功能

- ✅ 下载两个架构的 .fpk 产物
- ✅ 从 `manifest` 的 `changelog` 生成发布说明
- ✅ 自动创建 GitHub Release 并附加 .fpk 包
- ✅ 幂等发布：同一个 tag 的 Release 已存在时，改为更新说明并 `--clobber` 覆盖产物，不会因 `already_exists` 失败

### 创建发布

#### 方法 1: 手动推送标签

```bash
git tag -a v5.3.1-3 -m "Release version 5.3.1-3"
git push origin v5.3.1-3
```

#### 方法 2: 由 Monthly Upstream Sync 自动完成

每月最后一天检测到上游 qBittorrent 或 VueTorrent 有更新时，会自动改写 `manifest`（必要时递增修订号）→ 提交 → 打标签 → 触发构建发布，无需人工介入。

#### 方法 3: 手动触发同步工作流

在 Actions 中选择 "Monthly Upstream Sync"，勾选 `force` 可强制产生一次更新（`force` 仅对手动触发有效，定时触发时会被忽略）。

> 注意：`force` 会真实提交 manifest、打 tag 并触发构建发布；若只想预览，请改用 `dry_run`。

> Release job 是幂等的：对**已发布过**的版本重复触发 `force`（或重跑同一个 tag 的构建），已有 Release 会被更新说明并覆盖上传产物，不再需要先删 Release。若要保留历史产物，仍应在 `manifest` 里递增修订号再发布。

## CI/CD 最佳实践

### Pull Request 流程

1. 创建功能分支
2. 提交代码
3. 创建 PR 到 `main` / `develop` / `test`
4. CI 自动运行 `build-and-release.yml` 的构建 job（不发布 Release）
5. 确保构建通过
6. 请求代码审查
7. 合并到 main

### 发布流程

**自动（推荐）**：每月最后一天由 Monthly Upstream Sync 检查上游 qBittorrent 与 VueTorrent，有更新则自动完成「改 manifest（必要时递增修订号并更新 `vuetorrent.version`）→ 提交 → 打标签 → 构建 → 发布」。

**手动**：

1. 修改 `manifest` 的 `version` 与 `changelog`（若是纯 VueTorrent 更新，同时把 `vuetorrent.version` 改成目标版本，并把修订号 +1）
2. 合并到 main
3. 推送同名标签（`git push origin v5.3.1-3`）
4. `build-and-release.yml` 自动构建并创建 GitHub Release

### 故障排查

#### 构建失败

1. 查看 Actions 日志
2. 检查错误信息
3. 本地用 `python build.py` 复现问题
4. 提交修复
5. 重新触发构建

#### 同步工作流失败

1. 查看 "Monthly Upstream Sync" 的日志
2. `check_upstream.py` 退出码含义：`2` manifest 缺失、`3` 无法获取上游 release、`4` 上游没有可识别的 tag
3. `check_vuetorrent.py` 退出码含义：`2` manifest / `vuetorrent.version` 缺失或无法解析、`3` 无法获取上游 VueTorrent release、`4` 上游 latest 版本号无法解析
4. 确认 `GITHUB_TOKEN` 未被上游 API 限流（脚本会自动使用 `secrets.GITHUB_TOKEN` 访问 `api.github.com`，无需额外配置；若确实被限流，可改用 `--api-base` 走镜像）
5. 修复后手动 `workflow_dispatch` 重跑

#### 下载产物失败

1. 确认构建已成功完成
2. 检查 artifact 是否仍在保留期内（30天）
3. 尝试从不同的 run 下载

## 本地测试

### 本地测试版本检查脚本

`scripts/check_upstream.py` 只用 Python 标准库，可脱离 CI 直接运行：

```bash
python3 scripts/check_upstream.py                  # 只检查，打印结果
python3 scripts/check_upstream.py --write          # 检查并改写 manifest
python3 scripts/check_upstream.py --force --write  # 强制产生一次更新（测试用）
```

VueTorrent 侧同理（`scripts/check_vuetorrent.py`）：

```bash
python3 scripts/check_vuetorrent.py                # 只检查
python3 scripts/check_vuetorrent.py --latest 2.39.0 --write   # 离线模拟一次更新
```

对应的回归测试在 `scripts/test_vuetorrent_sync.py`（纯标准库，已加入 CI 的本地回归测试列表）：

```bash
python3 scripts/test_vuetorrent_sync.py
```

### 目录选择器前端测试（可选，需要 jsdom）

`scripts/test_picker_js.mjs` 用 jsdom 回归目录选择器的前端行为（字段装饰、iframe 直连、
新标签页授权回调、VueTorrent 组件 emit、弹窗拦截等）。jsdom 不在仓库依赖里，CI 默认不跑；
需要时本地安装后指定 `NODE_PATH` 运行：

```bash
mkdir -p /tmp/qb-picker && cd /tmp/qb-picker && pnpm add jsdom
cd <repo>
NODE_PATH=/tmp/qb-picker/node_modules node scripts/test_picker_js.mjs
```

未安装 jsdom 时脚本打印 skip 并返回 0。后端侧（注入内容、回调页响应头、
`/api/convert-path` 校验与降级、`/api/check-dir` 写探针）由 `gateway/picker_test.go` 随 `go test ./...` 覆盖。

### 使用 act 本地测试 Actions

使用 [act](https://github.com/nektos/act) 在本地测试 GitHub Actions：

```bash
# macOS
brew install act

# Linux
curl https://raw.githubusercontent.com/nektos/act/master/install.sh | sudo bash

# Windows
choco install act-cli
```

```bash
# 列出所有工作流
act -l

# 运行构建 job
act -j build

# 手动触发同步工作流（dry_run，只改 manifest 不提交）
act workflow_dispatch -j sync --input dry_run=true
```

## 性能优化建议

### 减少构建时间

1. **使用 Docker 层缓存**（已在 workflow 中配置）
2. **并行构建**：使用 `matrix` 策略
3. **仅构建必要内容**：使用条件执行

### 减少存储空间

1. **清理旧 artifacts**：自动删除超过保留期的产物
2. **压缩产物**：使用 .fpk 格式（已压缩）

## 监控和维护

### 监控构建状态

- Actions 页面显示所有 workflow 运行状态
- 设置失败通知（GitHub 自动发送）

### 更新依赖

定期检查并更新：
- Qt 版本
- libtorrent 版本
- qBittorrent 版本
- Actions 版本

### 审查工作流

定期审查 workflow 文件以确保：
- 安全性（secrets 使用）
- 效率（构建时间）
- 准确性（测试覆盖）

## 相关资源

- [GitHub Actions 文档](https://docs.github.com/en/actions)
- [fnOS 开发者文档](https://developer.fnnas.com/)
- [项目 README](../README.md)
- [fnOS 开发文档 (llms.txt)](https://developer.fnnas.com/llms.txt)


