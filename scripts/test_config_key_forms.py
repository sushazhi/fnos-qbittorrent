#!/usr/bin/env python3
"""
本地回归测试：qBittorrent.conf 的键名写法兼容性。

背景：qBittorrent 5.x 保存配置时把 WebUI 相关键写在 [WebUI] 段内且不带前缀
（`Port=9090`、`APIKey=xxx`、`AlternativeUIEnabled=true`…），而项目里多处代码
历史上只认 `WebUI\\Port=` 这类带前缀的写法。读不到键的后果都不报错，只是
静默失效：端口发现失效、MCP 鉴权恒 401、UI 切换后缓存不刷新、覆盖安装
把用户端口改回 8080、甚至把死键写进 [WebUI] 段。

本测试覆盖：
  A. cmd/install_callback 的配置合并 awk（端口保留、键写进正确的段）

  D. cmd/config_callback 的设置保存（设置页切换界面类型必须改到 [WebUI] 段）
  E. cmd/config_init 的设置页回显
  F. cmd/main、cmd/install_callback、cmd/upgrade_callback 的默认配置模板
  G. cmd/upgrade_callback 升级时的配置强制改写
  H. Go 网关注入的旧内核兼容提示文案（指向 5.x 写法）

运行：python3 scripts/test_config_key_forms.py
"""

import json
import os
import re
import subprocess
import sys
import tempfile

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
FAILURES = []

CANONICAL = """[BitTorrent]
Session\\DefaultSavePath=/downloads/

[Preferences]
General\\Locale=zh_CN

[WebUI]
Address=0.0.0.0
Port=9090
AlternativeUIEnabled=true
RootFolder=/ui/vuetorrent
APIKey=qbt_canonical_key
"""

LEGACY = """[BitTorrent]
Session\\DefaultSavePath=/downloads/

[Preferences]
General\\Locale=zh_CN
WebUI\\Address=0.0.0.0
WebUI\\Port=9090
WebUI\\AlternativeUIEnabled=true
WebUI\\RootFolder=/ui/vuetorrent
WebUI\\APIKey=qbt_legacy_key
"""


def check(name, ok, detail=""):
    print(("  [PASS] " if ok else "  [FAIL] ") + name + (("  " + str(detail)) if detail and not ok else ""))
    if not ok:
        FAILURES.append(name)



# ---------------------------------------------------------------------------
# A. install_callback 的配置合并 awk
# ---------------------------------------------------------------------------
def extract_merge_awk():
    src = open(os.path.join(REPO, "cmd", "install_callback"), encoding="utf-8").read()
    start = src.index("awk -v alt_ui=")
    body_start = src.index("'", start) + 1
    body_end = src.index("' \"$CONFIG_FILE\"", body_start)
    return src[body_start:body_end]


def run_merge(awk_body, config_text, alt_ui="true", cur_port=8080,
              save_path="/downloads", new_pass="", root="/ui/vuetorrent"):
    tmp = tempfile.mkdtemp(prefix="qbt-merge-")
    try:
        conf = os.path.join(tmp, "qBittorrent.conf")
        script = os.path.join(tmp, "merge.awk")
        with open(conf, "w", encoding="utf-8") as f:
            f.write(config_text)
        with open(script, "w", encoding="utf-8") as f:
            f.write(awk_body)
        r = subprocess.run(
            ["awk", "-v", "alt_ui=" + alt_ui, "-v", "save_path=" + save_path,
             "-v", "new_pass=" + new_pass, "-v", "root=" + root,
             "-v", "cur_port=" + str(cur_port), "-f", script, conf],
            capture_output=True, text=True)
        return r.stdout, r.stderr
    finally:
        subprocess.run(["rm", "-rf", tmp])


def section_body(text, section):
    m = re.search(r'^\[%s\][ \t]*\n(.*?)(?=^\[|\Z)' % re.escape(section), text,
                  re.MULTILINE | re.DOTALL)
    return m.group(1) if m else ""


