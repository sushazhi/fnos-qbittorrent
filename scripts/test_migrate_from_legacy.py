#!/usr/bin/env python3
"""
本地回归测试：cmd/migrate_from_qbittorrent（appname 改名的历史兼容迁移）。

背景：包标识从 qbittorrent 改成 qBittorrent-VueTorrent 后，fnOS 把新包当成另一个
应用，老用户的数据留在 @appdata/qbittorrent 里。迁移脚本负责把它带过来，这套
行为里有几处「判错了就静默丢用户数据」的地方，必须锁死：

  - 幂等：新目录已有真实任务（BT_backup 非空）绝不能覆盖；
  - 空壳：安装流程生成的默认 qBittorrent.conf 不能被当成「用户已在用」而永久跳过；
  - 旧目录只读：迁移失败/跳过时旧数据必须原样还在；
  - 运行时状态不带过去：.locks 与 config/lockfile 会让新包首次启动/升级中招；
  - 退役守卫：越过截止版本后不再迁移（数值比较，不是字符串比较）；
  - 截止线与 manifest 同步：上游越过截止版本却还留着本脚本就红（防止忘删）；
  - 下载目录不被安装向导默认值冲掉（install_callback 的沿用逻辑）。

运行：python3 scripts/test_migrate_from_legacy.py
（需要 bash；纯临时目录 + 桩脚本，不需要 NAS 凭据）
"""
import os
import re
import shutil
import subprocess
import sys
import tempfile

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
CMD_DIR = os.path.join(REPO, "cmd")
MIGRATE_SRC = os.path.join(CMD_DIR, "migrate_from_qbittorrent")
INSTALL_INIT = os.path.join(CMD_DIR, "install_init")
INSTALL_CALLBACK = os.path.join(CMD_DIR, "install_callback")

NEW_APP = "qBittorrent-VueTorrent"
OLD_APP = "qbittorrent"
MIGRATE_NAME = "migrate_from_qbittorrent"

CONF_REL = "qBittorrent/config/qBittorrent.conf"
BT_REL = "qBittorrent/data/BT_backup"
MARKER = ".migrated_from_qbittorrent"

FAILURES = []
BASH = ""
CYGPATH = ""


# ---------------------------------------------------------------------------
# 断言与辅助
# ---------------------------------------------------------------------------
def check(name, ok, detail=""):
    msg = "  [PASS] " if ok else "  [FAIL] "
    line = msg + name
    if not ok and detail:
        line += "  " + str(detail).replace("\n", " | ")[:400]
    print(line)
    if not ok:
        FAILURES.append(name)


def posix(path):
    """把本地路径转成 bash 看得懂的路径（Windows 上经 cygpath；POSIX 上原样返回）。

    没有 cygpath 时不能直接返回原生路径：cmd/* 里的路径处理是按 POSIX 写的
    （例如 `vol="${vol%%@appdata/*}"`），拿到 `C:\\...\\@appdata\\xxx` 这种反斜杠
    路径时前缀截取会落空，脚本只能退回 `/vol*/@appshare/...` 的 glob，在沙箱里
    一条都匹配不上 —— 表现为「delete：迁移记录已清除」失败，而真机（Linux）根本
    不会走到这条分支。所以这里退化成 MSYS 形态（`C:\\a\\b` → `/c/a/b`）。
    """
    if not CYGPATH:
        return _msys_path(path)
    r = subprocess.run([CYGPATH, "-u", path], capture_output=True,
                       text=True, encoding="utf-8", errors="replace")
    return r.stdout.strip() or path


def _msys_path(path):
    """Windows 原生路径 → MSYS bash 能识别的 /<盘符小写>/... 形态。"""
    p = str(path)
    if re.match(r"^[A-Za-z]:[\\/]", p):
        p = "/" + p[0].lower() + p[2:]
    return p.replace("\\", "/")


def read(path):
    try:
        with open(path, "r", encoding="utf-8", errors="replace") as f:
            return f.read()
    except OSError:
        return ""


def count(dirpath):
    try:
        return len(os.listdir(dirpath))
    except OSError:
        return -1


def write(path, text):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8", newline="\n") as f:
        f.write(text)


# ---------------------------------------------------------------------------
# 沙箱：复刻 fnOS 的 @appdata 布局
#    <root>/vol/@appdata/qbittorrent                 旧包数据
#    <root>/vol/@appdata/qBittorrent-VueTorrent      新包数据（可能不存在）
#    <root>/apps/qBittorrent-VueTorrent/cmd/         生命周期脚本（含迁移脚本）
# ---------------------------------------------------------------------------
def new_sandbox(with_old=True, old_conf_save_path=None):
    root = tempfile.mkdtemp(prefix="qbt-migrate-")
    sb = {
        "root": root,
        "vol": os.path.join(root, "vol"),
        "old": os.path.join(root, "vol", "@appdata", OLD_APP),
        "new": os.path.join(root, "vol", "@appdata", NEW_APP),
        "appdest": os.path.join(root, "vol", "@appcenter", NEW_APP),
        "cmddir": os.path.join(root, "apps", NEW_APP, "cmd"),
        "tmp": os.path.join(root, "pkgtmp"),
        "log": os.path.join(root, "pkg.log"),
        "share": os.path.join(root, "vol", "@appshare", NEW_APP),
        "oldshare": os.path.join(root, "vol", "@appshare", OLD_APP),
    }
    os.makedirs(sb["cmddir"], exist_ok=True)
    os.makedirs(sb["tmp"], exist_ok=True)
    os.makedirs(sb["appdest"], exist_ok=True)
    os.makedirs(sb["share"], exist_ok=True)
    os.makedirs(os.path.join(sb["oldshare"], "downloads"), exist_ok=True)

    if with_old:
        save_path = old_conf_save_path or os.path.join(root, "dl-migrated")
        os.makedirs(save_path, exist_ok=True)
        write(os.path.join(sb["old"], CONF_REL), (
            "[BitTorrent]\n"
            "Session\\DefaultSavePath=%s\n" % posix(save_path) +
            "[Preferences]\n"
            "General\\Locale=zh_CN\n"
            "[WebUI]\n"
            "Address=0.0.0.0\n"
            "Port=8080\n"
            "LocalHostAuth=false\n"
            "Username=admin\n"
            "Password_PBKDF2=@ByteArray(deadbeef)\n"
            "AlternativeUIEnabled=true\n"
            "RootFolder=/vol1/@appcenter/%s/ui/vuetorrent\n" % OLD_APP
        ))
        write(os.path.join(sb["old"], "qBittorrent/config/mcp.conf"),
              '{"enabled":true,"port":8099,"allowDangerous":true}\n')
        write(os.path.join(sb["old"], BT_REL, "a.torrent"), "torrent-a\n")
        write(os.path.join(sb["old"], BT_REL, "a.fastresume"), "resume-a\n")
        write(os.path.join(sb["old"], BT_REL, "b.torrent"), "torrent-b\n")
        # 运行时状态：绝不能被带进新包
        write(os.path.join(sb["old"], ".locks/upgrade.lock"), "9999\n")
        write(os.path.join(sb["old"], "qBittorrent/config/lockfile"), "9999\n")
    shutil.copy2(MIGRATE_SRC, os.path.join(sb["cmddir"], MIGRATE_NAME))
    return sb


