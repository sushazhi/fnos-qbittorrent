#!/usr/bin/env python3
"""
本地回归测试：cmd/profile_acl.sh（profile 权限 / 实例锁自愈）。

这两件事曾各自写在不同脚本里，升级路径漏了默认 ACL 修复 → 用户升级后
qBittorrent 写出的 lockfile 属主自己都读不了，启动 1 秒静默退出，
再被启动脚本误报成"端口 8080 被占用"。本测试锁死修复口径。

运行：python3 scripts/test_profile_acl.py
"""
import os
import shutil
import subprocess
import sys
import tempfile

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
HELPER = os.path.join(REPO, "cmd", "profile_acl.sh")
FAILURES = []


def check(name, ok, detail=""):
    print(("  [PASS] " if ok else "  [FAIL] ") + name + (("  " + str(detail)) if detail and not ok else ""))
    if not ok:
        FAILURES.append(name)


def run_helper(data_dir, funcs):
    """在子 shell 里 source 脚本并调用若干函数，返回 (stdout, rc)。"""
    script = ". %s\n%s\n" % (
        subprocess.list2cmdline([HELPER]).replace("\\", "/"),
        "\n".join("%s %s" % (f, subprocess.list2cmdline([data_dir]).replace("\\", "/")) for f in funcs),
    )
    # 上面的 list2cmdline 只为转义；POSIX 下统一走 shlex
    import shlex
    script = ". %s\n%s\n" % (
        shlex.quote(HELPER),
        "\n".join("%s %s" % (f, shlex.quote(data_dir)) for f in funcs),
    )
    # 脚本输出是中文：Windows 上 text=True 会按本地代码页（GBK）解码，
    # UTF-8 字节会被解成乱码，日志类断言全部误判失败。显式按 UTF-8 解码。
    r = subprocess.run(["bash", "-c", script], capture_output=True, text=True,
                       encoding="utf-8", errors="replace")
    return r.stdout, r.returncode, r.stderr


def bash_has_ps():
    """当前 bash 里有没有 ps：qbt_clean_profile_lock 靠 `ps -p` 判断锁是否仍被持有。

    没有 ps 的环境（部分精简的 MSYS/容器）里脚本会把所有锁都当残留清掉，
    「存活锁被保留」这类断言在那种环境下不可能成立，直接跳过而不是报失败。
    """
    try:
        r = subprocess.run(["bash", "-c", "command -v ps >/dev/null 2>&1"],
                           capture_output=True, text=True)
        return r.returncode == 0
    except OSError:
        return False


def acl_of_dir(path):
    r = subprocess.run(["getfacl", "-p", path], capture_output=True, text=True)
    return r.stdout


def acl_of_file(path):
    r = subprocess.run(["getfacl", "-p", path], capture_output=True, text=True)
    for line in r.stdout.splitlines():
        if line.startswith("user::"):
            return line.split(":", 2)[2]
    return ""


def make_profile(port=8080):
    root = tempfile.mkdtemp(prefix="qbt-acl-")
    data = os.path.join(root, "appdata")
    cfg_dir = os.path.join(data, "qBittorrent", "config")
    data_dir = os.path.join(data, "qBittorrent", "data", "BT_backup")
    os.makedirs(cfg_dir)
    os.makedirs(data_dir)
    with open(os.path.join(cfg_dir, "qBittorrent.conf"), "w", encoding="utf-8") as f:
        f.write("[WebUI]\nPort=%d\n" % port)
    with open(os.path.join(data_dir, "abc.torrent"), "w", encoding="utf-8") as f:
        f.write("dummy")
    return root, data, cfg_dir, data_dir


def test_repair_acl():
    """default:user::--- 与被剥掉属主权限的文件都必须修回来，且不动 group:Users。"""
    if not (shutil.which("getfacl") and shutil.which("setfacl")):
        print("  [SKIP] 环境无 getfacl/setfacl")
        return
    root, data, cfg_dir, bt_dir = make_profile()
    try:
        probe = subprocess.run(["setfacl", "-m", "d:u::---", cfg_dir], capture_output=True, text=True)
        if probe.returncode != 0:
            print("  [SKIP] 文件系统不支持 ACL")
            return
        subprocess.run(["setfacl", "-m", "d:u::---", bt_dir], check=False)
        # group:Users 是 fnOS 的授权组；非 fnOS 环境（如 GitHub runner）没有这个组，
        # setfacl 会直接失败。这条断言只在组真实存在时才有意义。
        grp = subprocess.run(["setfacl", "-m", "g:Users:rw-", cfg_dir], capture_output=True, text=True)
        has_users_group = grp.returncode == 0

        lock = os.path.join(cfg_dir, "lockfile")
        with open(lock, "w", encoding="utf-8") as f:
            f.write("999999\nqbittorrent-nox\nhost\nuuid\n")
        subprocess.run(["chmod", "000", lock], check=False)
        subprocess.run(["setfacl", "-m", "u::---", lock], check=False)

        out, rc, err = run_helper(data, ["qbt_repair_profile_acls"])
        check("退出码为 0", rc == 0, err)
        check("config 默认 ACL 已修复", "default:user::rw-" in acl_of_dir(cfg_dir), acl_of_dir(cfg_dir))
        check("BT_backup 默认 ACL 已修复", "default:user::rw-" in acl_of_dir(bt_dir), acl_of_dir(bt_dir))
        check("文件属主可读", acl_of_file(lock) != "---", acl_of_file(lock))
        if has_users_group:
            check("fnOS 的 group:Users 授权保留", "group:Users:rw-" in acl_of_dir(cfg_dir), acl_of_dir(cfg_dir))
        else:
            print("  [SKIP] 本机无 Users 组（非 fnOS 环境），跳过 group 授权保留断言")
        check("有修复日志", "已修复" in out, out)
    finally:
        shutil.rmtree(root, ignore_errors=True)


