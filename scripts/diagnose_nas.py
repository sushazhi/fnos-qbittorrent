#!/usr/bin/env python3
"""通过 SSH 在 NAS 上执行只读诊断命令。"""
import sys
import os
import paramiko

HOST = os.environ.get("QBT_NAS_HOST", "")
USER = os.environ.get("QBT_NAS_USER", "")
PASS = os.environ.get("QBT_NAS_PASS", "")

COMMANDS = [
    ("宿主机信息", "uname -a; id"),
    # appname 改名前后两个目录都要看：迁移完成后旧目录仍然保留（代码不删旧数据），
    # 排查「数据到底迁没迁」靠对比两边，只列一个会得出错误结论。
    # 多卷系统：应用可能装在任意 /volN 上，统一用 /vol* 通配，别写死 /vol1。
    ("应用数据目录（当前包名）", "for d in /vol*/@appdata/qBittorrent-VueTorrent; do ls -la \"$d\"; done 2>&1 | head -40"),
    ("profile（当前包名）", "for d in /vol*/@appdata/qBittorrent-VueTorrent/qBittorrent; do ls -la \"$d\"; done 2>&1 | head -40"),
    ("config（当前包名）", "for d in /vol*/@appdata/qBittorrent-VueTorrent/qBittorrent/config; do ls -la \"$d\"; done 2>&1 | head -40"),
    ("应用数据目录（旧包名 qbittorrent）", "for d in /vol*/@appdata/qbittorrent; do ls -la \"$d\"; done 2>&1 | head -40"),
    ("迁移记录", "for d in /vol*/@appdata/qBittorrent-VueTorrent; do "
                 "tail -20 \"$d/.migrate.log\" 2>/dev/null; "
                 "cat \"$d/.migrated_from_qbittorrent\" 2>/dev/null; done"),
    ("共享备份目录", "for d in /vol*/@appshare/qbittorrent; do ls -la \"$d\"; done 2>&1 | head -40"),
    ("备份目录内容", "for d in /vol*/@appshare/qbittorrent/.data_backup; do ls -laR \"$d\"; done 2>&1 | head -40"),
    ("临时目录锁", "ls -la /tmp/*qbittorrent* /var/tmp/*qbittorrent* 2>/dev/null"),
    ("已安装版本", "cat /var/apps/qBittorrent-VueTorrent/manifest 2>/dev/null | head -5; "
                   "ls -d /vol*/@appcenter/qBittorrent-VueTorrent* /vol*/@appcenter/qbittorrent* 2>/dev/null"),
    ("App Center 应用目录", "for d in /vol*/@appcenter; do ls -la \"$d\" 2>/dev/null | grep -i qbit; done"),
    ("安装日志", "ls -lt /tmp/*.log /var/log/*qbittorrent* 2>/dev/null | head -10"),
    ("用户与组", "getent passwd qbittorrent; getent group qbittorrent"),
    ("磁盘空间", "df -h /vol* 2>/dev/null"),
]


def main():
    client = paramiko.SSHClient()
    client.set_missing_host_key_policy(paramiko.AutoAddPolicy())
    try:
        client.connect(HOST, username=USER, password=PASS, timeout=15,
                       allow_agent=False, look_for_keys=False)
    except Exception as e:
        print(f"连接失败: {type(e).__name__}: {e}")
        return 1

    print(f"已连接 {HOST}\n")
    for title, cmd in COMMANDS:
        print("=" * 70)
        print(f"# {title}")
        print(f"$ {cmd}")
        print("-" * 70)
        try:
            stdin, stdout, stderr = client.exec_command(cmd, timeout=30)
            out = stdout.read().decode("utf-8", "replace").strip()
            err = stderr.read().decode("utf-8", "replace").strip()
            if out:
                print(out)
            if err:
                print(f"[stderr] {err}")
            if not out and not err:
                print("(无输出)")
        except Exception as e:
            print(f"[执行异常] {e}")
        print()

    client.close()
    return 0


if __name__ == "__main__":
    sys.exit(main())