def run(sb, program=None, argv=(), appver=None, extra_env=None):
    env = dict(os.environ)
    env.pop("TRIM_APPVER", None)
    env.pop("TRIM_UID", None)
    env.pop("TRIM_GID", None)
    env.update({
        "TRIM_PKGVAR": posix(sb["new"]),
        "TRIM_APPDEST": posix(sb["appdest"]),
        "TRIM_PKGTMP": posix(sb["tmp"]),
        "TRIM_TEMP_LOGFILE": posix(sb["log"]),
        "TRIM_DATA_SHARE_PATHS": posix(sb["share"]),
    })
    if appver is not None:
        env["TRIM_APPVER"] = appver
    if extra_env:
        env.update({k: (posix(v) if os.path.isabs(str(v)) else v) for k, v in extra_env.items()})
    path = program or os.path.join(sb["cmddir"], MIGRATE_NAME)
    # 显式按 UTF-8 解码：脚本输出是中文，Windows 上默认用 GBK 读会直接抛
    # UnicodeDecodeError（CI 是 Linux，默认就是 UTF-8；这里只是让本地也能跑）
    return subprocess.run([BASH, path] + list(argv), capture_output=True, text=True,
                          encoding="utf-8", errors="replace", env=env, cwd=sb["root"])


def cleanup(sb):
    shutil.rmtree(sb["root"], ignore_errors=True)


# ---------------------------------------------------------------------------
# 场景
# ---------------------------------------------------------------------------
def scenario_normal():
    print("[场景1] 正常迁移：旧 profile 复制到新目录，运行时状态被丢掉")
    sb = new_sandbox()
    r = run(sb)
    check("退出码 0", r.returncode == 0, r.stderr)
    check("配置到位", os.path.isfile(os.path.join(sb["new"], CONF_REL)))
    check("配置内容一致",
          read(os.path.join(sb["old"], CONF_REL)) == read(os.path.join(sb["new"], CONF_REL)))
    check("BT_backup 3 项", count(os.path.join(sb["new"], BT_REL)) == 3,
          count(os.path.join(sb["new"], BT_REL)))
    check("mcp.conf 一并迁移", os.path.isfile(os.path.join(sb["new"], "qBittorrent/config/mcp.conf")))
    check("写入迁移标记", os.path.isfile(os.path.join(sb["new"], MARKER)))
    check("标记记录来源", OLD_APP in read(os.path.join(sb["new"], MARKER)))
    check("写入运行记录（@appshare，卸载后仍可查）",
          os.path.isfile(os.path.join(sb["oldshare"], ".migrate.log")))
    check("运行记录不再落在数据目录（会被卸载删掉）",
          not os.path.exists(os.path.join(sb["new"], ".migrate.log")))
    check("旧数据原样保留", os.path.isfile(os.path.join(sb["old"], CONF_REL))
          and count(os.path.join(sb["old"], BT_REL)) == 3)
    check("不带旧 .locks", not os.path.exists(os.path.join(sb["new"], ".locks")))
    check("不带旧 lockfile",
          not os.path.exists(os.path.join(sb["new"], "qBittorrent/config/lockfile")))
    check("无残留临时目录", not os.path.exists(sb["new"] + ".migrating"))
    check("落迁移记录（@appshare 能跨卸载存活）",
          os.path.isfile(os.path.join(sb["oldshare"],
                                     ".migrated_to_" + NEW_APP)))
    cleanup(sb)


def scenario_idempotent():
    print("[场景2] 幂等：新目录已有真实任务时跳过，绝不覆盖")
    sb = new_sandbox()
    mine = os.path.join(sb["new"], BT_REL, "mine.torrent")
    write(mine, "mine\n")
    write(os.path.join(sb["new"], CONF_REL),
          "[BitTorrent]\nSession\\DefaultSavePath=/vol9/other/\n")
    r = run(sb)
    check("退出码 0", r.returncode == 0)
    check("提示判定已迁移", "已迁移" in r.stdout, r.stdout)
    check("新配置未被覆盖", "/vol9/other/" in read(os.path.join(sb["new"], CONF_REL)))
    check("用户种子还在", os.path.isfile(mine))
    check("未写入迁移标记", not os.path.isfile(os.path.join(sb["new"], MARKER)))
    cleanup(sb)


def scenario_shell_profile():
    print("[场景3] 空壳：新目录只有安装生成的默认配置（BT_backup 空）仍迁移")
    sb = new_sandbox()
    write(os.path.join(sb["new"], CONF_REL), (
        "[BitTorrent]\n"
        "Session\\DefaultSavePath=/vol1/@appshare/qbittorrent/downloads/\n"
        "[WebUI]\nPort=8080\nUsername=admin\nPassword_PBKDF2=@ByteArray(newshell)\n"
    ))
    os.makedirs(os.path.join(sb["new"], BT_REL), exist_ok=True)
    r = run(sb)
    check("退出码 0", r.returncode == 0)
    check("提示按空壳继续", "空壳" in r.stdout, r.stdout)
    check("真实配置已带过来", "deadbeef" in read(os.path.join(sb["new"], CONF_REL)))
    check("旧种子已带过来", count(os.path.join(sb["new"], BT_REL)) == 3,
          count(os.path.join(sb["new"], BT_REL)))
    check("标记注明替换了空壳", "REPLACED_SHELL_PROFILE=1" in read(os.path.join(sb["new"], MARKER)))
    cleanup(sb)