def test_clean_lock():
    """死 PID 的 lockfile 要删掉；被存活进程持有的要保留。"""
    root, data, cfg_dir, _ = make_profile()
    try:
        lock = os.path.join(cfg_dir, "lockfile")
        with open(lock, "w", encoding="utf-8") as f:
            f.write("999999\nqbittorrent-nox\nhost\nuuid\n")
        out, rc, err = run_helper(data, ["qbt_clean_profile_lock"])
        check("死 PID 锁被清理", not os.path.exists(lock), out + err)
        check("清理有日志", "已清理残留实例锁" in out, out)

        if not bash_has_ps():
            print("  [SKIP] 本机 bash 没有 ps，无法验证「存活锁被保留」（脚本会把锁当残留清掉）")
            return

        # 用当前 python 进程的 PID 冒充存活持有者
        os.makedirs(cfg_dir, exist_ok=True)
        with open(lock, "w", encoding="utf-8") as f:
            f.write("%d\nqbittorrent-nox\nhost\nuuid\n" % os.getpid())
        out2, _, _ = run_helper(data, ["qbt_clean_profile_lock"])
        check("存活持有的锁被保留", os.path.exists(lock), out2)
        check("保留时给出提示", "仍被存活进程" in out2, out2)
    finally:
        shutil.rmtree(root, ignore_errors=True)


def test_ensure_exec_bits():
    """qbt_ensure_exec_bits：0666 打包产物补回可执行位（网关靠 x 位才会被拉起）"""
    import shlex
    root = tempfile.mkdtemp(prefix="qbt-exec-")
    try:
        bindir = os.path.join(root, "bin")
        cmddir = os.path.join(root, "cmd")
        os.makedirs(bindir)
        os.makedirs(cmddir)
        files = {
            "gateway": os.path.join(bindir, "qbittorrent-gateway-amd64"),
            "nox": os.path.join(bindir, "qbittorrent-nox"),
            "main": os.path.join(cmddir, "main"),
        }
        for p in files.values():
            with open(p, "w", encoding="utf-8") as f:
                f.write("#!/bin/sh\nexit 0\n")
            os.chmod(p, 0o644)  # 模拟 fnpack 在 Windows 上写出的无 x 位文件

        # 先问一下 bash：这些文件在它眼里本来是不是可执行的。
        # 为什么要问：Windows/Cygwin 没有 POSIX x 位模型，0644 也可能被判为可执行，
        # 那样 helper 就不需要（也不会）补位。断言必须按真实前提来，否则换个平台就红。
        probe = (
            "for f in %s; do [ -x \"$f\" ] && echo \"PRE_X $f\" || echo \"PRE_NO $f\"; done\n"
            % " ".join(shlex.quote(p) for p in files.values())
        )
        pre = subprocess.run(["bash", "-c", probe], capture_output=True, text=True).stdout
        need_fix = any(line.startswith("PRE_NO ") for line in pre.splitlines())

        # 断言全部在 bash 里做（[ -x ]），避免 Windows 上 os.access 语义不同导致误判
        script = (
            ". %s\n"
            "qbt_ensure_exec_bits %s %s\n"
            "for f in %s; do [ -x \"$f\" ] && echo \"X_OK $f\" || echo \"NO_X $f\"; done\n"
            % (shlex.quote(HELPER), shlex.quote(bindir), shlex.quote(cmddir),
               " ".join(shlex.quote(p) for p in files.values()))
        )
        r = subprocess.run(["bash", "-c", script], capture_output=True, text=True)
        check("退出码为 0", r.returncode == 0, r.stderr)
        if need_fix:
            check("有补位日志", "已补可执行位" in r.stdout, r.stdout)
        else:
            check("平台本身认为已可执行，无需补位（跳过补位日志断言）", True)
        for name, p in files.items():
            check("%s 可执行（[ -x ] 为真）" % name, ("X_OK " + p) in r.stdout, r.stdout)

        # 幂等：已经是可执行的文件不再重复统计，也不该报错
        r2 = subprocess.run(["bash", "-c", script], capture_output=True, text=True)
        check("重复调用退出码为 0", r2.returncode == 0, r2.stderr)
        check("重复调用不再报补位", "已补可执行位" not in r2.stdout, r2.stdout)

        # 目录不存在时静默跳过（生命周期脚本可能在裁剪过的环境里调用）
        r3 = subprocess.run(["bash", "-c", ". %s\nqbt_ensure_exec_bits %s\n" % (
            shlex.quote(HELPER), shlex.quote(os.path.join(root, "nope")))],
            capture_output=True, text=True)
        check("目录不存在时退出码为 0", r3.returncode == 0, r3.stderr)
    finally:
        shutil.rmtree(root, ignore_errors=True)


def main():
    print("profile_acl.sh 回归测试")
    print("=" * 60)
    for fn in (test_repair_acl, test_clean_lock, test_ensure_exec_bits):
        print(fn.__name__ + "  " + (fn.__doc__ or "").strip())
        fn()
    print("=" * 60)
    if FAILURES:
        print("失败 %d 项：%s" % (len(FAILURES), ", ".join(FAILURES)))
        return 1
    print("全部通过")
    return 0


if __name__ == "__main__":
    sys.exit(main())