def test_install_merge():
    awk = extract_merge_awk()

    # 1) qbt 原生配置 + 用户在 WebUI 里把端口改成 9090 + 本次选择原生 UI
    out, err = run_merge(awk, CANONICAL, alt_ui="false", cur_port=9090)
    webui = section_body(out, "WebUI")
    check("A1 用户端口未被改回 8080", "Port=8080" not in out, out)
    check("A1 端口保持在 [WebUI] 段内", re.search(r'^Port=9090$', webui, re.M) is not None, webui)
    check("A1 UI 开关生效（改为 native）", re.search(r'^AlternativeUIEnabled=false$', webui, re.M) is not None, webui)
    check("A1 未产生 WebUI\\ 死键", "WebUI\\" not in out, out)
    check("A1 保存路径已更新", "Session\\DefaultSavePath=/downloads" in out, out)

    # 2) 历史配置（[Preferences] 里的 WebUI\xxx）应原样保留并可被改写
    out2, _ = run_merge(awk, LEGACY, alt_ui="false", cur_port=9090)
    check("A2 历史写法端口保留", "WebUI\\Port=9090" in out2, out2)
    check("A2 历史写法 UI 开关生效", "WebUI\\AlternativeUIEnabled=false" in out2, out2)

    # 3) 配置里完全没有 WebUI 相关键：补键必须落在 [WebUI] 段内而不是文件末尾
    bare = "[BitTorrent]\nSession\\DefaultSavePath=/old/\n\n[RSS]\nAutoDownloader\\DownloadRepacks=true\n"
    out3, _ = run_merge(awk, bare, alt_ui="true", cur_port=7777)
    webui3 = section_body(out3, "WebUI")
    check("A3 缺键时补出 [WebUI] 段", webui3.strip() != "", out3)
    check("A3 补的端口在 [WebUI] 段内", re.search(r'^Port=7777$', webui3, re.M) is not None, webui3)
    check("A3 未追加 WebUI\\ 死键", "WebUI\\Port=" not in out3, out3)

    # 4) 老端口键重复出现时不应产生两条端口
    dup = CANONICAL + "WebUI\\Port=8080\n"
    out4, _ = run_merge(awk, dup, alt_ui="true", cur_port=9090)
    check("A4 段内死键被清除", "WebUI\\Port=" not in out4, out4)
    check("A4 端口只保留一条", len(re.findall(r'^Port=\d+$', out4, re.M)) == 1, out4)



def extract_config_callback_awk():
    src = open(os.path.join(REPO, "cmd", "config_callback"), encoding="utf-8").read()
    start = src.index("awk -v alt_ui=")
    body_start = src.index("'", start) + 1
    body_end = src.index("' \"$CONFIG_FILE\" \"$CONFIG_FILE\"", body_start)
    return src[body_start:body_end]


def run_config_callback_merge(awk_body, config_text, alt_ui="true",
                              ui_changed="1", addr="0.0.0.0", lha="true",
                              wizard_user="", wizard_pass="",
                              root="/ui/vuetorrent"):
    """按 cmd/config_callback 的调用方式跑合并 awk（同一个文件传两次）。"""
    tmp = tempfile.mkdtemp(prefix="qbt-cfg-")
    try:
        conf = os.path.join(tmp, "qBittorrent.conf")
        script = os.path.join(tmp, "merge.awk")
        with open(conf, "w", encoding="utf-8") as f:
            f.write(config_text)
        with open(script, "w", encoding="utf-8") as f:
            f.write(awk_body)
        r = subprocess.run(
            ["awk", "-v", "alt_ui=" + alt_ui, "-v", "ui_changed=" + ui_changed,
             "-v", "addr=" + addr,
             "-v", "lha=" + lha, "-v", "wizard_user=" + wizard_user,
             "-v", "wizard_pass=" + wizard_pass, "-v", "root=" + root,
             "-f", script, conf, conf],
            capture_output=True, text=True)
        return r.stdout, r.stderr
    finally:
        subprocess.run(["rm", "-rf", tmp])


# qBittorrent 5.x 的配置形态：WebUI 键在 [WebUI] 段内、不带前缀
WEBUI_ONLY = """[BitTorrent]
Session\\DefaultSavePath=/downloads/

[Preferences]
General\\Locale=zh_CN

[WebUI]
Address=0.0.0.0
Port=9090
LocalHostAuth=false
AlternativeUIEnabled=true
RootFolder=/user/own/vuetorrent
APIKey=qbt_canonical_key
"""


