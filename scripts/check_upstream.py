#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
check_upstream.py — 每周检查 qBittorrent 与 VueTorrent，并同步版本锁和 manifest。

qBittorrent 上游仓库: userdocs/qbittorrent-nox-static
  release tag 形如: release-<qBittorrent 版本>_v<libtorrent 版本>
VueTorrent 上游仓库: VueTorrent/VueTorrent
  release tag 形如: v<版本>

manifest 版本形如 5.3.1.0:
  前 3 段 = 上游 qBittorrent 版本
  第 4 段 = 本仓库修订号（上游版本或 WebUI 变化时递增）

判定规则:
  1) qBittorrent 版本升级 -> version = <上游版本>.0
  2) qBittorrent 相同但 libtorrent 升级 -> 修订号 +1
  3) qBittorrent/libtorrent 相同但 VueTorrent 升级 -> 修订号 +1
  4) 同版本发布资产的 SHA256 变化 -> 修订号 +1
  5) 其余情况 -> 无更新

用法:
  python3 scripts/check_upstream.py
  python3 scripts/check_upstream.py --write
  python3 scripts/check_upstream.py --force --write
  python3 scripts/check_upstream.py --write --github-output "$GITHUB_OUTPUT"

退出码:
  0 检查成功（无论是否有更新）
  2 manifest 或版本锁不存在/格式错误
  3 无法获取上游 release 列表
  4 上游 release 中没有可识别的 tag
  5 无法获取 VueTorrent release
  6 上游资产缺少 SHA256，无法安全更新版本锁