def scenario_fresh_install():
    print("[场景4] 全新安装：没有旧目录，正常跳过且不创建新目录")
    sb = new_sandbox(with_old=False)
    r = run(sb)
    check("退出码 0", r.returncode == 0)
    check("提示未发现旧目录", "未发现旧包名" in r.stdout, r.stdout)
    check("新目录未被创建", not os.path.exists(sb["new"]))
    cleanup(sb)


def scenario_old_empty():
    print("[场景5] 旧目录为空：跳过")
    sb = new_sandbox()
    for name in os.listdir(sb["old"]):
        p = os.path.join(sb["old"], name)
        shutil.rmtree(p) if os.path.isdir(p) else os.remove(p)
    r = run(sb)
    check("退出码 0", r.returncode == 0)
    check("提示旧目录为空", "旧数据目录为空" in r.stdout, r.stdout)
    check("未迁移任何内容", not os.path.exists(os.path.join(sb["new"], CONF_REL)))
    cleanup(sb)


def scenario_not_profile():
    print("[场景6] 旧目录里没有 qBittorrent profile：判定不是本应用数据，不误搬")
    sb = new_sandbox()
    shutil.rmtree(os.path.join(sb["old"], "qBittorrent"))
    write(os.path.join(sb["old"], "other/file.txt"), "unrelated\n")
    r = run(sb)
    check("退出码 0", r.returncode == 0)
    check("提示不是本应用数据", "不是本应用数据" in r.stdout, r.stdout)
    check("未复制无关文件", not os.path.exists(os.path.join(sb["new"], "other")))
    cleanup(sb)


def scenario_second_run():
    print("[场景7] 重复执行：第二次识别为已迁移")
    sb = new_sandbox()
    run(sb)
    r2 = run(sb)
    check("第二次退出码 0", r2.returncode == 0)
    check("第二次提示已迁移", "已迁移" in r2.stdout, r2.stdout)
    check("种子数量没有翻倍", count(os.path.join(sb["new"], BT_REL)) == 3,
          count(os.path.join(sb["new"], BT_REL)))
    cleanup(sb)


def scenario_retire_guard():
    print("[场景8] 退役守卫：上游发布 5.3.1 后第二个版本（>5.3.2）时退役")
    cases = [
        ("5.3.1", "MIGRATED"),
        ("5.3.1-1", "MIGRATED"),
        ("5.3.1-9", "MIGRATED"),
        ("5.3.0-3", "MIGRATED"),
        ("", "MIGRATED"),        # 无版本信息时不拦
        ("5.3.2", "MIGRATED"),   # 5.3.1 之后第一个版本：仍在服务范围
        ("5.3.2-1", "MIGRATED"),
        ("5.3.3-1", "SKIPPED"),  # 5.3.1 之后第二个版本：退役
        ("5.3.10-1", "SKIPPED"),  # 数值比较，不是字符串比较
        ("5.4.0-1", "SKIPPED"),
        ("6.0.0", "SKIPPED"),
    ]
    for ver, expect in cases:
        sb = new_sandbox()
        run(sb, appver=ver)
        actual = "MIGRATED" if os.path.isfile(os.path.join(sb["new"], CONF_REL)) else "SKIPPED"
        check("版本 %s -> %s" % (ver or "<空>", expect), actual == expect, actual)
        cleanup(sb)


def scenario_install_init_chain():
    print("[场景9] install_init 调用链（cmd/* 无执行位，靠 bash 执行）")
    sb = new_sandbox()
    shutil.copy2(INSTALL_INIT, os.path.join(sb["cmddir"], "install_init"))
    for name in os.listdir(sb["cmddir"]):
        os.chmod(os.path.join(sb["cmddir"], name), 0o444)   # fnOS 打包后无 x 位
    r = run(sb, program=os.path.join(sb["cmddir"], "install_init"))
    check("install_init 退出码 0", r.returncode == 0, r.stderr)
    check("无执行位也能完成迁移", os.path.isfile(os.path.join(sb["new"], CONF_REL)))
    check("旧种子一并迁移", count(os.path.join(sb["new"], BT_REL)) == 3)
    for name in os.listdir(sb["cmddir"]):
        os.chmod(os.path.join(sb["cmddir"], name), 0o755)   # 让 cleanup 能删
    cleanup(sb)


def scenario_install_callback_save_path():
    print("[场景10] install_callback：迁移来的下载目录不被向导默认值冲掉")
    sb = new_sandbox()
    wizard_dir = os.path.join(sb["root"], "dl-wizard")
    os.makedirs(wizard_dir, exist_ok=True)
    shutil.copy2(INSTALL_CALLBACK, os.path.join(sb["cmddir"], "install_callback"))
    run(sb)                                                  # install_init 的迁移
    migrated_dir = os.path.join(sb["root"], "dl-migrated")
    r = run(sb, program=os.path.join(sb["cmddir"], "install_callback"),
            extra_env={"wizard_save_path": wizard_dir})
    conf = read(os.path.join(sb["new"], CONF_REL))
    check("install_callback 退出码 0", r.returncode == 0, r.stderr)
    # 只比目录名的特征 token（dl-migrated / dl-wizard），不比完整路径：
    # 本机是 Windows，路径在 shell/awk 之间可能被转成 Windows 形态而丢掉分隔符，
    # 那是宿主环境差异，与「沿用还是覆盖」这条判定无关。
    check("沿用迁移带来的下载目录", "dl-migrated" in conf, conf[:300])
    check("未被向导默认值覆盖", "dl-wizard" not in conf, conf[:300])
    check("端口等其它键仍在", "Port=8080" in conf)
    check("RootFolder 指向新包", NEW_APP in conf, conf[:300])

    # 没有迁移标记时：向导值没变 = 飞牛回放，仍沿用配置现值（不能被旧向导值冲掉）
    os.remove(os.path.join(sb["new"], MARKER))
    write(os.path.join(sb["new"], CONF_REL),
          "[BitTorrent]\nSession\\DefaultSavePath=%s\n[WebUI]\nPort=8080\n" % posix(migrated_dir))
    r2 = run(sb, program=os.path.join(sb["cmddir"], "install_callback"),
             extra_env={"wizard_save_path": wizard_dir})
    conf2 = read(os.path.join(sb["new"], CONF_REL))
    check("回放旧向导值不覆盖当前配置", "dl-migrated" in conf2 and "dl-wizard" not in conf2, conf2[:300])
    check("第二次 install_callback 退出码 0", r2.returncode == 0)

    # 用户真的在向导里换了新目录：向导值生效（不能把向导入口整个废掉）
    new_wizard_dir = os.path.join(sb["root"], "dl-wizard-new")
    os.makedirs(new_wizard_dir, exist_ok=True)
    r3 = run(sb, program=os.path.join(sb["cmddir"], "install_callback"),
             extra_env={"wizard_save_path": new_wizard_dir})
    conf3 = read(os.path.join(sb["new"], CONF_REL))
    check("向导里新选的目录生效", "dl-wizard-new" in conf3, conf3[:300])
    check("第三次 install_callback 退出码 0", r3.returncode == 0)
    cleanup(sb)