def test_config_callback_merge():
    """D. 设置页保存：界面类型切换必须真的改到 qBittorrent 读取的键"""
    awk = extract_config_callback_awk()

    # D1 5.x 配置（[WebUI] 段）：切到原生界面
    out, err = run_config_callback_merge(awk, WEBUI_ONLY, alt_ui="false")
    webui = section_body(out, "WebUI")
    check("D1 [WebUI] 段内 UI 开关改为 native",
          re.search(r'^AlternativeUIEnabled=false$', webui, re.M) is not None, out)
    check("D1 用户端口 / API Key 未被改动",
          "Port=9090" in webui and "APIKey=qbt_canonical_key" in webui, webui)
    check("D1 关闭备用 UI 时保留用户 RootFolder",
          "RootFolder=/user/own/vuetorrent" in webui, webui)
    check("D1 不往 [Preferences] 补 WebUI\\ 死键", "WebUI\\" not in out, out)
    check("D1 其它用户设置保留", "General\\Locale=zh_CN" in out, out)

    # D2 5.x 配置：切回 VueTorrent，RootFolder 指回应用内置目录且不重复
    out2, _ = run_config_callback_merge(awk, WEBUI_ONLY, alt_ui="true")
    webui2 = section_body(out2, "WebUI")
    check("D2 [WebUI] 段内 UI 开关改为备用 UI",
          re.search(r'^AlternativeUIEnabled=true$', webui2, re.M) is not None, webui2)
    check("D2 RootFolder 指回内置 VueTorrent", "RootFolder=/ui/vuetorrent" in webui2, webui2)
    check("D2 RootFolder 只保留一条", len(re.findall(r'^RootFolder=', webui2, re.M)) == 1, webui2)

    # D3 历史写法（[Preferences] 里的 WebUI\xxx）继续原地改，不凭空造 [WebUI] 段
    out3, _ = run_config_callback_merge(awk, LEGACY, alt_ui="false")
    check("D3 历史写法 UI 开关生效", "WebUI\\AlternativeUIEnabled=false" in out3, out3)
    check("D3 未凭空造出 [WebUI] 段", "[WebUI]" not in out3, out3)
    check("D3 历史写法端口保留", "WebUI\\Port=9090" in out3, out3)

    # D4 历史配置缺键：补在 [Preferences] 段内，不能追加到后面的 [RSS] 段
    partial = "[Preferences]\nWebUI\\Port=9090\n\n[RSS]\nAutoDownloader\\DownloadRepacks=true\n"
    out4, _ = run_config_callback_merge(awk, partial, alt_ui="false")
    pref = section_body(out4, "Preferences")
    check("D4 缺键补进 [Preferences]",
          "WebUI\\AlternativeUIEnabled=false" in pref and "WebUI\\Address=0.0.0.0" in pref, out4)
    check("D4 未把键追加进 [RSS] 段", "WebUI\\" not in section_body(out4, "RSS"), out4)

    # D5 两个段都没有：补一个 [WebUI] 段，键落在段内而不是文件末尾
    bare = "[BitTorrent]\nSession\\DefaultSavePath=/downloads/\n"
    out5, _ = run_config_callback_merge(awk, bare, alt_ui="true")
    check("D5 缺段时补出 [WebUI] 段",
          "AlternativeUIEnabled=true" in section_body(out5, "WebUI"), out5)
    check("D5 补的键不在 [BitTorrent] 段内",
          "AlternativeUIEnabled" not in section_body(out5, "BitTorrent"), out5)

    # D6 旧版本写进 [WebUI] 段的 WebUI\ 死键应被清掉
    dead = WEBUI_ONLY.replace("Port=9090\n", "Port=9090\nWebUI\\Port=8080\n")
    out6, _ = run_config_callback_merge(awk, dead, alt_ui="true")
    check("D6 段内 WebUI\\ 死键被清除", "WebUI\\Port=" not in out6, out6)
    check("D6 死键清除后端口仍在", re.search(r'^Port=9090$', section_body(out6, "WebUI"), re.M) is not None, out6)

    # D7 设置页填了 WebUI 凭证才覆盖，留空则保持原值
    out7, _ = run_config_callback_merge(awk, WEBUI_ONLY, alt_ui="true", wizard_pass="pbkdf2_test")
    check("D7 填了新密码则覆盖 [WebUI] 段", "Password_PBKDF2=pbkdf2_test" in section_body(out7, "WebUI"), out7)
    out8, _ = run_config_callback_merge(awk, WEBUI_ONLY, alt_ui="true")
    check("D8 密码留空时不动原配置", "Password_PBKDF2" not in out8, out8)

    # D9 用户没改界面类型（ui_changed=0）：保存密码 / 其他设置不能把
    #    AlternativeUIEnabled 与 RootFolder 强制改回默认 VueTorrent。
    native_conf = WEBUI_ONLY.replace("AlternativeUIEnabled=true", "AlternativeUIEnabled=false")
    out9, _ = run_config_callback_merge(awk, native_conf, alt_ui="false",
                                        ui_changed="0", wizard_pass="pbkdf2_new")
    webui9 = section_body(out9, "WebUI")
    check("D9 未改界面类型时保留 native 现值",
          re.search(r'^AlternativeUIEnabled=false$', webui9, re.M) is not None, webui9)
    check("D9 未改界面类型时保留用户 RootFolder",
          "RootFolder=/user/own/vuetorrent" in webui9, webui9)
    check("D9 密码仍按新值写入", "Password_PBKDF2=pbkdf2_new" in webui9, webui9)

    # D10 历史写法同样保留现值
    legacy_native = LEGACY.replace("AlternativeUIEnabled=true", "AlternativeUIEnabled=false")
    out10, _ = run_config_callback_merge(awk, legacy_native, alt_ui="false",
                                         ui_changed="0", wizard_pass="pbkdf2_new")
    check("D10 历史写法未改界面类型时保留 native",
          "WebUI\\AlternativeUIEnabled=false" in out10, out10)
    check("D10 历史写法密码仍更新", "WebUI\\Password_PBKDF2=pbkdf2_new" in out10, out10)


