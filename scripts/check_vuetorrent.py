#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
check_vuetorrent.py — 检查 VueTorrent 上游版本，并按需递增打包修订号

上游仓库: VueTorrent/VueTorrent（release tag 形如 v2.38.0）

为什么需要它:
  VueTorrent 是打进了 app/ui/vuetorrent/ 的 WebUI，发版节奏和 qBittorrent 无关。
  在版本锁定之前：
    1) VueTorrent 发新版不会触发任何构建，只能等 qBittorrent 发版时"顺带"更新，
       若上游 qBittorrent 长时间不动，WebUI 就永远停在旧版本；
    2) build-and-release 默认把 latest 解析成具体版本，同一个 tag 隔几天重建会拿到
       不同的 WebUI，发布记录不可复现（changelog 里写的 VueTorrent 版本对不上包内文件）。

  现在仓库根目录的 vuetorrent.version 记录「当前包内实际带的 VueTorrent 版本」，
  本脚本在月度同步里做一次比对：
    - 上游 latest > 锁定版本：需要重新打包（本轮）
    - 上游 latest == 锁定版本：不动
    - 上游 latest < 锁定版本：只告警，不回退锁定版本（上游可能撤回了 release）

版本号推进规则:
  1) 本次同时有 qBittorrent 更新（--qbt-updated true）
       版本号已被推进到 <上游 qBittorrent 版本>-1，这里只把 VueTorrent 变化补进
       changelog，不再递增修订号（否则会出现 5.4.0-2 这种与 qbt 首版重复的号）。
  2) 只有 VueTorrent 更新
       递增打包修订号（5.3.1-1 -> 5.3.1-2），changelog 只保留本次这一条。

用法:
  python3 scripts/check_vuetorrent.py                      # 只检查，打印结果
  python3 scripts/check_vuetorrent.py --write              # 检查并改写 manifest / vuetorrent.version
  python3 scripts/check_vuetorrent.py --qbt-updated true --write   # 与 qBittorrent 更新同一轮
  python3 scripts/check_vuetorrent.py --github-output "$GITHUB_OUTPUT" --write

退出码:
  0 检查成功（无论是否有更新）
  2 manifest / 版本锁定文件缺失或无法解析
  3 无法获取上游 release
  4 上游 latest 的版本号无法解析

环境变量:
  GITHUB_TOKEN / GH_TOKEN   可选，仅用于直连 api.github.com 时提高速率限制