def scenario_update_with_stale_wizard_save_path():
    """真机事故：更新时向导带回的下载目录（/vol1/1000/Download）不存在，install_init 直接判安装失败。

    目录不存在只能提示：真正决定下载目录的是 install_callback —— 现有配置里的目录
    还在就沿用（别被应用中心回填的旧向导值冲掉），否则才回落默认目录；
    install_init 不许再把更新挡在门外。
    """
    print("[场景10b] 向导带回的旧下载目录不存在：install_init 放行，install_callback 沿用现有目录")
    missing = "/vol1/1000/Download"
    sb = new_sandbox(with_old=False)
    current_dir = os.path.join(sb["root"], "dl-current")
    os.makedirs(current_dir, exist_ok=True)
    write(os.path.join(sb["new"], CONF_REL), (
        "[BitTorrent]\n"
        "Session\\DefaultSavePath=%s\n" % posix(current_dir) +
        "[WebUI]\n"
        "Username=admin\n"
        "Password_PBKDF2=@ByteArray(deadbeef)\n"
        "Port=8080\n"
        "AlternativeUIEnabled=true\n"
    ))
    shutil.copy2(INSTALL_INIT, os.path.join(sb["cmddir"], "install_init"))
    shutil.copy2(INSTALL_CALLBACK, os.path.join(sb["cmddir"], "install_callback"))

    r = run(sb, program=os.path.join(sb["cmddir"], "install_init"),
            extra_env={"wizard_save_path": missing})
    check("install_init 不再因目录不存在失败", r.returncode == 0, r.stdout + r.stderr)
    check("安装日志留下警告便于排查", "不存在" in r.stdout and "继续安装" in r.stdout, r.stdout)

    r2 = run(sb, program=os.path.join(sb["cmddir"], "install_callback"),
             extra_env={"wizard_save_path": missing})
    conf = read(os.path.join(sb["new"], CONF_REL))
    check("install_callback 退出码 0", r2.returncode == 0, r2.stdout + r2.stderr)
    check("沿用现有配置里仍在用的下载目录", "dl-current" in conf, conf[:400])
    check("没有被向导旧值覆盖", "1000/Download" not in conf, conf[:400])

    # 配置里的目录也没了（用户删了目录/换了卷）：回落默认目录，安装照常成功
    shutil.rmtree(current_dir)
    r3 = run(sb, program=os.path.join(sb["cmddir"], "install_callback"),
             extra_env={"wizard_save_path": missing})
    conf3 = read(os.path.join(sb["new"], CONF_REL))
    check("第三次 install_callback 退出码 0", r3.returncode == 0, r3.stdout + r3.stderr)
    check("配置目录也不存在时回落默认下载目录", "downloads" in conf3, conf3[:400])
    check("回落路径也不在向导旧值上", "1000/Download" not in conf3, conf3[:400])
    cleanup(sb)

    # 用户在应用内用文件夹选择器把下载目录改到别处，更新时飞牛回放了一个「仍然存在」的
    # 旧向导目录：不能把用户改过的目录冲回旧路径。
    sb2 = new_sandbox(with_old=False)
    old_wizard_dir = os.path.join(sb2["root"], "dl-old-wizard")
    picked_dir = os.path.join(sb2["root"], "dl-picked")
    os.makedirs(old_wizard_dir, exist_ok=True)
    os.makedirs(picked_dir, exist_ok=True)
    write(os.path.join(sb2["new"], CONF_REL), (
        "[BitTorrent]\n"
        "Session\\DefaultSavePath=%s\n" % posix(picked_dir) +
        "[WebUI]\n"
        "Username=admin\n"
        "Password_PBKDF2=@ByteArray(deadbeef)\n"
        "Port=8080\n"
        "AlternativeUIEnabled=true\n"
    ))
    shutil.copy2(INSTALL_CALLBACK, os.path.join(sb2["cmddir"], "install_callback"))
    for i in (1, 2):
        r4 = run(sb2, program=os.path.join(sb2["cmddir"], "install_callback"),
                 extra_env={"wizard_save_path": old_wizard_dir})
        conf4 = read(os.path.join(sb2["new"], CONF_REL))
        check("第%d次更新：旧向导目录仍存在也不覆盖应用内选定的目录" % i,
              "dl-picked" in conf4 and "dl-old-wizard" not in conf4, conf4[:300])
        check("第%d次 install_callback 退出码 0" % i, r4.returncode == 0, r4.stdout + r4.stderr)
    cleanup(sb2)

    # 全新安装：向导自定义目录不存在也不报错，回落默认目录并照常生成配置
    sb3 = new_sandbox(with_old=False)
    bin_dir = os.path.join(sb3["appdest"], "bin")
    os.makedirs(bin_dir, exist_ok=True)
    # install_callback 按 uname -m 选网关二进制名（CI 的 arm64 作业跑在 aarch64 runner 上），
    # 两种架构名都要放桩，否则在 arm 机器上选不到桩 → 哈希为空 → 按真实错误退出 1。
    for arch in ("amd64", "arm64"):
        stub = os.path.join(bin_dir, "qbittorrent-gateway-%s" % arch)
        write(stub, "#!/bin/sh\ncat >/dev/null\nprintf 'pbkdf2-stub'\n")
        os.chmod(stub, 0o755)
    shutil.copy2(INSTALL_INIT, os.path.join(sb3["cmddir"], "install_init"))
    shutil.copy2(INSTALL_CALLBACK, os.path.join(sb3["cmddir"], "install_callback"))
    r5 = run(sb3, program=os.path.join(sb3["cmddir"], "install_init"),
             extra_env={"wizard_save_path": missing, "wizard_ui_type": "vuetorrent"})
    check("全新安装 install_init 不因目录不存在报错", r5.returncode == 0, r5.stdout + r5.stderr)
    r6 = run(sb3, program=os.path.join(sb3["cmddir"], "install_callback"),
             extra_env={"wizard_save_path": missing, "wizard_ui_type": "vuetorrent"})
    conf5 = read(os.path.join(sb3["new"], CONF_REL))
    check("全新安装 install_callback 退出码 0", r6.returncode == 0, r6.stdout + r6.stderr)
    check("全新安装回落默认下载目录并写入配置",
          "downloads" in conf5 and "1000/Download" not in conf5, conf5[:400])
    cleanup(sb3)