"""

import argparse
import copy
import hashlib
import json
import os
import re
import sys
import urllib.request

UPSTREAM_REPO = "userdocs/qbittorrent-nox-static"
VUE_REPO = "VueTorrent/VueTorrent"
API_BASE = "https://api.github.com"
# 不内置第三方镜像：版本与哈希是构建的可信输入，不得静默切换数据源。
RELEASES_PATH = "/repos/%s/releases?per_page=100" % UPSTREAM_REPO
VUE_LATEST_PATH = "/repos/%s/releases/latest" % VUE_REPO

TAG_RE = re.compile(r"^release-(\d+(?:\.\d+)*)_v(\d+(?:\.\d+)*)$")
VERSION_LINE_RE = re.compile(r"(?m)^version\s*=.*$")
CHANGELOG_LINE_RE = re.compile(r"(?m)^changelog\s*=.*$")
LIBTORRENT_RE = re.compile(r"libtorrent\s+(\d+(?:\.\d+)*)")
SHA256_RE = re.compile(r"^[0-9a-f]{64}$")

PROJECT_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
DEFAULT_MANIFEST = os.path.join(PROJECT_DIR, "manifest")
DEFAULT_VERSIONS_FILE = os.path.join(PROJECT_DIR, "upstream-versions.json")
QBT_ASSETS = {"amd64": "x86_64-qbittorrent-nox", "arm64": "aarch64-qbittorrent-nox"}


def log(msg):
    sys.stdout.write("%s\n" % msg)
    sys.stdout.flush()


def parse_version(value):
    return tuple(int(p) for p in str(value).split(".") if p != "")


def pad_version(parts, size=4):
    parts = list(parts)
    while len(parts) < size:
        parts.append(0)
    return tuple(parts)


def compare_versions(a, b):
    """a > b -> 1；a < b -> -1；相等 -> 0。缺省段视为 0。"""
    pa, pb = pad_version(parse_version(a)), pad_version(parse_version(b))
    return (pa > pb) - (pa < pb)


def http_get_json(url, token=None, timeout=30):
    headers = {
        "User-Agent": "fnos-qbittorrent-upstream-check",
        "Accept": "application/vnd.github+json",
    }
    if token and url.startswith(API_BASE):
        headers["Authorization"] = "Bearer " + token
    req = urllib.request.Request(url, headers=headers)
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8"))


def fetch_releases(token=None, api_base=""):
    base = (api_base or API_BASE).rstrip("/")
    return http_get_json(base + RELEASES_PATH, token=token)


def fetch_latest_vue_release(token=None, api_base=""):
    base = (api_base or API_BASE).rstrip("/")
    data = http_get_json(base + VUE_LATEST_PATH, token=token)
    if not isinstance(data, dict) or not data.get("tag_name"):
        raise RuntimeError("VueTorrent latest 响应缺少 tag_name")
    return data


def pick_latest_release(releases):
    """选 qBittorrent 最高版本；同版本选 libtorrent 最高者。"""
    for include_prerelease in (False, True):
        candidates = []
        for rel in releases:
            if rel.get("draft") or (rel.get("prerelease") and not include_prerelease):
                continue
            match = TAG_RE.match(rel.get("tag_name") or "")
            if not match:
                continue
            qbt, libtorrent = match.groups()
            candidates.append(((pad_version(parse_version(qbt)),
                                pad_version(parse_version(libtorrent))), rel, qbt, libtorrent))
        if candidates:
            _, rel, qbt, libtorrent = max(candidates, key=lambda item: item[0])
            return {
                "tag": rel.get("tag_name", ""),
                "qbt": qbt,
                "libtorrent": libtorrent,
                "prerelease": bool(rel.get("prerelease")),
                "published_at": rel.get("published_at", ""),
                "html_url": rel.get("html_url", ""),
                "assets": rel.get("assets") or [],
            }
    return None


def pick_latest_vue_release(release):
    tag = release.get("tag_name", "")
    match = re.fullmatch(r"v?(\d+(?:\.\d+)*)", tag)
    if not match:
        raise RuntimeError("VueTorrent release tag 无法识别: %r" % tag)
    return {
        "tag": tag,
        "version": match.group(1),
        "published_at": release.get("published_at", ""),
        "prerelease": bool(release.get("prerelease")),
        "assets": release.get("assets") or [],
    }


def download_sha256(url):
    """流式下载官方 release 资产并计算 SHA256。"""
    if not url.startswith("https://github.com/"):
        raise RuntimeError("拒绝从非 GitHub 官方地址计算资产哈希: %s" % url)
    request = urllib.request.Request(
        url, headers={"User-Agent": "fnos-qbittorrent-upstream-check"}
    )
    digest = hashlib.sha256()
    with urllib.request.urlopen(request, timeout=300) as response:
        while True:
            chunk = response.read(1024 * 1024)
            if not chunk:
                break
            digest.update(chunk)
    return digest.hexdigest()


def asset_sha256(release, asset_name):
    """优先使用 GitHub digest；旧 release 没有 digest 时流式下载官方资产计算。"""
    for asset in release.get("assets", []):
        if asset.get("name") == asset_name:
            digest = (asset.get("digest") or "").strip().lower()
            if digest.startswith("sha256:"):
                digest = digest.split(":", 1)[1]
            if SHA256_RE.fullmatch(digest):
                return digest
            url = asset.get("browser_download_url") or ""
            if not url:
                raise RuntimeError("上游资产 %s 缺少 digest 和下载地址" % asset_name)
            return download_sha256(url)
    raise RuntimeError("上游 release 缺少资产 %s" % asset_name)


def read_text(path):
    with open(path, "r", encoding="utf-8") as handle:
        return handle.read()


def read_manifest_version(text):
    match = VERSION_LINE_RE.search(text)
    if not match:
        raise RuntimeError("manifest 中未找到 version 字段")
    return match.group(0).split("=", 1)[1].strip()


def read_manifest_libtorrent(text):
    matches = list(CHANGELOG_LINE_RE.finditer(text))
    if not matches:
        return ""
    inner = LIBTORRENT_RE.search(matches[-1].group(0))
    return inner.group(1) if inner else ""


def read_versions(path):
    if not os.path.exists(path):
        raise RuntimeError("版本锁不存在: %s" % path)
    try:
        data = json.loads(read_text(path))
    except (OSError, ValueError) as exc:
        raise RuntimeError("版本锁不是有效 JSON: %s" % exc)
    if not isinstance(data, dict):
        raise RuntimeError("版本锁顶层必须是 JSON object")
    for component in ("qbittorrent", "vuetorrent", "fnpack"):
        if not isinstance(data.get(component), dict):
            raise RuntimeError("版本锁缺少 %s 对象" % component)
    return data


def render_manifest(text, version, qbt, libtorrent, vue, reason=""):
    """更新 version 与唯一一条 changelog，其余 manifest 内容保持不变。"""
    if reason.startswith("上游 qBittorrent 升级"):
        detail = "1. 同步上游版本qbittorrent %s libtorrent %s<br>2. Rust 网关；VueTorrent %s" % (
            qbt, libtorrent, vue)
    else:
        detail = "1. 重新打包（上游 qbittorrent %s libtorrent %s）<br>2. Rust 网关；VueTorrent %s" % (
            qbt, libtorrent, vue)
    changelog = "v%s<br>%s" % (version, detail)

    text = VERSION_LINE_RE.sub(lambda _m: "version = %s" % version, text, 1)
    matches = list(CHANGELOG_LINE_RE.finditer(text))
    if matches:
        text = text[:matches[0].start()] + "changelog = " + changelog + text[matches[-1].end():]
    else:
        text = text.rstrip("\n") + "\n\n"
        if "# 更新日志" not in text:
            text += "# 更新日志\n"
        text += "changelog = " + changelog + "\n"
    return text


def render_versions(current, qbt, libtorrent, qbt_hashes, vue_version, vue_sha256):
    """只更新 qBittorrent/VueTorrent 段，保留 fnpack 版本与哈希。"""
    updated = copy.deepcopy(current)
    updated["qbittorrent"] = {
        "version": qbt["qbt"],
        "libtorrent": qbt["libtorrent"],
        "release_tag": qbt["tag"],
        "sha256": qbt_hashes,
    }
    updated["vuetorrent"] = {"version": vue_version, "sha256": vue_sha256}
    return updated


def decide(current_version, current_libtorrent, upstream, current_vue="",
           upstream_vue="", force=False, assets_changed=False):
    parts = current_version.split(".")
    current_qbt = ".".join(parts[:3])
    revision = int(parts[3]) if len(parts) > 3 and parts[3].isdigit() else 0
    result = {
        "has_update": False,
        "new_version": "",
        "reason": "",
        "warning": "",
        "current_qbt": current_qbt,
        "current_revision": revision,
    }

    qbt_cmp = compare_versions(upstream["qbt"], current_qbt)
    if qbt_cmp > 0:
        result.update(has_update=True, new_version="%s.0" % upstream["qbt"],
                      reason="上游 qBittorrent 升级 %s -> %s" % (current_qbt, upstream["qbt"]))
    elif qbt_cmp == 0 and current_libtorrent and \
            compare_versions(upstream["libtorrent"], current_libtorrent) > 0:
        result.update(has_update=True, new_version="%s.%d" % (current_qbt, revision + 1),
                      reason="上游 libtorrent 变更 %s -> %s" % (current_libtorrent, upstream["libtorrent"]))
    elif qbt_cmp == 0 and upstream_vue and compare_versions(upstream_vue, current_vue) > 0:
        result.update(has_update=True, new_version="%s.%d" % (current_qbt, revision + 1),
                      reason="上游 VueTorrent 升级 %s -> %s" % (current_vue, upstream_vue))
    elif qbt_cmp == 0 and assets_changed:
        result.update(has_update=True, new_version="%s.%d" % (current_qbt, revision + 1),
                      reason="上游同版本发布资产 SHA256 变更")
    elif qbt_cmp == 0 and not current_libtorrent:
        result["warning"] = ("manifest changelog 中未记录 libtorrent 版本，"
                             "无法判断上游 libtorrent 是否变更（上游为 %s）"
                             % upstream["libtorrent"])

    if force and not result["has_update"]:
        result.update(has_update=True, new_version="%s.%d" % (current_qbt, revision + 1),
                      reason="强制更新（--force，上游版本未变化）")
    return result


def write_github_output(path, outputs):
    with open(path, "a", encoding="utf-8") as handle:
        for key, value in outputs.items():
            value = "" if value is None else str(value)
            if "\n" in value:
                handle.write("%s<<__EOF__\n%s\n__EOF__\n" % (key, value))
            else:
                handle.write("%s=%s\n" % (key, value))


def main(argv=None):
    parser = argparse.ArgumentParser(description="检查 qBittorrent/VueTorrent 上游并同步版本锁与 manifest")
    parser.add_argument("--manifest", default=DEFAULT_MANIFEST)
    parser.add_argument("--versions-file", default=DEFAULT_VERSIONS_FILE)
    parser.add_argument("--write", action="store_true", help="写回 manifest 和 upstream-versions.json")
    parser.add_argument("--force", action="store_true")
    parser.add_argument("--github-output", default="")
    parser.add_argument("--api-base", default="")
    args = parser.parse_args(argv)

    token = os.environ.get("GITHUB_TOKEN") or os.environ.get("GH_TOKEN") or ""
    manifest_path = os.path.abspath(args.manifest)
    versions_path = os.path.abspath(args.versions_file)
    try:
        text = read_text(manifest_path)
        current_version = read_manifest_version(text)
        current_lock = read_versions(versions_path)
    except (OSError, RuntimeError) as exc:
        log("ERROR: %s" % exc)
        return 2

    current_libtorrent = read_manifest_libtorrent(text)
    current_qbt = ".".join(current_version.split(".")[:3])
    current_vue = str(current_lock["vuetorrent"].get("version", ""))
    log("当前版本: %s (qBittorrent %s / libtorrent %s / VueTorrent %s)"
        % (current_version, current_qbt, current_libtorrent or "未记录", current_vue or "未记录"))

    try:
        releases = fetch_releases(token=token, api_base=args.api_base)
        if not isinstance(releases, list):
            raise RuntimeError("qBittorrent release 响应不是列表")
    except Exception as exc:
        log("ERROR: 获取 qBittorrent release 失败: %s" % exc)
        return 3
    upstream = pick_latest_release(releases)
    if not upstream:
        log("ERROR: qBittorrent release 中没有形如 release-<版本>_v<版本> 的 tag")
        return 4

    try:
        vue_release = fetch_latest_vue_release(token=token, api_base=args.api_base)
        upstream_vue = pick_latest_vue_release(vue_release)
    except Exception as exc:
        log("ERROR: 获取 VueTorrent release 失败: %s" % exc)
        return 5

    try:
        qbt_hashes = {arch: asset_sha256(upstream, name) for arch, name in QBT_ASSETS.items()}
        vue_sha256 = asset_sha256(upstream_vue, "vuetorrent.zip")
    except RuntimeError as exc:
        log("ERROR: %s" % exc)
        return 6

    new_lock = render_versions(current_lock, upstream, upstream["libtorrent"],
                               qbt_hashes, upstream_vue["version"], vue_sha256)
    assets_changed = new_lock != current_lock
    decision = decide(current_version, current_libtorrent, upstream, current_vue,
                      upstream_vue["version"], force=args.force, assets_changed=assets_changed)

    for label, data in (("qBittorrent", upstream), ("VueTorrent", upstream_vue)):
        if data.get("prerelease"):
            note = "%s 采用预发布版本（tag %s）" % (label, data["tag"])
            decision["warning"] = (decision["warning"] + "；" + note
                                   if decision["warning"] else note)

    log("上游版本: qBittorrent %s / libtorrent %s (tag %s), VueTorrent %s"
        % (upstream["qbt"], upstream["libtorrent"], upstream["tag"], upstream_vue["version"]))
    if decision["warning"]:
        log("WARNING: %s" % decision["warning"])
        log("::warning::%s" % decision["warning"])

    outputs = {
        "has_update": "true" if decision["has_update"] else "false",
        "current_version": current_version,
        "current_qbt": current_qbt,
        "current_libtorrent": current_libtorrent,
        "current_vue": current_vue,
        "upstream_tag": upstream["tag"],
        "upstream_qbt": upstream["qbt"],
        "upstream_libtorrent": upstream["libtorrent"],
        "upstream_vue": upstream_vue["version"],
        "upstream_vue_tag": upstream_vue["tag"],
        "upstream_published_at": upstream["published_at"],
        "new_version": decision["new_version"],
        "reason": decision["reason"],
        "warning": decision["warning"],
        "upstream_prerelease": "true" if upstream["prerelease"] or upstream_vue["prerelease"] else "false",
        "versions_changed": "true" if new_lock != current_lock else "false",
    }
    if args.github_output:
        write_github_output(args.github_output, outputs)

    if not decision["has_update"]:
        log("=> 上游无更新，跳过")
        return 0

    log("=> 发现更新: %s -> %s [%s]" % (current_version, decision["new_version"], decision["reason"]))
    if not args.write:
        log("   （未指定 --write，manifest 与版本锁保持不变）")
        return 0

    new_text = render_manifest(text, decision["new_version"], upstream["qbt"],
                               upstream["libtorrent"], upstream_vue["version"], decision["reason"])
    try:
        with open(manifest_path, "w", encoding="utf-8", newline="\n") as handle:
            handle.write(new_text)
        with open(versions_path, "w", encoding="utf-8", newline="\n") as handle:
            json.dump(new_lock, handle, ensure_ascii=False, indent=2)
            handle.write("\n")
    except OSError as exc:
        log("ERROR: 写入 manifest/版本锁失败: %s" % exc)
        return 2
    log("   已更新 manifest 与 %s" % versions_path)
    return 0


if __name__ == "__main__":
    sys.exit(main())
