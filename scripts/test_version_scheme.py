#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
验证版本号方案 x.y.z-N 的解析与判定，与 fnOS 应用中心的比较规则保持一致。

覆盖：
  1. check_upstream.split_app_version：x.y.z：x.y.z-N、历史四段 x.y.z.N 都能拆出
     版本线与修订号；非法形态必须抛错（而不是静默按 0 继续算）。
  2. check_upstream.decide：
       - 上游版本更高            -> <上游版本>-1
       - 上游相同、libtorrent 更高 -> 修订号 +1
       - 上游与 libtorrent 都相同  -> 无更新
       - 历史四段 + 强制重打包     -> 输出 -N 形态（不再写回四段）
  3. build.split_app_version：构建侧必须只取前三段匹配上游 release tag，
     不能把 -N 带进上游版本（否则拉不到 qbittorrent-nox）。
  4. 仓库当前 manifest：version 是 x.y.z-N，且 changelog 版本条目与之一致。

为什么要把这些写进 CI：版本判定一旦算错，表现是「月更工作流把版本写回四段」
或「应用内永远提示已是最新」，两者都不会让构建变红，只会在用户侧静默失效。
"""
import importlib.util
import os
import re
import sys

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
FAILED = []


def load_module(name, relpath):
    path = os.path.join(REPO, relpath)
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


def check(label, ok, detail=""):
    if ok:
        print("  PASS  %s" % label)
    else:
        FAILED.append(label)
        print("  FAIL  %s%s" % (label, ("  <- " + detail) if detail else ""))


def main():
    sys.path.insert(0, os.path.join(REPO, "scripts"))
    cu = load_module("check_upstream", os.path.join("scripts", "check_upstream.py"))
    build = load_module("qbt_build", "build.py")

    print("== check_upstream.split_app_version")
    for value, want in [
        ("5.3.1-1", ("5.3.1", 1)),
        ("5.3.1-10", ("5.3.1", 10)),
        ("5.3.1", ("5.3.1", 0)),
        ("5.3.1-0", ("5.3.1", 0)),
        ("5.3.1.1", ("5.3.1", 1)),  # 历史四段：第 4 段当修订号
        ("5.3", None),              # 不允许两段
        ("5.3.1.1.2", None),        # 不再支持五段
        ("5.3.1-beta", None),       # -N 必须是整数
    ]:
        try:
            got = cu.split_app_version(value)
        except ValueError:
            got = None
        check("split_app_version(%r) -> %r" % (value, want), got == want, "got %r" % (got,))

    print("== check_upstream.decide")
    same = {"qbt": "5.3.1", "libtorrent": "2.1.3"}
    newer_qbt = {"qbt": "5.4.0", "libtorrent": "2.1.4"}

    d = cu.decide("5.3.1-1", "2.1.3", same)
    check("同版本同 libtorrent 不产生更新", d["has_update"] is False, str(d))

    d = cu.decide("5.3.1-1", "2.1.2", same)
    check("libtorrent 升级 -> 5.3.1-2", d["new_version"] == "5.3.1-2", str(d))

    d = cu.decide("5.3.1-1", "2.1.3", newer_qbt)
    check("上游升级 -> 5.4.0-1", d["new_version"] == "5.4.0-1", str(d))

    d = cu.decide("5.3.1.1", "2.1.3", same, force=True)
    check("历史四段 force -> 5.3.1-2（写回 -N 形态）",
          d["new_version"] == "5.3.1-2", str(d))

    d = cu.decide("5.3.1-9", "2.1.2", same)
    check("修订号只递增不重置 -> 5.3.1-10", d["new_version"] == "5.3.1-10", str(d))

    print("== build.split_app_version")
    for value, want in [
        ("5.3.1-1", ("5.3.1", 1)),
        ("5.4.0-2", ("5.4.0", 2)),
        ("5.3.1", ("5.3.1", 0)),
        ("5.3.1.1", None),  # 四段已废弃：构建必须直接失败
    ]:
        got = build.split_app_version(value)
        check("build.split_app_version(%r) -> %r" % (value, want), got == want, "got %r" % (got,))

    print("== 当前 manifest")
    with open(os.path.join(REPO, "manifest"), encoding="utf-8") as f:
        text = f.read()
    m = re.search(r"(?m)^version\s*=\s*(\S+)\s*$", text)
    version = m.group(1) if m else ""
    check("manifest version 是 x.y.z-N 形态: %r" % version,
          bool(re.match(r"^\d+\.\d+\.\d+-\d+$", version)))
    with open(os.path.join(REPO, "manifest"), encoding="utf-8") as f:
        changelog = next((ln for ln in f.read().splitlines() if ln.startswith("changelog")),
                         "")
    check("changelog 版本条目与 manifest version 一致",
          changelog.startswith("changelog = v%s" % version), changelog[:60])

    # fnpack 会把 manifest 的 changelog 行截断到约 213 字节（实测：写入 988 字节的行，
    # 包里只剩 213 字节，且断在 &lt 中间）。超了不会报错，只会让用户看到半句话，
    # 所以这里直接卡住上限，逼着写短。
    FNPACK_CHANGELOG_LIMIT = 210
    cl_bytes = len(changelog.encode("utf-8"))
    check("changelog 不超过 fnpack 的截断上限（%d 字节，当前 %d）"
          % (FNPACK_CHANGELOG_LIMIT, cl_bytes), cl_bytes <= FNPACK_CHANGELOG_LIMIT,
          "超出会被 fnpack 静默截断，用户看到半句话")

    # 光有 "vX.Y.Z<br>" 而无条目，应用中心的更新说明就是空白（历史上被误改过一次）：
    # 要求至少有一条编号条目、且去掉版本前缀后仍有实质内容。
    body = changelog.split("<br>", 1)[1] if "<br>" in changelog else ""
    check("changelog 至少有一条编号条目", "<br>1. " in changelog or body.startswith("1. "),
          changelog[:80])
    check("changelog 有实质内容（长度 >= 20）", len(body.strip()) >= 20, body[:60])

    # manifest 的包标识与桌面入口必须互相咬合：fnpack 会按 appname 校验入口名前缀，
    # 入口 ID 上限 32 字符（实测），对不上时打包只会报一句晦涩的错误。
    appname = ""
    launch = ""
    platform = ""
    for line in text.splitlines():
        key, _, val = line.partition("=")
        key, val = key.strip(), val.strip()
        if key == "appname":
            appname = val
        elif key == "desktop_applaunchname":
            launch = val
        elif key == "platform":
            platform = val
    check("manifest 有 appname: %r" % appname, bool(appname))
    check("desktop_applaunchname 以 appname 开头: %r" % launch,
          bool(appname) and launch.startswith(appname + "."))
    check("manifest 有 platform 行: %r" % platform, bool(platform))
    ui_config = os.path.join(REPO, "app", "ui", "config")
    if os.path.isfile(ui_config):
        import json
        with open(ui_config, encoding="utf-8") as f:
            entries = list((json.load(f).get(".url") or {}).keys())
        check("app/ui/config 有桌面入口", bool(entries), entries)
        for entry in entries:
            check("入口 %r 以 appname 开头" % entry,
                  bool(appname) and entry.startswith(appname))
            check("入口 %r 长度不超过 fnpack 的 32 字符上限" % entry, len(entry) <= 32,
                  len(entry))

    if FAILED:
        print("\n%d 项失败: %s" % (len(FAILED), ", ".join(FAILED)))
        return 1
    print("\n版本号方案检查全部通过")
    return 0


if __name__ == "__main__":
    try:
        sys.stdout.reconfigure(errors="replace")
    except Exception:
        pass
    sys.exit(main())
