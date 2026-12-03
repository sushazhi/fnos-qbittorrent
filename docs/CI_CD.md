# GitHub Actions 使用指南

本文档说明 qBittorrent for fnOS 的构建、发布与每周上游同步流程。

## 概述

项目配置两个工作流：

1. **Build and Release**（`.github/workflows/build-and-release.yml`）：原生 amd64/arm64 matrix 编译 Rust musl 网关，下载固定版本 qBittorrent 与 VueTorrent，打包 `.fpk`；标签构建同时创建 Release。
2. **Weekly Upstream Sync**（`.github/workflows/weekly-upstream-sync.yml`）：每周一检查 qBittorrent 与 VueTorrent，同步 `manifest` 和 `upstream-versions.json`，提交、打标签并触发构建发布。

Release 不是独立工作流，而是 `build-and-release.yml` 的 `release` job，仅在标签构建时运行。

## 版本锁与可复现构建

`upstream-versions.json` 是构建的唯一上游版本来源，固定：

- qBittorrent 版本、libtorrent 版本、`userdocs/qbittorrent-nox-static` release tag；
- qBittorrent amd64/arm64 二进制的 SHA256；
- VueTorrent 版本与 `vuetorrent.zip` SHA256；
- fnpack 版本及各构建平台二进制的 SHA256。

CI 与 `build.py` 不再查询 `latest`，也不会按 API 返回顺序选择版本。所有下载（包括缓存命中）都校验类型、架构、静态链接属性和锁文件中的 SHA256。`manifest` 的应用版本前三段必须与版本锁中的 qBittorrent 版本一致，第四段为本仓库修订号。

Rust 网关使用 `x86_64-unknown-linux-musl` / `aarch64-unknown-linux-musl` target 编译。CI 检查 `cargo fmt`、`cargo clippy -D warnings`、`cargo test`，并断言网关和 qBittorrent 均为无 `PT_INTERP`、无 `DT_NEEDED` 的静态 ELF。运行目录只包含 `qbittorrent-nox` 与 `qbittorrent-gateway`，不再打包 `gateway-proxy.py`、`mcp-server.py`、`qbt_password.py` 或其他 Python 文件。

## Weekly Upstream Sync 工作流

### 触发条件

- **定时**：每周一 UTC 00:00（北京时间周一 08:00），cron 为 `0 0 * * 1`，没有月末 guard。
- **手动触发**：`workflow_dispatch`，支持：
  - `force`：忽略版本比较，修订号 +1；仅手动触发有效；
  - `dry_run`：检查并改写本地工作区中的 manifest/版本锁，但不提交、不推送、不打标签、不发布。

### 检查与更新

脚本 `scripts/check_upstream.py` 同时查询：

- `userdocs/qbittorrent-nox-static` 的正式 release，按 qBittorrent 与 libtorrent 版本排序；
- `VueTorrent/VueTorrent` 的 latest release。

GitHub release asset 的官方 `digest` 优先用于写入版本锁；旧 release 未提供 digest 时，脚本从 `browser_download_url` 流式下载官方资产并计算 SHA256，不经过第三方镜像。无法取得资产或下载失败时脚本失败，不会写入空哈希。fnpack 段在同步时保持不变。

| 上游情况 | 处理 |
| --- | --- |
| qBittorrent 版本更高 | `version = <上游版本>.0` |
| qBittorrent 相同，libtorrent 更高 | 修订号 +1 |
| qBittorrent/libtorrent 相同，VueTorrent 更高 | 修订号 +1 |
| 版本相同但发布资产 SHA256 改变 | 修订号 +1 |
| 版本均未升级 | 无更新，不提交 |

有更新时写回 `manifest` 的 `version`/唯一一条 `changelog`，并更新 `upstream-versions.json`。changelog 保留 qBittorrent/libtorrent 信息，并注明 Rust 网关和 VueTorrent 版本。

提交步骤明确执行：

