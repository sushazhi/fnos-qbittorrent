#!/bin/bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
export TRIM_PKGVAR="$TMP/pkgvar"
mkdir -p "$TRIM_PKGVAR"
. "$ROOT/cmd/upgrade_lock.sh"

QBT_LOCK_OWNER_TAG="lock-test"
qbt_lock "test.lock" 1
LOCK_FILE="$QBT_LOCK_FILE"
[ -f "$LOCK_FILE" ] || { echo "lock file missing"; exit 1; }
INODE_BEFORE="$(stat -c %i "$LOCK_FILE")"
qbt_unlock
[ -f "$LOCK_FILE" ] || { echo "unlock removed lock inode"; exit 1; }
INODE_AFTER="$(stat -c %i "$LOCK_FILE")"
[ "$INODE_BEFORE" = "$INODE_AFTER" ] || { echo "lock inode changed after unlock"; exit 1; }

# 另一个进程持锁时，当前进程必须无法获取同一个 inode 的锁。
(
  . "$ROOT/cmd/upgrade_lock.sh"
  QBT_LOCK_OWNER_TAG="lock-holder"
  qbt_lock "test.lock" 1
  sleep 2
) &
HOLDER_PID=$!
sleep 0.2
if qbt_lock "test.lock" 1; then
  qbt_unlock
  kill "$HOLDER_PID" 2>/dev/null || true
  wait "$HOLDER_PID" 2>/dev/null || true
  echo "concurrent lock acquisition unexpectedly succeeded"
  exit 1
fi
wait "$HOLDER_PID"

# 持锁释放后可再次获取，且仍使用同一个文件 inode。
qbt_lock "test.lock" 1
INODE_FINAL="$(stat -c %i "$LOCK_FILE")"
[ "$INODE_BEFORE" = "$INODE_FINAL" ] || { echo "lock inode changed across acquisitions"; exit 1; }
qbt_unlock
echo "upgrade lock regression tests passed"
