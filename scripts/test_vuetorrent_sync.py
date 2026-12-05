#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
验证「VueTorrent 月度同步」的版本判定与 manifest 改写逻辑。

覆盖：
  1. check_vuetorrent.normalize_version：tag/文件内容归一化，非法形态必须返回空串
     （而不是当成版本号继续比较）。
  2. check_vuetorrent.decide：
       - 上游同版本                -> 无更新
       - 上游更高、本轮无 qbt 更新 -> 打包修订号 +1（5.3.1-1 -> 5.3.1-2）
       - 上游更高、本轮有 qbt 更新 -> 不再递增修订号（版本号已由 qbt 推进）
       - 上游更低（release 被撤回）-> 只告警，不改锁定版本
  3. check_vuetorrent.render_manifest：
       - 只有 VueTorrent 变化：version 改写，changelog 只保留本次一条
       - 与 qbt 更新同轮：version 不动，changelog 追加为第 2 条
       - 历史累加的多条 changelog 必须收敛成一条
  4. 命令行端到端：--write 真的改写 manifest 与 vuetorrent.version，且可重复执行
     （第二次跑不会再次递增修订号）。
  5. 仓库现状：vuetorrent.version 存在、是 x.y.z 形态，manifest 里能解析出版本。

为什么要把这些写进 CI：判定算错的后果是「同一版本号被反复发版」或
「VueTorrent 更新被静默吞掉」，两者都不会让构建变红，只会让用户侧永远收不到新 WebUI。
"""
import importlib.util
import os
import re
import sys
import tempfile

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
FAILED = []

SAMPLE_MANIFEST = """appname = qbittorrent
version = 5.3.1-1
display_name = qBittorrent

# 更新日志
changelog = v5.3.1-1<br>1. 同步上游版本qbittorrent 5.3.1 libtorrent 2.1.3
"""

SAMPLE_MANIFEST_QBT_UPDATED = """appname = qbittorrent
version = 5.4.0-1
display_name = qBittorrent