"""

import argparse
import os
import re
import sys

# 同目录导入：CI 里按 `python3 scripts/check_vuetorrent.py` 运行，本地也保持同样方式。
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from check_upstream import (  # noqa: E402  (依赖上面的 sys.path 调整)
    CHANGELOG_LINE_RE,
    VERSION_LINE_RE,
    compare_versions,
    http_get_json,
    read_manifest_version,
    read_text,
    split_app_version,
)

VUE_REPO = "VueTorrent/VueTorrent"
API_BASE = "https://api.github.com"
# 只取正式版：/releases/latest 天然排除 prerelease 与 draft，避免把 beta 打进包
LATEST_PATH = "/repos/%s/releases/latest" % VUE_REPO

VERSION_FILE_NAME = "vuetorrent.version"
PROJECT_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
DEFAULT_MANIFEST = os.path.join(PROJECT_DIR, "manifest")
DEFAULT_VERSION_FILE = os.path.join(PROJECT_DIR, VERSION_FILE_NAME)

# 版本号归一化：允许 "2.38.0" / "v2.38.0"，其余形态一律视为解析失败
VERSION_RE = re.compile(r"^\d+(?:\.\d+)*$")
# changelog 里已有的条目编号（"1. xxx" / "...<br>2. yyy"），用于追加时顺延
ITEM_NUMBER_RE = re.compile(r"(?:^|<br>)\s*(\d+)\.\s")


def log(msg):
    sys.stdout.write("%s\n" % msg)
    sys.stdout.flush()


# ---------------------------------------------------------------------------
# 版本工具
# ---------------------------------------------------------------------------
def normalize_version(value):
    """把 tag / 文件内容归一化成不带前导 v 的版本号；无法识别时返回空串。"""
    text = (value or "").strip().strip("\r\n").lstrip("v")
    text = text.splitlines()[0].strip() if text else ""
    return text if VERSION_RE.match(text) else ""


def read_version_file(path):
    """读取 VERSION_FILE_NAME；文件不存在视为配置错误（宁可失败，不静默漏发）。"""
    if not os.path.exists(path):
        raise FileNotFoundError(
            "版本锁定文件不存在：%s\n"
            "  首次接入时请写入当前包内实际使用的 VueTorrent 版本（如 2.38.0）。\n"
            "  缺失时无法判断包内 WebUI 是不是最新，脚本不会猜测。" % path)
    version = normalize_version(read_text(path))
    if not version:
        raise ValueError("版本锁定文件内容不是版本号：%s" % os.path.abspath(path))
    return version


# ---------------------------------------------------------------------------
# 上游 release
# ---------------------------------------------------------------------------
def fetch_latest(token=None, api_base=API_BASE):
    """取 VueTorrent 最新正式版。api_base 仅用于显式指定的镜像。"""
    url = api_base.rstrip("/") + LATEST_PATH
    data = http_get_json(url, token=token)
    tag = (data or {}).get("tag_name") or ""
    version = normalize_version(tag)
    if not version:
        raise ValueError("上游 latest 的 tag 无法解析为版本号：%r" % (tag,))
    return {
        "tag": tag,
        "version": version,
        "published_at": (data or {}).get("published_at", ""),
        "html_url": (data or {}).get("html_url", ""),
    }


# ---------------------------------------------------------------------------
# 判定
# ---------------------------------------------------------------------------
def decide(current_app_version, vue_current, vue_latest, qbt_updated=False):
    """返回 {changed, new_version, warning}。

    changed=False 时 new_version 为空；changed=True 但 new_version 为空表示
    「版本号已由 qBittorrent 更新推进，本轮只更新 VueTorrent 记录与 changelog」。
    """
    result = {"changed": False, "new_version": "", "warning": ""}

    cmp_value = compare_versions(vue_latest, vue_current)
    if cmp_value == 0:
        return result

    if cmp_value < 0:
        # 上游撤回 release 之类：不把锁定版本退回去，否则用户装到的包会"变旧"
        result["warning"] = (
            "锁定版本 %s 比上游 latest %s 更新（上游可能撤回了 release），保持锁定不动"
            % (vue_current, vue_latest))
        return result

    result["changed"] = True
    if qbt_updated:
        # qBittorrent 更新已经把版本号推到 <qbt>-1，本轮不再递增修订号
        return result

    core, revision = split_app_version(current_app_version)
    result["new_version"] = "%s-%d" % (core, revision + 1)
    return result


# ---------------------------------------------------------------------------
# manifest / changelog
# ---------------------------------------------------------------------------
def _changelog_body(line):
    """从 changelog 行里取出 'v<版本><br>' 之后的正文。"""
    match = re.search(r"<br>(.*)$", line or "", re.S)
    return match.group(1).strip() if match else ""


def next_item_number(body):
    numbers = [int(n) for n in ITEM_NUMBER_RE.findall(body or "")]
    return (max(numbers) + 1) if numbers else 1


def render_manifest(text, final_version, vue_current, vue_latest, qbt_updated=False):
    """改写 manifest 的 version 与 changelog。

    version 一律写成 final_version：
      - 只有 VueTorrent 更新时 final_version 是递增后的修订号；
      - 与 qBittorrent 更新同轮时 final_version 就是 check_upstream.py 刚写入的版本号，
        重写同一个值是幂等的。

    changelog 语义与 check_upstream.render_manifest 一致：整行覆盖，只保留本次发布
    这一条（最多两条：qBittorrent 更新 + VueTorrent 更新），历史条目一律删除，
    否则 build-and-release 的 `grep -m1 "^changelog"` 会把历史拼进 Release 说明。

    qbt_updated=True 时保留本轮 qBittorrent 更新写下的正文，把 VueTorrent 变更作为
    下一条追加；否则正文只写 VueTorrent 这一条。
    """
    matches = list(CHANGELOG_LINE_RE.finditer(text))
    body = ""
    if qbt_updated and matches:
        body = _changelog_body(matches[0].group(0))

    item = "VueTorrent 升级 %s -> %s" % (vue_current, vue_latest)
    if body:
        body = "%s<br>%d. %s" % (body, next_item_number(body), item)
    else:
        body = "1. %s" % item
    changelog = "v%s<br>%s" % (final_version, body)

    text = VERSION_LINE_RE.sub(lambda _m: "version = %s" % final_version, text, 1)

    matches = list(CHANGELOG_LINE_RE.finditer(text))
    if matches:
        # 与 check_upstream.render_manifest 相同：只保留首条位置，
        # 首条到末条之间的历史条目整体删除，前后文本原样保留。
        text = text[:matches[0].start()] + "changelog = " + changelog + text[matches[-1].end():]
    else:
        text = text.rstrip("\n") + "\n\n"
        if "# 更新日志" not in text:
            text += "# 更新日志\n"
        text += "changelog = " + changelog + "\n"
    return text


# ---------------------------------------------------------------------------
# 入口
# ---------------------------------------------------------------------------
def write_github_output(path, outputs):
    if not path:
        return
    with open(path, "a", encoding="utf-8") as handle:
        for key, value in outputs.items():
            value = "" if value is None else str(value)
            if "\n" in value:
                handle.write("%s<<__EOF__\n%s\n__EOF__\n" % (key, value))
            else:
                handle.write("%s=%s\n" % (key, value))


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="检查 VueTorrent 上游版本并按需递增打包修订号")
    parser.add_argument("--manifest", default=DEFAULT_MANIFEST,
                        help="manifest 文件路径（默认：仓库根目录的 manifest）")
    parser.add_argument("--version-file", default=DEFAULT_VERSION_FILE,
                        help="VueTorrent 版本锁定文件路径（默认：仓库根目录的 vuetorrent.version）")
    parser.add_argument("--qbt-updated", default="false",
                        help='本轮是否已有 qBittorrent 更新（"true"/"false"，默认 false）')
    parser.add_argument("--write", action="store_true",
                        help="把新版本号/changelog 写回 manifest，并更新版本锁定文件")
    parser.add_argument("--github-output", default="",
                        help="把结果追加写入该文件（GitHub Actions 的 $GITHUB_OUTPUT）")
    parser.add_argument("--api-base", default="",
                        help="覆盖 GitHub API 地址（调试或使用镜像时使用）")
    parser.add_argument("--latest", default="",
                        help="直接指定上游 latest 版本（调试/离线测试，跳过网络请求）")
    args = parser.parse_args(argv)

    qbt_updated = str(args.qbt_updated).strip().lower() == "true"
    token = os.environ.get("GITHUB_TOKEN") or os.environ.get("GH_TOKEN") or ""

    manifest_path = os.path.abspath(args.manifest)
    if not os.path.exists(manifest_path):
        log("ERROR: manifest 不存在: %s" % manifest_path)
        return 2
    text = read_text(manifest_path)
    try:
        current_version = read_manifest_version(text)
    except RuntimeError as exc:
        log("ERROR: %s" % exc)
        return 2
    try:
        split_app_version(current_version)
    except ValueError as exc:
        log("ERROR: %s" % exc)
        return 2

    version_file = os.path.abspath(args.version_file)
    try:
        vue_current = read_version_file(version_file)
    except (OSError, ValueError) as exc:
        log("ERROR: %s" % exc)
        return 2

    log("当前 manifest 版本: %s（本轮 qBittorrent 已有更新: %s）"
        % (current_version, "是" if qbt_updated else "否"))
    log("包内锁定 VueTorrent 版本: %s" % vue_current)

    if args.latest:
        vue_latest = normalize_version(args.latest)
        if not vue_latest:
            log("ERROR: --latest 不是合法版本号: %r" % (args.latest,))
            return 4
        log("上游 VueTorrent 版本（手动指定）: %s" % vue_latest)
        upstream = {"tag": "v" + vue_latest, "version": vue_latest,
                    "published_at": "", "html_url": ""}
    else:
        try:
            upstream = fetch_latest(token=token, api_base=args.api_base or API_BASE)
        except Exception as exc:
            log("ERROR: 获取上游 VueTorrent release 失败: %s" % exc)
            return 3
        vue_latest = upstream["version"]
        log("上游 VueTorrent 最新版本: %s（tag %s, %s）"
            % (vue_latest, upstream["tag"],
               upstream["published_at"] or "未知发布时间"))

    decision = decide(current_version, vue_current, vue_latest, qbt_updated=qbt_updated)

    if decision.get("warning"):
        log("WARNING: %s" % decision["warning"])
        log("::warning::%s" % decision["warning"])

    final_version = decision["new_version"] or current_version
    if decision["new_version"]:
        log("=> 需要重新打包: %s -> %s（VueTorrent %s -> %s）"
            % (current_version, decision["new_version"], vue_current, vue_latest))
    elif decision["changed"]:
        log("=> VueTorrent %s -> %s，版本号已由 qBittorrent 更新推进，保持 %s"
            % (vue_current, vue_latest, current_version))
    else:
        log("=> VueTorrent 无更新（锁定 %s 已是上游最新）" % vue_current)

    write_github_output(args.github_output, {
        "vue_current": vue_current,
        "vue_latest": vue_latest,
        "vue_tag": upstream["tag"],
        "vue_published_at": upstream["published_at"],
        "vue_changed": "true" if decision["changed"] else "false",
        "vue_new_version": decision["new_version"],
        "vue_qbt_updated": "true" if qbt_updated else "false",
        "vue_warning": decision.get("warning", ""),
    })

    if not decision["changed"]:
        return 0

    if not args.write:
        log("   （未指定 --write，manifest 与版本锁定文件保持不变）")
        return 0

    new_text = render_manifest(text, final_version, vue_current, vue_latest,
                               qbt_updated=qbt_updated)
    if new_text != text:
        with open(manifest_path, "w", encoding="utf-8", newline="\n") as handle:
            handle.write(new_text)
        log("   已更新 manifest: version = %s" % final_version)
    else:
        log("   manifest 内容无变化，未写入")

    with open(version_file, "w", encoding="utf-8", newline="\n") as handle:
        handle.write(vue_latest + "\n")
    log("   已更新 %s: %s" % (VERSION_FILE_NAME, vue_latest))
    return 0


if __name__ == "__main__":
    sys.exit(main())