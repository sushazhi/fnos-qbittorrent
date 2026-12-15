#!/bin/bash
# cmd/webui_cred.sh - WebUI 账号密码的「上次写入记录」工具
#
# 背景：这个应用的 WebUI 账号密码有两个入口 ——
#   1) 飞牛「应用设置」里的用户名 / 密码（config_callback 写 conf）；
#   2) qBittorrent 自己的 WebUI（VueTorrent → 设置 → WebUI，qB 自己写 conf）。
# 历史行为是：只要飞牛回放的向导值非空，apply 时就无条件重写 conf，于是用户
# 在 qB 自己的 WebUI 里改完密码，下次保存应用设置又被旧值压回去（表现为
# 「VUE 里改密码无效，只有应用设置里改才有用」）。
#
# 现在的规则（后写者赢）：应用侧把「上次由自己写进 conf 的用户名 / 密码哈希」
# 记在 ${TRIM_PKGVAR}/.webui_cred_applied。
#   - 向导里的值 == 记录  → 用户没在应用设置里改过，conf 现值（可能刚在 WebUI
#     里改过）保持不动；
#   - 向导里的值 != 记录  → 写入 conf，并把记录更新为写入值。
# 记录里只放哈希，不落明文密码。

WEBUI_CRED_MARK="${TRIM_PKGVAR:-/tmp}/.webui_cred_applied"

# 从 conf 读一个 WebUI 键：优先 [WebUI] 段内的裸键（qBittorrent 5.x 的写法，
# 对应 QSettings 键 WebUI/<Key>），段内读不到再回退历史的 WebUI\Key= 写法。
# 漏认一种就会读到空值，表现为「设置页明明填了却像没生效」。
webui_conf_get() {
    [ -f "$1" ] || return 0
    awk -v k="$2" '
        {
            if ($0 ~ /^\[/) { in_webui = ($0 == "[WebUI]"); next }
            if (in_webui) {
                p = k "="
                if (index($0, p) == 1) { v = substr($0, length(p) + 1); found = 1; exit }
            }
            p2 = "WebUI\\" k "="
            if (index($0, p2) == 1) v = substr($0, length(p2) + 1)
        }
        END { if (found || v != "") print v }
    ' "$1" 2>/dev/null | tr -d '\r'
}

webui_mark_exists() {
    [ -f "$WEBUI_CRED_MARK" ]
}

# 读记录里的某一项（Username / Password_PBKDF2）
webui_mark_get() {
    [ -f "$WEBUI_CRED_MARK" ] || return 0
    awk -v k="$1" 'index($0, k "=") == 1 { print substr($0, length(k) + 2); exit }' \
        "$WEBUI_CRED_MARK" 2>/dev/null | tr -d '\r'
}

# 写记录：$1 用户名，$2 密码哈希
webui_mark_put() {
    mkdir -p "$(dirname "$WEBUI_CRED_MARK")" 2>/dev/null || true
    {
        printf 'Username=%s\n' "${1:-}"
        printf 'Password_PBKDF2=%s\n' "${2:-}"
    } > "$WEBUI_CRED_MARK" 2>/dev/null || return 0
    chmod 600 "$WEBUI_CRED_MARK" 2>/dev/null || true
}

# 用 conf 当前值补种记录：只在记录缺失时调用。
# 记录缺失（老版本升级上来）时不能凭「向导值非空」就写，否则会误解成用户
# 刚改了密码、把 conf 里现有的（可能是在 WebUI 里改的）密码覆盖掉。
webui_mark_seed_from_conf() {
    [ -f "$1" ] || return 0
    _seed_user=$(webui_conf_get "$1" Username | head -1)
    _seed_hash=$(webui_conf_get "$1" Password_PBKDF2 | head -1)
    webui_mark_put "$_seed_user" "$_seed_hash"
}

# 记录与 conf 是否一致（仅用于诊断输出）
webui_mark_matches_conf() {
    [ -f "$1" ] || return 1
    _mc_user=$(webui_conf_get "$1" Username | head -1)
    _mc_hash=$(webui_conf_get "$1" Password_PBKDF2 | head -1)
    [ "$_mc_user" = "$(webui_mark_get Username | head -1)" ] && \
    [ "$_mc_hash" = "$(webui_mark_get Password_PBKDF2 | head -1)" ]
}

# 判定这一次要不要写：$1 conf 路径，$2 向导用户名，$3 向导密码哈希。
# 结果写入全局 APPLY_USERNAME / APPLY_PASS_HASH（空 = 不写），
# CRED_SEEDED=1 表示记录原本缺失、本次只补种不改写。
webui_cred_decide() {
    APPLY_USERNAME=""
    APPLY_PASS_HASH=""
    CRED_SEEDED=0
    _dec_conf="$1"
    [ -f "$_dec_conf" ] || return 0
    if webui_mark_exists; then
        _dec_mark_user=$(webui_mark_get Username | head -1)
        _dec_mark_hash=$(webui_mark_get Password_PBKDF2 | head -1)
    else
        webui_mark_seed_from_conf "$_dec_conf"
        CRED_SEEDED=1
        return 0
    fi
    if [ -n "${2:-}" ] && [ "${2:-}" != "$_dec_mark_user" ]; then
        APPLY_USERNAME="$2"
    fi
    if [ -n "${3:-}" ] && [ "${3:-}" != "$_dec_mark_hash" ]; then
        APPLY_PASS_HASH="$3"
    fi
    return 0
}

# 写入 conf 成功后更新记录：只记录应用侧真正写进去的值（$1 用户名，$2 哈希），
# 空参数表示该项没写、沿用记录里的旧值。绝不拿 conf 现值回填，否则就把用户在
# WebUI 里改的值当成了「应用侧写入值」，下一次保存又会互相压。
webui_cred_commit() {
    if [ -z "${1:-}${2:-}" ]; then
        return 0
    fi
    _cmt_user="${1:-}"
    _cmt_hash="${2:-}"
    if [ -z "$_cmt_user" ]; then
        _cmt_user=$(webui_mark_get Username | head -1)
    fi
    if [ -z "$_cmt_hash" ]; then
        _cmt_hash=$(webui_mark_get Password_PBKDF2 | head -1)
    fi
    webui_mark_put "$_cmt_user" "$_cmt_hash"
}