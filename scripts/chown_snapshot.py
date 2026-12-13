#!/usr/bin/env python3
"""递归快照 fnOS 应用数据目录的属主，用于 chown 前的备份与 chown 后的核对。

只读：只调用 `file ls` / `file acl get`，不做任何写入。

用法:
  python chown_snapshot.py snapshot <remote_path> <outfile>
  python chown_snapshot.py orphans  <remote_path> [target_uid]
"""
import json
import os
import subprocess
import sys

CLI = os.path.expandvars(
    r"%LOCALAPPDATA%\Cache\fnos-cli\0.5.1\windows-x64\fnos-cli.exe"
)
CONN = ["--host", "192.168.0.2", "--port", "5666",
        "--scheme", "http", "--allow-insecure-http"]


def run(*args):
    """调用 CLI 并解析 JSON 输出。失败时抛异常。"""
    proc = subprocess.run([CLI, *CONN, *args], capture_output=True)
    out = proc.stdout.decode("utf-8", "replace")
    err = proc.stderr.decode("utf-8", "replace")
    if proc.returncode != 0:
        raise RuntimeError(f"{' '.join(args)} -> {err.strip()[:300]}")
    try:
        return json.loads(out)
    except json.JSONDecodeError:
        raise RuntimeError(f"non-JSON output: {out[:300]}")


def walk(remote, depth=0, acc=None):
    """深度优先遍历远端目录，产出 (路径, uid, 是否目录)。"""
    if acc is None:
        acc = []
    for entry in run("file", "ls", remote):
        name = entry.get("name", "")
        path = f"{remote}/{name}"
        is_dir = bool(entry.get("dir"))
        uid = entry.get("uid")
        acc.append((path, uid, is_dir))
        if is_dir and depth < 40:
            walk(path, depth + 1, acc)
    return acc


def main():
    if len(sys.argv) < 3:
        print(__doc__)
        return 2
    mode, remote = sys.argv[1], sys.argv[2]
    entries = walk(remote)

    if mode == "snapshot":
        out = sys.argv[3]
        with open(out, "w", encoding="utf-8") as fh:
            fh.write("# columns: uid<TAB>type<TAB>path\n")
            for path, uid, is_dir in sorted(entries):
                fh.write(f"{uid}\t{'d' if is_dir else 'f'}\t{path}\n")
        # 汇总：多少文件/目录，各 uid 的分布
        summary = {}
        for _p, uid, _d in entries:
            summary[uid] = summary.get(uid, 0) + 1
        print(json.dumps({
            "total": len(entries),
            "files": sum(1 for e in entries if not e[2]),
            "dirs": sum(1 for e in entries if e[2]),
            "uid_histogram": summary,
            "outfile": out,
        }, indent=2))
        return 0

    if mode == "orphans":
        target = int(sys.argv[3]) if len(sys.argv) > 3 else None
        bad = [e for e in entries if target is not None and e[1] != target]
        print(json.dumps({
            "total": len(entries),
            "target_uid": target,
            "non_target": len(bad),
            "sample": bad[:50],
        }, indent=2))
        return 0

    print(f"unknown mode: {mode}")
    return 2


if __name__ == "__main__":
    sys.exit(main())
