#!/usr/bin/env python3
"""
本地回归测试：cmd/webui_cred.sh（WebUI 账号密码「后写者赢」判定）。

背景：账号密码有两个入口 —— 飞牛「应用设置」和 qBittorrent 自己的 WebUI
（VueTorrent → 设置 → WebUI）。历史行为是应用侧每次都把向导里的旧值重写进
conf，于是用户在 WebUI 里改完密码，下次保存设置又被压回去（「VUE 里改无效」）。

本测试锁定现在的判定规则：
  - 记录缺失 → 只补种，不改写；
  - 向导值 == 记录 → 不改写（用户在 WebUI 里改的值保住）；
  - 向导值 != 记录 → 改写，并把记录更新为写入值。

运行：python3 scripts/test_webui_cred.py
（需要 bash 与 awk，Windows 下用 Git 的 usr/bin）
"""

import os
import subprocess
import sys
import tempfile

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
LIB = os.path.join(REPO, "cmd", "webui_cred.sh")
FAILURES = []

CONF = """[BitTorrent]
Session\\DefaultSavePath=/downloads/

[WebUI]
Address=0.0.0.0
Port=8080
Username=qbt
Password_PBKDF2=pbkdf2_current
"""

LEGACY_CONF = """[Preferences]
WebUI\\Username=legacyuser
WebUI\\Password_PBKDF2=pbkdf2_legacy
"""


def check(name, ok, detail=""):
    print(("  [PASS] " if ok else "  [FAIL] ") + name + (("  " + str(detail)) if detail and not ok else ""))
    if not ok:
        FAILURES.append(name)


def run_bash(script, tmp):
    env = dict(os.environ)
    env["TRIM_PKGVAR"] = tmp
    env["LC_ALL"] = "C.UTF-8"
    r = subprocess.run(["bash", "-c", script], capture_output=True, text=True, env=env)
    return r.stdout.strip().replace("\r", ""), r.stderr


def write_conf(tmp, text, name="qBittorrent.conf"):
    path = os.path.join(tmp, name)
    with open(path, "w", encoding="utf-8") as f:
        f.write(text)
    return path


def test_conf_get():
    """A. 读 conf：5.x 段内裸键优先，历史 WebUI\\ 写法回退"""
    tmp = tempfile.mkdtemp(prefix="cred-get-")
    try:
        conf = write_conf(tmp, CONF)
        out, err = run_bash(
            '. "%s"; webui_conf_get "%s" Username; echo "|"; webui_conf_get "%s" Password_PBKDF2'
            % (LIB, conf, conf), tmp)
        parts = out.split("|")
        check("A1 读到 [WebUI] 段内用户名", parts[0].strip() == "qbt", out + err)
        check("A2 读到 [WebUI] 段内密码哈希", parts[1].strip() == "pbkdf2_current", out + err)

        legacy = write_conf(tmp, LEGACY_CONF, "legacy.conf")
        out2, err2 = run_bash('. "%s"; webui_conf_get "%s" Username' % (LIB, legacy), tmp)
        check("A3 历史写法也能读到", out2 == "legacyuser", out2 + err2)

        out3, _ = run_bash('. "%s"; webui_conf_get "%s" NoSuchKey' % (LIB, conf), tmp)
        check("A4 缺键返回空", out3 == "", out3)
    finally:
        subprocess.run(["rm", "-rf", tmp])


def test_mark_roundtrip():
    """B. 记录文件的写入 / 读取 / 补种"""
    tmp = tempfile.mkdtemp(prefix="cred-mark-")
    try:
        conf = write_conf(tmp, CONF)
        out, err = run_bash(
            '. "%s"; webui_mark_put "u1" "h1"; webui_mark_exists && echo yes; '
            'webui_mark_get Username; webui_mark_get Password_PBKDF2' % LIB, tmp)
        check("B1 记录写入后可读", out.splitlines()[-2:] == ["u1", "h1"], out + err)
        check("B2 记录存在性判断", "yes" in out.splitlines()[:1], out)

        out2, err2 = run_bash(
            '. "%s"; rm -f "$WEBUI_CRED_MARK"; webui_mark_seed_from_conf "%s"; '
            'webui_mark_get Username; webui_mark_get Password_PBKDF2' % (LIB, conf), tmp)
        check("B3 补种取自 conf", out2.splitlines()[-2:] == ["qbt", "pbkdf2_current"], out2 + err2)
    finally:
        subprocess.run(["rm", "-rf", tmp])