def scenario_default_config_share_dir():
    print("[场景10c] 兜底默认配置的下载/临时目录不能写死 /vol1（多卷系统共享目录可能在别的卷）")
    for name in ("main", "upgrade_callback"):
        src = read(os.path.join(CMD_DIR, name))
        check("%s 默认配置按 SHARE_DIR 生成下载目录" % name,
              r"Session\DefaultSavePath=${SHARE_DIR}/downloads/" in src, name)
        check("%s 默认配置按 SHARE_DIR 生成临时目录" % name,
              r"Session\TempPath=${SHARE_DIR}/temp/" in src, name)
        check("%s 不再写死 /vol1 路径" % name,
              r"Session\DefaultSavePath=/vol1/" not in src and r"Session\TempPath=/vol1/" not in src, name)
    # 整个 cmd/ 里唯一允许出现的 /vol1 是「TRIM_DATA_SHARE_PATHS 缺失/异常」时的 SHARE_DIR 兜底赋值
    # （以及注释）；任何新增的写死卷号路径都会在这里被拦下。
    bad = []
    for name in sorted(os.listdir(CMD_DIR)):
        path = os.path.join(CMD_DIR, name)
        if not os.path.isfile(path):
            continue
        for no, line in enumerate(read(path).splitlines(), 1):
            if "/vol1" not in line:
                continue
            if line.lstrip().startswith("#") or 'SHARE_DIR="/vol1/@appshare/qbittorrent"' in line:
                continue
            bad.append("%s:%d: %s" % (name, no, line.strip()))
    check("cmd/ 里没有写死的 /vol1 路径", not bad, " | ".join(bad))


def scenario_install_callback_fallback():
    print("[场景11] install_callback 兜底：install_init 没跑到也能把数据带过来")
    sb = new_sandbox()
    shutil.copy2(INSTALL_CALLBACK, os.path.join(sb["cmddir"], "install_callback"))
    # 只跑 install_callback（模拟 install_init 未执行）
    os.makedirs(sb["new"], exist_ok=True)
    r = run(sb, program=os.path.join(sb["cmddir"], "install_callback"),
            extra_env={"wizard_save_path": os.path.join(sb["root"], "dl-migrated")})
    check("退出码 0", r.returncode == 0, r.stderr)
    check("种子被带过来", count(os.path.join(sb["new"], BT_REL)) == 3,
          count(os.path.join(sb["new"], BT_REL)))
    check("配置文件是用旧配置改写的", "deadbeef" in read(os.path.join(sb["new"], CONF_REL)))
    cleanup(sb)


def scenario_tombstone():
    print("[场景8b] 卸载重装：迁移记录不能把「数据已被删掉的重装」挡成空任务列表")
    sb = new_sandbox()
    run(sb)
    tomb = os.path.join(sb["oldshare"], ".migrated_to_" + NEW_APP)
    check("首次迁移落迁移记录", os.path.isfile(tomb))
    check("记录里带 BT_backup 条目数（事后可判断搬没搬）",
          "BT_BACKUP_ENTRIES=3" in read(tomb), read(tomb))

    # 模拟「用户卸载新包并选择删除数据」：数据目录被 fnOS 删掉，但迁移记录还在
    shutil.rmtree(sb["new"])
    r = run(sb)
    check("退出码 0", r.returncode == 0, r.stderr)
    check("说明上次迁移的数据已被删除", "已被删除" in r.stdout, r.stdout)
    check("照旧重新导入配置", os.path.isfile(os.path.join(sb["new"], CONF_REL)), r.stdout)
    check("照旧重新导入 3 个种子", count(os.path.join(sb["new"], BT_REL)) == 3,
          count(os.path.join(sb["new"], BT_REL)))

    # 反向：新目录里已有真实任务时，迁移记录 + 第 0 道门必须拦住，不许覆盖
    write(os.path.join(sb["new"], BT_REL, "keep.torrent"), "user-own\n")
    r = run(sb)
    check("已有真实任务时不覆盖", "不会覆盖" in r.stdout or "不覆盖" in r.stdout
          or "已有下载任务" in r.stdout, r.stdout)
    check("用户自己的种子还在",
          os.path.isfile(os.path.join(sb["new"], BT_REL, "keep.torrent")))
    cleanup(sb)


def scenario_uninstall_clears_tombstone():
    print("[场景8d] 卸载「删除数据」时：一次迁移记录必须一并清除，残留目录要清掉")
    sb = new_sandbox()
    run(sb)                      # 先完成一次迁移，落下迁移记录
    tomb = os.path.join(sb["oldshare"], ".migrated_to_" + NEW_APP)
    check("前置：迁移记录已存在", os.path.isfile(tomb))

    shutil.copy2(os.path.join(CMD_DIR, "uninstall_init"),
                 os.path.join(sb["cmddir"], "uninstall_init"))

    # 保留数据：记录也该保留（数据还在，重装时由第 0 道门负责不覆盖）
    r = run(sb, program=os.path.join(sb["cmddir"], "uninstall_init"),
            extra_env={"wizard_data_action": "keep"})
    check("keep：退出码 0", r.returncode == 0, r.stderr)
    check("keep：数据目录保留", os.path.isdir(sb["new"]))
    check("keep：迁移记录保留", os.path.isfile(tomb))

    # 删除数据：数据目录与迁移记录都要消失，否则重装后迁移会被记录挡住
    r = run(sb, program=os.path.join(sb["cmddir"], "uninstall_init"),
            extra_env={"wizard_data_action": "delete"})
    check("delete：退出码 0", r.returncode == 0, r.stderr)
    check("delete：数据目录已删除", not os.path.exists(sb["new"]), r.stdout)
    check("delete：迁移记录已清除", not os.path.exists(tomb), r.stdout)

    # 删完之后重装必须能重新导入（这是用户实际踩到的链路）
    r = run(sb)
    check("重装后重新导入", r.returncode == 0
          and os.path.isfile(os.path.join(sb["new"], CONF_REL)), r.stdout)
    cleanup(sb)