# 更新日志
changelog = v5.4.0-1<br>1. 同步上游版本qbittorrent 5.4.0 libtorrent 2.1.3
"""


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


def write(path, text):
    with open(path, "w", encoding="utf-8", newline="\n") as handle:
        handle.write(text)


def read(path):
    with open(path, "r", encoding="utf-8") as handle:
        return handle.read()


def main():
    sys.path.insert(0, os.path.join(REPO, "scripts"))
    cv = load_module("check_vuetorrent", os.path.join("scripts", "check_vuetorrent.py"))

    print("== normalize_version")
    for value, want in [
        ("2.38.0", "2.38.0"),
        ("v2.38.0", "2.38.0"),
        (" 2.38.0\r\n", "2.38.0"),
        ("2.38", "2.38"),
        ("latest", ""),
        ("", ""),
        ("2.38.0-beta", ""),
        ("v", ""),
    ]:
        got = cv.normalize_version(value)
        check("normalize_version(%r) -> %r" % (value, want), got == want, "got %r" % (got,))

    print("== decide")
    d = cv.decide("5.3.1-1", "2.38.0", "2.38.0")
    check("上游同版本 -> 无更新", d["changed"] is False and d["new_version"] == "", str(d))

    d = cv.decide("5.3.1-1", "2.38.0", "2.39.0")
    check("上游更高 -> 5.3.1-2", d["changed"] and d["new_version"] == "5.3.1-2", str(d))

    d = cv.decide("5.3.1-9", "2.38.0", "2.39.0")
    check("修订号只递增不重置 -> 5.3.1-10", d["new_version"] == "5.3.1-10", str(d))

    d = cv.decide("5.4.0-1", "2.38.0", "2.39.0", qbt_updated=True)
    check("与 qbt 更新同轮 -> 不重复递增修订号",
          d["changed"] and d["new_version"] == "", str(d))

    d = cv.decide("5.3.1.1", "2.38.0", "2.39.0")
    check("历史四段 + Vue 更新 -> 5.3.1-2", d["new_version"] == "5.3.1-2", str(d))

    d = cv.decide("5.3.1-1", "2.39.0", "2.38.0")
    check("上游更低 -> 不改锁定版本，只告警",
          d["changed"] is False and bool(d["warning"]), str(d))

    print("== render_manifest")
    text = cv.render_manifest(SAMPLE_MANIFEST, "5.3.1-2", "2.38.0", "2.39.0")
    check("只有 Vue 更新：version 改写为 5.3.1-2",
          re.search(r"(?m)^version = 5\.3\.1-2$", text) is not None, text)
    check("只有 Vue 更新：changelog 只保留本次一条",
          "changelog = v5.3.1-2<br>1. VueTorrent 升级 2.38.0 -> 2.39.0" in text, text)
    check("只有 Vue 更新：其它字段原样保留", "display_name = qBittorrent" in text, text)

    text = cv.render_manifest(SAMPLE_MANIFEST_QBT_UPDATED, "5.4.0-1", "2.38.0", "2.39.0",
                              qbt_updated=True)
    check("与 qbt 同轮：version 保持 5.4.0-1",
          re.search(r"(?m)^version = 5\.4\.0-1$", text) is not None, text)
    check("与 qbt 同轮：changelog 追加为第 2 条",
          ("changelog = v5.4.0-1<br>1. 同步上游版本qbittorrent 5.4.0 libtorrent 2.1.3"
           "<br>2. VueTorrent 升级 2.38.0 -> 2.39.0") in text, text)

    messy = SAMPLE_MANIFEST + "changelog = v5.3.1-0<br>1. 历史条目\n"
    text = cv.render_manifest(messy, "5.3.1-2", "2.38.0", "2.39.0")
    check("历史多条 changelog 收敛成一条",
          text.count("changelog =") == 1 and "历史条目" not in text, text)

    print("== 命令行端到端")
    with tempfile.TemporaryDirectory() as tmp:
        manifest = os.path.join(tmp, "manifest")
        version_file = os.path.join(tmp, "vuetorrent.version")
        write(manifest, SAMPLE_MANIFEST)
        write(version_file, "2.38.0\n")

        rc = cv.main(["--manifest", manifest, "--version-file", version_file,
                      "--latest", "2.39.0", "--write"])
        check("--write 返回 0", rc == 0, "rc=%r" % (rc,))
        check("manifest 被改写为 5.3.1-2",
              re.search(r"(?m)^version = 5\.3\.1-2$", read(manifest)) is not None,
              read(manifest))
        check("vuetorrent.version 更新为 2.39.0",
              read(version_file).strip() == "2.39.0", read(version_file))

        after_first = read(manifest)
        rc = cv.main(["--manifest", manifest, "--version-file", version_file,
                      "--latest", "2.39.0", "--write"])
        check("重复执行幂等（不再递增修订号）",
              rc == 0 and read(manifest) == after_first, "rc=%r" % (rc,))

        # 与 qbt 更新同轮：version 由 check_upstream 推进，这里不能再次递增
        write(manifest, SAMPLE_MANIFEST_QBT_UPDATED)
        write(version_file, "2.38.0\n")
        rc = cv.main(["--manifest", manifest, "--version-file", version_file,
                      "--latest", "2.39.0", "--qbt-updated", "true", "--write"])
        check("qbt 同轮：版本号保持 5.4.0-1",
              rc == 0 and re.search(r"(?m)^version = 5\.4\.0-1$", read(manifest)) is not None,
              read(manifest))

        # 缺版本锁定文件时必须失败（不猜测、不静默跳过）
        rc = cv.main(["--manifest", manifest, "--version-file",
                      os.path.join(tmp, "nope.version"),
                      "--latest", "2.39.0", "--write"])
        check("缺 vuetorrent.version -> 退出码 2", rc == 2, "rc=%r" % (rc,))

    print("== 仓库现状")
    repo_version_file = os.path.join(REPO, "vuetorrent.version")
    check("仓库存在 vuetorrent.version", os.path.exists(repo_version_file))
    if os.path.exists(repo_version_file):
        pinned = cv.normalize_version(read(repo_version_file))
        check("vuetorrent.version 是合法版本号: %r" % pinned, bool(pinned))
        with open(os.path.join(REPO, "manifest"), encoding="utf-8") as handle:
            manifest_text = handle.read()
        app_version = re.search(r"(?m)^version\s*=\s*(\S+)\s*$", manifest_text)
        # check_vuetorrent 导入时已把 check_upstream 放进 sys.modules
        cu = sys.modules.get("check_upstream")
        check("manifest version 可被 split_app_version 解析",
              bool(app_version) and cu is not None
              and bool(cu.split_app_version(app_version.group(1))))

    if FAILED:
        print("\n%d 项失败: %s" % (len(FAILED), ", ".join(FAILED)))
        return 1
    print("\nVueTorrent 同步逻辑检查全部通过")
    return 0


if __name__ == "__main__":
    try:
        sys.stdout.reconfigure(errors="replace")
    except Exception:
        pass
    sys.exit(main())