def run_config_callback(config_text, extra_env=None):
    """真实执行 cmd/config_callback（配置文件存在、应用处于停止状态，不碰进程）。"""
    tmp = tempfile.mkdtemp(prefix="qbt-cb-")
    try:
        confdir = os.path.join(tmp, "qBittorrent", "config")
        os.makedirs(confdir, exist_ok=True)
        conf = os.path.join(confdir, "qBittorrent.conf")
        with open(conf, "w", encoding="utf-8") as f:
            f.write(config_text)
        pkvtmp = os.path.join(tmp, "tmp")
        os.makedirs(pkvtmp, exist_ok=True)
        # Git Bash on Windows 没有 util-linux 的 flock；测试环境给一个空实现，
        # 让 config_callback 能真正执行到配置合并（fnOS 真机自带 flock）。
        fakebin = os.path.join(tmp, "bin")
        os.makedirs(fakebin, exist_ok=True)
        flock = os.path.join(fakebin, "flock")
        with open(flock, "w", encoding="utf-8") as f:
            f.write("#!/bin/sh\nexit 0\n")
        os.chmod(flock, 0o755)
        env = dict(os.environ)
        env["PATH"] = fakebin + os.pathsep + env.get("PATH", "")
        env.update({
            "TRIM_PKGVAR": tmp,
            "TRIM_PKGTMP": pkvtmp,
            "TRIM_APPDEST": "/tmp/fake-qbt-target",
        })
        for k in ("wizard_ui_type", "wizard_username", "wizard_password"):
            env.pop(k, None)
        if extra_env:
            env.update(extra_env)
        r = subprocess.run(["bash", os.path.join(REPO, "cmd", "config_callback")],
                           capture_output=True, text=True, env=env)
        with open(conf, encoding="utf-8") as f:
            out = f.read()
        return out, r.stdout + r.stderr
    finally:
        subprocess.run(["rm", "-rf", tmp])