def scenario_share_backup_source():
    print("[场景8c] 旧包已被卸载：只剩 @appshare/qbittorrent/.data_backup 也能救回数据")
    sb = new_sandbox()
    # 把旧包的活动数据目录搬进共享备份，再删掉 @appdata/qbittorrent（模拟卸载旧包）
    backup = os.path.join(sb["oldshare"], ".data_backup")
    os.makedirs(backup, exist_ok=True)
    for name in os.listdir(sb["old"]):
        src = os.path.join(sb["old"], name)
        dst = os.path.join(backup, name)
        shutil.move(src, dst)
    os.rmdir(sb["old"])
    r = run(sb)
    check("退出码 0", r.returncode == 0)
    check("提示改用共享备份", "共享备份" in r.stdout, r.stdout)
    check("配置从备份恢复", "deadbeef" in read(os.path.join(sb["new"], CONF_REL)))
    check("种子从备份恢复", count(os.path.join(sb["new"], BT_REL)) == 3,
          count(os.path.join(sb["new"], BT_REL)))
    check("标记记录来源类型", "MIGRATED_SOURCE_TYPE=share-backup"
          in read(os.path.join(sb["new"], MARKER)))
    check("备份目录未被删改", os.path.isdir(os.path.join(backup, "qBittorrent")))
    cleanup(sb)


# 退役清单：与 README「退役条件」一节的表格逐条对应。越过截止版本时由 CI 打印出来，
# 提醒一次做完 —— README 那几项（5-9）是最容易漏的：代码删了、文档还在，下一个人
# 就会照着文档去找一个不存在的脚本。
RETIRE_CHECKLIST = [
    "1) cmd/migrate_from_qbittorrent：删除整个脚本",
    "2) cmd/install_init「[1] 旧包名数据迁移」段、cmd/install_callback 兜底调用段：删除",
    "3) cmd/upgrade_init 迁移段（含「必须在备份之前」注释）：删除",
    "4) scripts/test_migrate_from_legacy.py + .github/workflows 测试清单里那一行：删除",
    "5) README「退役条件」「退役清单」两块：删除",
    "6) README「🏷️ 包名变更与旧数据继承」：删迁移机制/双数据源/安全边界/排查命令，保留目录对照表",
    "7) README「历史四段版本 5.3.1.0」引用块：删除",
    "8) README「🧪 本地回归测试」：删掉 test_migrate_from_legacy.py 那一行",
    "9) README「📁 项目结构」：删掉 cmd/migrate_from_qbittorrent 那一行",
]


def scenario_retire_deadline_sync():
    print("[场景13] 退役截止线与 manifest / README 同步：到期没删就红")
    text = read(MIGRATE_SRC)
    m = re.search(r'(?m)^MIGRATE_UNTIL_UPSTREAM="([0-9.]+)"', text)
    check("脚本里声明了 MIGRATE_UNTIL_UPSTREAM", m is not None)
    deadline = m.group(1) if m else ""
    # 截止版本 = 上游 5.3.1 之后的第一个版本（5.3.2）；越过它（5.3.3 / 5.4.0 …）即退役。
    # 锁定这个值：改截止线是发版策略决定，必须同时改 README 与这里的用例。
    check("截止版本 = 5.3.2（5.3.1 后第二个版本起退役）", deadline == "5.3.2", deadline)

    mf = re.search(r'(?m)^version\s*=\s*(\S+)', read(os.path.join(REPO, "manifest")))
    version = mf.group(1) if mf else ""
    upstream = version.split("-")[0]

    def segs(v):
        return tuple(int(x) for x in v.split(".")[:3] if x.isdigit())

    within = bool(upstream) and bool(deadline) and segs(upstream) <= segs(deadline)
    check("manifest 版本可解析（%s）" % version, bool(upstream), version)
    if within:
        check("上游版本 %s 仍在迁移窗口内（越过 %s 必须按清单退役）" % (upstream, deadline), True)
    else:
        check("上游版本 %s 仍在迁移窗口内（越过 %s 必须按清单退役）" % (upstream, deadline),
              False, "已到退役点，按下面清单同步退役（含 README）")
        for item in RETIRE_CHECKLIST:
            print("         " + item)

    # 文档同步：脚本还在，README 就必须还留着退役说明（防止只删文档、忘删代码）
    readme = read(os.path.join(REPO, "README.md"))
    check("README 仍记录退役条件与清单（与脚本同在）",
          "MIGRATE_UNTIL_UPSTREAM" in readme and "退役清单" in readme,
          "README 缺少退役说明")