```bash
git add manifest upstream-versions.json
```

### 自愈与发布

无更新时不提交，但会检查当前 manifest 版本：

- 远端缺少 `v<version>` tag：补打标签并触发构建；
- tag 存在但缺少 GitHub Release：重新触发构建发布。

使用 `GITHUB_TOKEN` 推送标签不会自动触发其他工作流，因此标签推送后显式执行：

```bash
gh workflow run build-and-release.yml --ref "v<version>"
```

该事件不受递归限制，工作流需要 `actions: write`。若对已发布版本重复 `force`，Release job 的 `gh release create` 会因 Release 已存在而失败；此时应递增修订号或先处理同名 Release/tag。

### 本地运行

```bash
# 只检查，不写文件
python3 scripts/check_upstream.py

# 检查并更新 manifest + 版本锁
python3 scripts/check_upstream.py --write

# 离线单元测试
python3 -I scripts/test_check_upstream.py

# 强制更新（会修改文件，谨慎使用）
python3 scripts/check_upstream.py --force --write
```

退出码：`0` 检查成功；`2` manifest/版本锁错误；`3` qBittorrent API 失败；`4` 无可用 qBittorrent tag；`5` VueTorrent API 失败；`6` 上游资产缺少 SHA256。

## Build and Release 工作流

### 触发条件

- 推送 `v*` 标签；
- PR 到 `main`、`develop`、`test`、`feat/rust-gateway`；
- 手动 `workflow_dispatch`（无版本覆盖输入，始终读取版本锁）；
- Weekly Upstream Sync 显式 dispatch。

### 构建矩阵

| arch | runner | Rust musl target | qBittorrent asset | fnpack |
| --- | --- | --- | --- | --- |
| amd64 | `ubuntu-latest` | `x86_64-unknown-linux-musl` | `x86_64-qbittorrent-nox` | `linux-amd64` |
| arm64 | `ubuntu-24.04-arm` | `aarch64-unknown-linux-musl` | `aarch64-qbittorrent-nox` | `linux-arm` |

两个作业均运行 Python 回归测试、Rust fmt/clippy/test、静态 ELF 检查和 SHA256 校验。Cargo 依赖通过 `Swatinem/rust-cache` 按架构缓存，避免每次重新编译依赖。

### 产物

- `qbittorrent-{version}-{arch}.fpk`：fnOS 安装包；
- artifact 名称 `qBittorrent-{arch}-fpk`，保留 30 天；
- 标签构建成功后由 `release` job 创建 GitHub Release 并附加两个架构的包。

### 本地构建

```bash
# 先按目标架构编译 Rust 网关（示例 amd64；需要 musl C linker 或 cargo-zigbuild）
cargo build --manifest-path gateway/Cargo.toml --locked --release \
  --target x86_64-unknown-linux-musl

# 使用预编译网关打包；版本与哈希仍从版本锁读取
python3 build.py --arch amd64 \
  --gateway-binary gateway/target/x86_64-unknown-linux-musl/release/qbittorrent-gateway
```

`build.py` 会校验 Rust 网关的 ELF 架构与静态链接属性，复制 `app/ui/gateway/` 资源，并断言构建目录没有 Python 文件。脚本用于本地构建，不是 fnOS 运行时依赖。

## CI/CD 最佳实践

1. PR 自动运行两个架构的完整构建，但不发布 Release。
2. 上游同步统一在 `main` 进行，提交 manifest 与版本锁后创建同名版本标签。
3. 工作流级权限为 `contents: read`；写权限仅授予 sync/release 作业。
4. 同步失败时先查看 `scripts/check_upstream.py` 日志，再用 `workflow_dispatch` 重跑；`dry_run` 可预览文件变化。

## 相关资源

- [GitHub Actions 文档](https://docs.github.com/en/actions)
- [fnOS 开发者文档](https://developer.fnnas.com/)
- [项目 README](../README.md)