def test_config_callback_preserves_ui():
    """D11. 真实 config_callback：不传/回传相同 wizard_ui_type 时不覆盖当前界面类型"""
    native_conf = WEBUI_ONLY.replace("AlternativeUIEnabled=true", "AlternativeUIEnabled=false")
    # 典型场景：用户在飞牛设置里只改密码，向导没有带界面类型字段。
    out, log = run_config_callback(native_conf)
    webui = section_body(out, "WebUI")
    check("D11 缺 wizard_ui_type 时保留 native",
          re.search(r'^AlternativeUIEnabled=false$', webui, re.M) is not None, out + log)
    check("D11 缺 wizard_ui_type 时保留 RootFolder",
          "RootFolder=/user/own/vuetorrent" in webui, out + log)

    # 回传与当前相同的 native：也不应改动。
    out2, log2 = run_config_callback(native_conf, {"wizard_ui_type": "native"})
    check("D11 wizard_ui_type 与现值相同仍保留 native",
          "AlternativeUIEnabled=false" in section_body(out2, "WebUI"), out2 + log2)

    # 用户明确切回 vuetorrent 时才应改写。
    out3, log3 = run_config_callback(native_conf, {"wizard_ui_type": "vuetorrent"})
    webui3 = section_body(out3, "WebUI")
    check("D11 明确切换时才改为 vuetorrent",
          re.search(r'^AlternativeUIEnabled=true$', webui3, re.M) is not None, out3 + log3)


def run_config_init(config_text):
    """跑真实的 cmd/config_init，读设置页拿到的初始值。"""
    tmp = tempfile.mkdtemp(prefix="qbt-init-")
    try:
        confdir = os.path.join(tmp, "qBittorrent", "config")
        os.makedirs(confdir, exist_ok=True)
        with open(os.path.join(confdir, "qBittorrent.conf"), "w", encoding="utf-8") as f:
            f.write(config_text)
        env = dict(os.environ)
        env["TRIM_PKGVAR"] = tmp
        r = subprocess.run(["bash", os.path.join(REPO, "cmd", "config_init")],
                           capture_output=True, text=True, env=env)
        return r.stdout, r.stderr
    finally:
        subprocess.run(["rm", "-rf", tmp])


def wizard_value(out, field):
    for line in out.splitlines():
        if line.startswith(field + "="):
            return line.split("=", 1)[1].strip()
    return None


def test_config_init_read():
    """E. 设置页回显：5.x 配置下必须能读出当前界面类型"""
    # E1 5.x 配置、当前是备用 UI
    out, err = run_config_init(WEBUI_ONLY)
    check("E1 5.x 配置读出 vuetorrent", wizard_value(out, "wizard_ui_type") == "vuetorrent", out + err)

    # E2 5.x 配置、当前是原生 UI
    out2, _ = run_config_init(WEBUI_ONLY.replace("AlternativeUIEnabled=true", "AlternativeUIEnabled=false"))
    check("E2 5.x 配置读出 native", wizard_value(out2, "wizard_ui_type") == "native", out2)

    # E3 历史写法仍然能读
    out3, _ = run_config_init(LEGACY.replace("AlternativeUIEnabled=true", "AlternativeUIEnabled=false"))
    check("E3 历史写法读出 native", wizard_value(out3, "wizard_ui_type") == "native", out3)

    # E4 没有配置文件时回落默认值
    tmp = tempfile.mkdtemp(prefix="qbt-init-none-")
    try:
        env = dict(os.environ)
        env["TRIM_PKGVAR"] = tmp
        r = subprocess.run(["bash", os.path.join(REPO, "cmd", "config_init")],
                           capture_output=True, text=True, env=env)
        check("E4 无配置时默认 vuetorrent", wizard_value(r.stdout, "wizard_ui_type") == "vuetorrent", r.stdout)
    finally:
        subprocess.run(["rm", "-rf", tmp])

    # E5 5.x 配置里的凭证能被识别（决定设置页是否提示"保持不变"）
    out5, _ = run_config_init(
        WEBUI_ONLY.replace("APIKey=qbt_canonical_key",
                           "Username=admin\nPassword_PBKDF2=pbkdf2_hash\nAPIKey=qbt_canonical_key"))
    check("E5 5.x 配置识别出已有凭证", wizard_value(out5, "wizard_has_credentials") == "true", out5)


def extract_config_templates(path):
    """取出脚本里 `cat > "$CONFIG_FILE" << 定界符` 默认配置模板的正文。"""
    src = open(path, encoding="utf-8").read()
    return [m.group(2) for m in re.finditer(r'cat > "\$CONFIG_FILE" << (\w+)\n(.*?)\n\1\n', src, re.DOTALL)]