DECIDE = (
    '. "%s"; webui_cred_decide "%s" "%s" "%s"; '
    'echo "seeded=$CRED_SEEDED"; echo "user=$APPLY_USERNAME"; echo "pass=$APPLY_PASS_HASH"'
)


def parse_decide(out):
    vals = {}
    for line in out.splitlines():
        if "=" in line:
            k, v = line.split("=", 1)
            vals[k.strip()] = v.strip()
    return vals


def test_decide():
    """C. 判定规则：记录缺失只补种；向导值与记录相同则不写；不同才写"""
    tmp = tempfile.mkdtemp(prefix="cred-decide-")
    try:
        conf = write_conf(tmp, CONF)

        # C1 记录缺失 → 只补种，不写
        out, err = run_bash(DECIDE % (LIB, conf, "qbt", "pbkdf2_replayed"), tmp)
        v = parse_decide(out)
        check("C1 记录缺失时只补种", v.get("seeded") == "1" and not v.get("pass"), out + err)

        # C2 记录已种子（=conf 现值），向导回放同一个旧值 → 不写
        out2, err2 = run_bash(DECIDE % (LIB, conf, "qbt", "pbkdf2_current"), tmp)
        v2 = parse_decide(out2)
        check("C2 向导值与记录一致时不写", v2.get("seeded") == "0"
              and not v2.get("pass") and not v2.get("user"), out2 + err2)

        # C3 用户在 WebUI 里改了密码：conf 变了、记录还是旧的 → 向导回放旧值仍不写
        write_conf(tmp, CONF.replace("pbkdf2_current", "pbkdf2_changed_in_webui"))
        out3, err3 = run_bash(DECIDE % (LIB, conf, "qbt", "pbkdf2_current"), tmp)
        v3 = parse_decide(out3)
        check("C3 WebUI 改的密码不被旧向导值覆盖",
              not v3.get("pass") and not v3.get("user"), out3 + err3)

        # C4 用户在应用设置里填了新密码 → 与记录不同 → 写入
        out4, err4 = run_bash(DECIDE % (LIB, conf, "qbt", "pbkdf2_from_settings"), tmp)
        v4 = parse_decide(out4)
        check("C4 应用设置里的新密码会被写入",
              v4.get("pass") == "pbkdf2_from_settings", out4 + err4)

        # C5 只改用户名：密码记录保持不动
        out5, err5 = run_bash(DECIDE % (LIB, conf, "newname", "pbkdf2_current"), tmp)
        v5 = parse_decide(out5)
        check("C5 只改用户名时不连带改密码",
              v5.get("user") == "newname" and not v5.get("pass"), out5 + err5)
    finally:
        subprocess.run(["rm", "-rf", tmp])


def test_commit():
    """D. 写完后更新记录：只记录应用侧写入值，不用 conf 现值回填"""
    tmp = tempfile.mkdtemp(prefix="cred-commit-")
    try:
        conf = write_conf(tmp, CONF)
        # 记录 = 老值；conf 已被 WebUI 改掉
        write_conf(tmp, CONF.replace("pbkdf2_current", "pbkdf2_webui"), "qBittorrent.conf")
        out, err = run_bash(
            '. "%s"; webui_mark_put "qbt" "pbkdf2_old"; '
            'webui_cred_commit "" "pbkdf2_new_from_settings"; '
            'webui_mark_get Username; webui_mark_get Password_PBKDF2' % LIB, tmp)
        lines = out.splitlines()[-2:]
        check("D1 写入后记录更新为写入值", lines == ["qbt", "pbkdf2_new_from_settings"], out + err)

        out2, err2 = run_bash(
            '. "%s"; webui_mark_put "qbt" "pbkdf2_old"; '
            'webui_cred_commit "newuser" ""; '
            'webui_mark_get Username; webui_mark_get Password_PBKDF2' % LIB, tmp)
        lines2 = out2.splitlines()[-2:]
        check("D2 只写用户名时哈希沿用记录旧值", lines2 == ["newuser", "pbkdf2_old"], out2 + err2)
    finally:
        subprocess.run(["rm", "-rf", tmp])


def main():
    print("WebUI 凭据记录（后写者赢）回归测试")
    print("=" * 62)
    for fn in (test_conf_get, test_mark_roundtrip, test_decide, test_commit):
        print(fn.__name__ + "  " + (fn.__doc__ or "").strip())
        fn()
    print("=" * 62)
    if FAILURES:
        print("失败 %d 项：%s" % (len(FAILURES), ", ".join(FAILURES)))
        return 1
    print("全部通过")
    return 0


if __name__ == "__main__":
    sys.exit(main())