def scenario_unreadable_source():
    print("[场景14] 跨应用 uid 隔离：旧数据读不到时报错，并给出免 root 的手工投放指引")
    text = read(MIGRATE_SRC)
    # 真机教训：早期版本先 ls 判空、再决定要不要迁；而 fnOS 下新应用 uid 读旧目录时
    # ls 直接失败 → 输出为空 → 被判成「旧目录为空」→ SKIP 后 exit 0，
    # 用户装完只看到空任务列表，日志里连一句警告都没有。
    check("脚本有可读性探测函数", "probe_source()" in text)
    check("读不到时置 MIGRATE_UNREADABLE", "MIGRATE_UNREADABLE=1" in text)
    check("读不到时返回非 0（不再静默 exit 0）", 'trace FAIL "source-unreadable"' in text)

    # 免 root 通道：@appshare/<旧包名> 是 trimacl 且 fnOS 会把新应用用户授权进去
    # （config/resource 的 data-share 声明），所以用户在文件管理器里复制即可，
    # 不需要 root、不需要终端，也不会随迁移退役而失效。
    check("支持用户手工投放到 @appshare 的快照", "find_user_dropped_snapshot()" in text)
    for cand in (".legacy-import", "manual-backup", ".migrate-previous"):
        check("识别投放位置 %s" % cand, cand in text)
    check("指引里写明文件管理器的投放路径", ".legacy-import/${PROFILE_SUBDIR}/" in text)
    check("指引里不再依赖 root 救援脚本", "migrate_legacy_rescue" not in text)

    # 真机事故：投放位置曾用 .data_backup，而 upgrade_init 每次升级都 rm -rf 它，
    # 用户投放的数据升级一次就被清空。必须换成升级流程不碰的目录，且首选在前。
    check("首选投放位置不是 .data_backup",
          text.find('"${share}/.legacy-import"') < text.find('"${share}/.data_backup"'),
          "legacy-import 必须排在 .data_backup 之前")
    check("注释说明了 .data_backup 会被升级清空", "upgrade_init" in text and "rm -rf" in text)

    # 真机事故：旧目录「读不到」时曾直接 return 1，导致投放区根本没被检查 —— 投放白做。
    # 现在必须「读不到也继续找投放区」。
    pick_body_start = text.find("pick_source() {")
    pick_body_end = text.find("\n}", pick_body_start)
    pick_body = text[pick_body_start:pick_body_end] if pick_body_start > 0 else ""
    check("读不到时仍继续查找投放区",
          "MIGRATE_UNREADABLE=1" in pick_body and "find_user_dropped_snapshot" in pick_body,
          "pick_source 内应同时有 MIGRATE_UNREADABLE 与投放区查找")

    # install_init 必须把「数据没迁过来」写进安装日志
    init = read(INSTALL_INIT)
    check("install_init 失败时会报错", "旧包名（qbittorrent）数据迁移未完成" in init)

    # root 救援脚本按设计不进入交付物（会随迁移一起退役，且商店用户拿不到 root）
    rescue = os.path.join(CMD_DIR, "migrate_legacy_rescue.sh")
    check("交付物里不含 root 救援脚本", not os.path.isfile(rescue), rescue)


def scenario_share_drop_channel():
    print("[场景15] 免 root 通道：用户把旧 profile 投放到 @appshare 后能自动迁移")
    sb = new_sandbox()
    # 模拟「旧 @appdata 读不到」：直接删掉，只留用户投放到共享目录的快照
    drop = os.path.join(sb["oldshare"], ".data_backup")
    os.makedirs(drop, exist_ok=True)
    for name in os.listdir(sb["old"]):
        src = os.path.join(sb["old"], name)
        dst = os.path.join(drop, name)
        shutil.move(src, dst)
    os.rmdir(sb["old"])

    r = run(sb)
    check("退出码 0", r.returncode == 0, r.stderr)
    check("识别到用户投放的快照", "共享备份" in r.stdout or "快照" in r.stdout, r.stdout[:300])
    check("配置迁移成功", "deadbeef" in read(os.path.join(sb["new"], CONF_REL)))
    check("种子迁移成功", count(os.path.join(sb["new"], BT_REL)) == 3,
          count(os.path.join(sb["new"], BT_REL)))
    check("投放的旧快照未被删改", os.path.isdir(os.path.join(drop, "qBittorrent")))
    cleanup(sb)

    # 用户投放到 manual-backup 也应被识别
    sb = new_sandbox()
    drop = os.path.join(sb["oldshare"], "manual-backup")
    os.makedirs(drop, exist_ok=True)
    for name in os.listdir(sb["old"]):
        shutil.move(os.path.join(sb["old"], name), os.path.join(drop, name))
    os.rmdir(sb["old"])
    r = run(sb)
    check("manual-backup 投放也能迁移", r.returncode == 0
          and "deadbeef" in read(os.path.join(sb["new"], CONF_REL)), r.stdout[:300])
    cleanup(sb)


def scenario_guard_before_source():
    print("[场景16] 保护顺序：新目录已有数据时，即使源不可读也必须零写入")
    # 真机事故：源不可读时脚本 exit 1，而「新目录已有数据就不动」的判定排在选源之后，
    # 于是这道保护被跳过 —— 用户手工搬进来的数据被默认配置覆盖，表现为「数据又没了」。
    text = read(MIGRATE_SRC)
    pos_guard = text.find('trace SKIP "already-migrated"')
    pos_pick = text.find('pick_source "$OLD_DATA_DIR"')
    check("「已迁移」保护位于选源之前", 0 < pos_guard < pos_pick,
          "guard=%d pick=%d" % (pos_guard, pos_pick))
    check("保护只按 BT_backup 判定（is_shell_profile）",
          "! is_shell_profile \"$NEW_DATA_DIR\"" in text)

    # 行为验证：新目录有种子 + 旧目录不可读（这里用「不存在」模拟不可用），
    # 必须走 already-migrated，而不是报错或覆盖
    sb = new_sandbox(with_old=False)
    mine = os.path.join(sb["new"], BT_REL, "mine.torrent")
    write(mine, "mine\n")
    write(os.path.join(sb["new"], CONF_REL),
          "[BitTorrent]\nSession\\DefaultSavePath=/vol9/mine/\n")
    r = run(sb)
    check("退出码 0", r.returncode == 0, r.stderr)
    check("判定为已迁移", "已迁移" in r.stdout or "已在使用" in r.stdout, r.stdout[:300])
    check("用户配置未被覆盖", "/vol9/mine/" in read(os.path.join(sb["new"], CONF_REL)))
    check("用户种子还在", os.path.isfile(mine))
    cleanup(sb)

    # 反向：新目录是空壳 + 源可用 -> 正常迁移（保护不能误伤正常流程）
    sb = new_sandbox()
    write(os.path.join(sb["new"], CONF_REL), "[BitTorrent]\n")
    os.makedirs(os.path.join(sb["new"], BT_REL), exist_ok=True)
    r = run(sb)
    check("空壳时仍会迁移", r.returncode == 0
          and "deadbeef" in read(os.path.join(sb["new"], CONF_REL)), r.stdout[:300])
    cleanup(sb)