def render_template(body):
    """把 heredoc 里的 shell 变量换成测试值，得到可直接解析的配置内容。"""
    subs = {
        "${SAVE_PATH}": "/vol1/@appshare/qbittorrent/downloads/",
        "${WEBUI_PORT}": "8080",
        "${BOOT_PASS_HASH}": "pbkdf2_boot",
        "${OLD_USER}": "admin",
        "${OLD_PASS}": "pbkdf2_old",
        "${UPGRADE_PASS_HASH}": "pbkdf2_upgrade",
        "${TRIM_APPDEST}": "/var/apps/qbittorrent/target",
    }
    for k, v in subs.items():
        body = body.replace(k, v)
    return body


def conf_section_body(text, name):
    m = re.search(r'^\[%s\][ \t]*\n(.*?)(?=^\[|\Z)' % re.escape(name), text,
                  re.MULTILINE | re.DOTALL)
    return m.group(1) if m else ""


def conf_ui(text):
    """按 qBittorrent 5.x 规则解析 (AlternativeUIEnabled, RootFolder)。

    段内裸键优先，旧式 WebUI\\xxx 只在段内缺键时回退（与 Go 网关
    gateway/config.go 的 parseConfigUI 同语义）。
    """
    body = conf_section_body(text, "WebUI")
    alt = root = None
    m = re.search(r'^[ \t]*AlternativeUIEnabled=(\w+)', body, re.M)
    if m:
        alt = m.group(1)
    m = re.search(r'^[ \t]*RootFolder=(.*)$', body, re.M)
    if m:
        root = m.group(1).strip()
    if alt is None:
        m = re.search(r'^[ \t]*WebUI\\AlternativeUIEnabled=(\w+)', text, re.M)
        alt = m.group(1) if m else ""
    if root is None:
        m = re.search(r'^[ \t]*WebUI\\RootFolder=(.*)$', text, re.M)
        root = m.group(1).strip() if m else ""
    return alt, root


def conf_port(text):
    """按 qBittorrent 5.x 规则解析 WebUI 端口：段内裸键优先，旧式 WebUI\\Port= 回退。"""
    body = conf_section_body(text, "WebUI")
    m = re.search(r'^[ \t]*Port=(\d+)', body, re.M)
    if m and 1 < int(m.group(1)) < 65536:
        return int(m.group(1))
    m = re.search(r'^[ \t]*WebUI\\Port=(\d+)', text, re.M)
    if m and 1 < int(m.group(1)) < 65536:
        return int(m.group(1))
    return None


def test_default_config_templates():
    """F. 新建默认配置必须是 qBittorrent 5.x 写法（[WebUI] 段 + 裸键）"""
    sources = [
        ("cmd/main", os.path.join(REPO, "cmd", "main")),
        ("cmd/install_callback", os.path.join(REPO, "cmd", "install_callback")),
        ("cmd/upgrade_callback", os.path.join(REPO, "cmd", "upgrade_callback")),
    ]
    total = 0
    for name, path in sources:
        bodies = extract_config_templates(path)
        check("F %s 有默认配置模板" % name, len(bodies) >= 1, len(bodies))
        for i, body in enumerate(bodies):
            total += 1
            tag = "%s#%d" % (name, i + 1)
            text = render_template(body)
            dead = [ln for ln in text.splitlines() if ln.startswith("WebUI\\")]
            check("F %s 无 WebUI\\ 老式键" % tag, not dead, dead)
            check("F %s 有 [WebUI] 段" % tag, "[WebUI]" in text, text)
            alt, root = conf_ui(text)
            check("F %s 网关能读到 UI 开关" % tag, alt in ("true", "false"), (alt, root, text))
            check("F %s 网关能读到端口" % tag, conf_port(text) == 8080,
                  conf_port(text))
            check("F %s 带 WebUI 凭证" % tag, "Password_PBKDF2=" in text, text)
            if alt == "true":
                check("F %s 启用备用 UI 时 RootFolder 指向内置目录" % tag,
                      root == "/var/apps/qbittorrent/target/ui/vuetorrent", (root, text))
    check("F 三个脚本共 5 处默认配置模板", total == 5, total)

    # 安装回调的两套模板必须一个开备用 UI、一个关，且关的时候不写 RootFolder
    install_bodies = extract_config_templates(os.path.join(REPO, "cmd", "install_callback"))
    alts = [conf_ui(render_template(b))[0] for b in install_bodies]
    check("F install_callback 两套模板分别是 true/false", sorted(alts) == ["false", "true"], alts)
    native_text = render_template(install_bodies[alts.index("false")])
    check("F native 模板不写 RootFolder", "RootFolder=" not in native_text, native_text)


