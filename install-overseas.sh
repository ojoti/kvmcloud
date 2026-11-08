#!/usr/bin/env bash
# ============================================================================
# kvmcloud 海外一键安装入口（海外 CDN 分发站）
#
# 两步式（下载安装器 → sha256 校验 → 执行，与主安装器同一安全约束）：
#   curl -fsSL https://cdn.kvm.mianyun.cloud/install-overseas.sh -o /tmp/kc-os.sh \
#     && sudo bash /tmp/kc-os.sh all-in-one
#
# 行为:
#   1) 从 CDN 站点下载 install.sh（主安装器，与仓库 main 同源）
#   2) 对照 dist/<版本>/checksums.txt 校验安装器 sha256（安装器被计入清单）
#   3) exec 执行，默认 --mirror cdn（二进制走本站 dist/），可用 --mirror 覆盖
#
# 安全约束: 仅 https 白名单主机；校验失败即拒绝执行（fail closed）。
# ============================================================================
set -euo pipefail
umask 077

RED=$'\e[31m'; GREEN=$'\e[32m'; NC=$'\e[0m'
die()  { echo "${RED}[ERROR]${NC} $*" >&2; exit 1; }
info() { echo "${GREEN}[INFO]${NC} $*"; }

BASE="${KC_CDN_BASE:-https://cdn.kvm.mianyun.cloud}"
VERSION="${KC_VERSION:-v1.1.1}"
[[ "$VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "版本号非法: $VERSION"
[[ "$BASE" =~ ^https://([A-Za-z0-9.-]+|\[[0-9A-Fa-f:]+\])(:[0-9]{1,5})?(/[^?#]*)?$ ]] \
    || die "KC_CDN_BASE 必须是 https:// 主机地址"
BASE="${BASE%/}"

command -v curl >/dev/null || die "需要 curl（必须支持 HTTPS-only 重定向校验）"
command -v sha256sum >/dev/null || die "需要 sha256sum"

TMP="$(mktemp /tmp/kvmcloud-install.XXXXXX.sh)"
SUMS="$(mktemp /tmp/kvmcloud-sums.XXXXXX.txt)"
trap 'rm -f "$TMP" "$SUMS"' EXIT

fetch() { # $1=url $2=dest（仅 https 白名单主机，本文件固定 BASE）
    curl -fsSL --proto '=https' --proto-redir '=https' --retry 3 --connect-timeout 10 -o "$2" "$1"
}

info "下载安装器 ${BASE}/install.sh（${VERSION}）"
fetch "${BASE}/install.sh" "$TMP" || die "安装器下载失败（检查站点可用性）"
if ! fetch "${BASE}/dist/${VERSION}/checksums.txt" "$SUMS"; then
    # 版本目录清单可能缺失（CDN 同步滞后于 Gitee 发版）：站点根清单同样登记
    # 了 install.sh 的 sha256，用它仍能校验"即将执行的内容"，不降级为无校验。
    info "版本目录清单缺失，改用站点根清单校验安装器"
    fetch "${BASE}/checksums.txt" "$SUMS" || die "校验清单下载失败"
fi

expected="$(grep -E '[[:space:]]install\.sh$' "$SUMS" | awk '{print $1}' | head -1)"
[[ -n "$expected" ]] || die "checksums.txt 缺少 install.sh 条目（站点清单过期）"
actual="$(sha256sum "$TMP" | awk '{print $1}')"
[[ "$actual" == "$expected" ]] || die "安装器 sha256 校验失败（站点内容与清单不一致）"
info "安装器 sha256 校验通过"

# --mirror cdn 放在用户参数前：用户显式传 --mirror 时后者生效（覆盖）
exec bash "$TMP" --mirror cdn "$@"