def scenario_main_start_hook():
    print("[场景17] cmd/main start 必须触发迁移（否则「停止再启动」这条指引是假的）")
    main = read(os.path.join(CMD_DIR, "main"))
    # 真机事故：迁移只挂在 install_init / install_callback / upgrade_init 上，
    # 而用户按 README 指引「把数据投放到 @appshare 后停止再启动」只跑 main start，
    # 不会触发任何安装钩子 —— 投放完成、start 之后 BT_backup 仍为空，.migrate.log 都没生成。
    check("main 里引用了迁移脚本", "migrate_from_qbittorrent" in main)
    start_pos = main.find("start)")
    hook_pos = main.find('MIGRATE_BIN="${SCRIPT_DIR}/migrate_from_qbittorrent"')
    check("迁移调用位于 start 分支内", start_pos > 0 and hook_pos > start_pos,
          "start=%d hook=%d" % (start_pos, hook_pos))
    check("调用是 bash 执行（cmd/* 无执行位）", 'bash "$MIGRATE_BIN"' in main)
    # 不能挡住启动：迁移失败只提示，不应 exit
    seg = main[hook_pos:hook_pos + 600] if hook_pos > 0 else ""
    check("迁移失败不阻断启动", "|| echo" in seg and "exit" not in seg.split("\n")[0],
          seg[:120])

    # 其它钩子仍在（安装/升级路径不能丢）
    for f, label in (("install_init", "install_init"), ("install_callback", "install_callback"),
                     ("upgrade_init", "upgrade_init")):
        check("%s 仍调用迁移" % label, "migrate_from_qbittorrent" in read(os.path.join(CMD_DIR, f)))


def scenario_realworld_fixes():
    print("[场景18] 真机三处致命 bug 的回归防护")
    text = read(MIGRATE_SRC)

    # Bug 1：临时目录放在 @appdata 同级。@appdata 是 drwxr-xr-x root:root，
    # 应用用户建不出 <new>.migrating → mkdir 失败 → 一路报 copy-failed。
    check("临时目录在数据目录内部（应用可写）",
          'STAGE_DIR="${NEW_DATA_DIR}/.migrating"' in text,
          "不能再用 ${NEW_DATA_DIR}.migrating（@appdata 对应用用户不可写）")

    # Bug 2：cp -a 保留源 ACL（user::---），复制后属主自己都进不去 → 条目数 0。
    # 必须用 cp -r + 显式 chmod。
    check("复制用 cp -r（不继承 ACL）", 'cp -r "${src}/."' in text)
    check("复制后显式补属主权限",
          "find \"$dst\" -type d -exec chmod u+rwx" in text)
    # 落位路径也不能用 cp -a
    check("落位不用 cp -a", 'cp -a "${STAGE_DIR}/."' not in text)

    # Bug 3：错误被 2>/dev/null 吞掉，日志只剩 copy-failed。
    check("log() 同时写进 .migrate.log", "[LOG]" in text and ".migrate.log" in text)
    check("复制失败会打印条目数对比", "BT_backup ${dst_bt}/${src_bt}" in text)

    # ACL 自愈必须在 verify 之前（原来排在后面永远跑不到）
    pos_acl = text.find("qbt_repair_profile_acls")
    pos_verify = text.find('if ! verify_stage')
    check("ACL 自愈在 verify_stage 之前", 0 < pos_acl < pos_verify,
          "acl=%d verify=%d" % (pos_acl, pos_verify))

    # stage 在数据目录内时逐项落位，避免自复制递归
    check("stage 在数据目录内时逐项落位", "逐项落位" in text)


# 改名遗留：这些文件里不能再出现写死的旧包名路径。迁移脚本本身例外（它的工作就是
# 读旧目录），文档/测试用桩路径也例外。
LEGACY_SCAN_FILES = [
    "cmd/main",
    "cmd/install_init",
    "cmd/install_callback",
    "cmd/upgrade_init",
    "cmd/upgrade_callback",
    "cmd/config_callback",
    "cmd/config_init",
    "cmd/uninstall_callback",
    "cmd/uninstall_init",
    "app/ui/config",
    "manifest",
    "gateway/core.go",
    "gateway/inject.go",
    "gateway/proxy.go",
]
LEGACY_SCAN_PATTERNS = [
    "/app/qbittorrent/",
    "qbittorrent.sock",
    "/var/apps/qbittorrent",
    # 带斜杠才是真的在拼路径；不带斜杠的写法允许出现在「旧数据在 @appdata/qbittorrent」
    # 这类给用户看的提示文字里
    "@appdata/qbittorrent/",
    "@appcenter/qbittorrent/",
]


def scenario_no_legacy_paths():
    print("[场景12] 改名遗留：产品文件里不再写死旧包名路径")
    for rel in LEGACY_SCAN_FILES:
        path = os.path.join(REPO, rel.replace("/", os.sep))
        text = read(path)
        hits = [p for p in LEGACY_SCAN_PATTERNS if p in text]
        check("%s 无旧包名路径" % rel, not hits, "命中 %s" % hits)


def main():
    global BASH, CYGPATH
    # 控制台按 UTF-8 输出（Windows 默认 GBK 会把中文用例名打成乱码）
    try:
        sys.stdout.reconfigure(encoding="utf-8", errors="replace")
    except Exception:
        pass
    if not os.path.isfile(MIGRATE_SRC):
        print("缺少 cmd/migrate_from_qbittorrent，测试无法进行")
        return 1
    BASH = shutil.which("bash") or ""
    if not BASH:
        print("SKIP: 未找到 bash（这些用例需要 POSIX shell），跳过")
        return 0
    CYGPATH = shutil.which("cygpath") or ""

    scenario_normal()
    scenario_idempotent()
    scenario_shell_profile()
    scenario_fresh_install()
    scenario_old_empty()
    scenario_not_profile()
    scenario_second_run()
    scenario_retire_guard()
    scenario_tombstone()
    scenario_uninstall_clears_tombstone()
    scenario_share_backup_source()
    scenario_retire_deadline_sync()
    scenario_unreadable_source()
    scenario_share_drop_channel()
    scenario_guard_before_source()
    scenario_main_start_hook()
    scenario_realworld_fixes()
    scenario_install_init_chain()
    scenario_install_callback_save_path()
    scenario_update_with_stale_wizard_save_path()
    scenario_default_config_share_dir()
    scenario_install_callback_fallback()
    scenario_no_legacy_paths()

    print("")
    if FAILURES:
        print("结果: %d 项失败" % len(FAILURES))
        for name in FAILURES:
            print("  - " + name)
        return 1
    print("结果: 全部通过")
    return 0


if __name__ == "__main__":
    sys.exit(main())