def extract_upgrade_awk():
    src = open(os.path.join(REPO, "cmd", "upgrade_callback"), encoding="utf-8").read()
    start = src.index("awk -v root=")
    body_start = src.index("'", start) + 1
    body_end = src.index("' \"$CONFIG_FILE\"", body_start)
    return src[body_start:body_end]


def run_upgrade_awk(awk_body, config_text, root="/var/apps/qbittorrent/target/ui/vuetorrent"):
    tmp = tempfile.mkdtemp(prefix="qbt-upg-")
    try:
        conf = os.path.join(tmp, "qBittorrent.conf")
        script = os.path.join(tmp, "upgrade.awk")
        with open(conf, "w", encoding="utf-8") as f:
            f.write(config_text)
        with open(script, "w", encoding="utf-8") as f:
            f.write(awk_body)
        r = subprocess.run(["awk", "-v", "root=" + root, "-f", script, conf],
                           capture_output=True, text=True)
        return r.stdout, r.stderr
    finally:
        subprocess.run(["rm", "-rf", tmp])


def test_upgrade_rewrite():
    """G. 升级时的 RootFolder/Address/LocalHostAuth 强制改写对 5.x 配置也要生效"""
    awk = extract_upgrade_awk()

    stale = WEBUI_ONLY.replace("Address=0.0.0.0", "Address=127.0.0.1")
    out, _ = run_upgrade_awk(awk, stale)
    webui = section_body(out, "WebUI")
    check("G1 5.x 配置 RootFolder 被指向应用内置目录",
          re.search(r'^RootFolder=/var/apps/qbittorrent/target/ui/vuetorrent$', webui, re.M) is not None, webui)
    check("G1 5.x 配置 Address 被强制为 0.0.0.0",
          re.search(r'^Address=0\.0\.0\.0$', webui, re.M) is not None, webui)
    check("G1 5.x 配置 LocalHostAuth 被强制为 true（不跳过本机认证）",
          re.search(r'^LocalHostAuth=true$', webui, re.M) is not None, webui)
    check("G1 未产生 WebUI\\ 死键", "WebUI\\" not in out, out)

    legacy_stale = LEGACY.replace("WebUI\\Address=0.0.0.0", "WebUI\\Address=127.0.0.1")
    out2, _ = run_upgrade_awk(awk, legacy_stale)
    check("G2 历史写法 RootFolder 仍被改成内置目录",
          "WebUI\\RootFolder=/var/apps/qbittorrent/target/ui/vuetorrent" in out2, out2)
    check("G2 历史写法 Address 被强制为 0.0.0.0", "WebUI\\Address=0.0.0.0" in out2, out2)
    check("G2 历史写法不新增 [WebUI] 段", "[WebUI]" not in out2, out2)


def test_compat_hint_go_asset():
    """H. 旧内核兼容提示：Go 网关注入资产文案必须指向 5.x 写法"""

    def inner_html(text):
        m = re.search(r'p\.innerHTML="(.*?)";', text, re.S)
        return json.loads('"%s"' % m.group(1)) if m else None

    go_asset = os.path.join(REPO, "gateway", "assets", "compat.js")
    if not os.path.exists(go_asset):
        check("H1 存在 gateway/assets/compat.js", False, go_asset)
        return
    with open(go_asset, encoding="utf-8") as f:
        go_text = inner_html(f.read())
    check("H1 Go 网关提示文案可解析", go_text is not None, "")
    check("H2 提示指向设置页与 5.x 写法",
          go_text is not None and "[WebUI]" in go_text and "WebUI\\AlternativeUIEnabled" in go_text,
          go_text)


def main():
    print("qBittorrent.conf 键名写法兼容性回归测试")
    print("=" * 62)
    for fn in (test_install_merge,
               test_config_callback_merge, test_config_callback_preserves_ui,
               test_config_init_read,
               test_default_config_templates, test_upgrade_rewrite,
               test_compat_hint_go_asset):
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
