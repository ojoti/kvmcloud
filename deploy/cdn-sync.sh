#!/usr/bin/env bash
# kvmcloud CDN 自动更新 + 自检（由 kvmcloud-cdn-sync.timer 每小时驱动）
# 行为:
#   1) 查询 gitee latest release；若出现比本站更新的 tag → 拉取新发行包/安装器并重算清单
#   2) 每次运行都同步 main 分支的 install.sh / install-overseas.sh / frontend-install.sh（安装器修复即时生效）
#   3) 前端发行件 web-dist.tar.gz：版本目录缺失时从 gitee 发行页补拉（前端发版与新架构同 tag 发布）
#   4) 自检: 磁盘水位 / nginx active / 本地回环下载各文件 / 输出状态摘要
set -uo pipefail

DOMAIN="${KC_CDN_DOMAIN:-cdn.kvm.mianyun.cloud}"
GITEE_OWNER="${KC_GITEE_OWNER:-yuntianojo}"
GITEE_REPO="${KC_GITEE_REPO:-kvmcloud}"
API="https://gitee.com/api/v5/repos/${GITEE_OWNER}/${GITEE_REPO}"
RAW="https://gitee.com/${GITEE_OWNER}/${GITEE_REPO}/raw/main"
ROOT=/var/www/kvmcloud-cdn
LOG=/var/log/kvmcloud-cdn-sync.log

log() { echo "[$(date '+%F %T')] $*" >> "$LOG"; }
cur() { cat /tmp/kvmcloud-cdn-version 2>/dev/null || echo v0.0.0; }

exec >> "$LOG" 2>&1
log "=== sync start ==="

# ---- 磁盘水位自检 ----
avail=$(df --output=avail -BG / | tail -1 | tr -dc '0-9')
if [[ "${avail:-0}" -lt 5 ]]; then
    log "WARN: 磁盘剩余 ${avail}G < 5G，跳过本次同步"
    exit 0
fi

# ---- 安装器即时同步（main 分支最新） ----
for f in install.sh install-overseas.sh frontend-install.sh; do
    if curl -fsSL -m 30 "$RAW/$f" -o "$ROOT/$f.new"; then
        if [[ -s "$ROOT/$f.new" ]] && head -1 "$ROOT/$f.new" | grep -q '^#!'; then
            mv "$ROOT/$f.new" "$ROOT/$f"
            chmod 0644 "$ROOT/$f"
            log "updated $f"
        else
            rm -f "$ROOT/$f.new"
            log "WARN: $f 拉取内容异常，保留旧版"
        fi
    else
        log "WARN: $f 拉取失败，保留旧版"
    fi
done

# ---- 版本跟踪：只升不降 ----
latest="$(curl -fsSL -m 15 "${API}/releases/latest" 2>/dev/null | grep -oE '"tag_name"\s*:\s*"[^"]+"' | head -1 | cut -d'"' -f4 || true)"
cur="$(cur)"
if [[ -z "$latest" ]]; then
    log "WARN: gitee API 不可达，跳过版本检测"
    exit 0
fi
# tag 强校验：来自远端 API，后续要拼进路径/清理命令，只允许 vX.Y.Z 字面形
if [[ ! "$latest" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    log "WARN: 远端 tag 非法（$latest），跳过版本检测"
    exit 0
fi
if [[ "${latest#v}" == "$(printf '%s\n%s\n' "${latest#v}" "${cur#v}" | sort -V | head -1)" && "$latest" != "$cur" ]]; then
    log "忽略旧版本 $latest（当前 $cur）"
    exit 0
fi
if [[ "$latest" == "$cur" ]]; then
    log "版本无变化 ($cur)"
else
    log "发现新版本 $cur → $latest，开始同步"
    mkdir -p "$ROOT/dist/$latest"
    ok=1
    for f in kvmcloud-control_linux_amd64.tar.gz kvmcloud-control_linux_arm64.tar.gz \
             kvmcloud-agent_linux_amd64.tar.gz kvmcloud-agent_linux_arm64.tar.gz \
             web-dist.tar.gz; do
        url="${API}/releases/${latest}/attach_files?filename=${f}"
        alt="https://gitee.com/${GITEE_OWNER}/${GITEE_REPO}/releases/download/${latest}/${f}"
        if curl -fsSL -m 300 "$url" -o "$ROOT/dist/$latest/$f" \
           || curl -fsSL -m 300 "$alt" -o "$ROOT/dist/$latest/$f"; then
            log "synced $f"
        else
            # 前端包缺失不算致命（旧 tag 无 web-dist），记录后继续
            if [[ "$f" == web-dist.tar.gz ]]; then
                log "WARN: web-dist.tar.gz 未随 $latest 发布（旧版本前端可继续使用）"
                rm -f "$ROOT/dist/$latest/$f"
            else
                log "ERROR: $f 同步失败，回滚 $latest"
                rm -rf "$ROOT/dist/$latest"
                exit 1
            fi
        fi
    done
    echo "$latest" > /tmp/kvmcloud-cdn-version
    log "已更新到 $latest"
fi

# ---- 当前版本目录的 web-dist 兜底补拉（如曾因缺包跳过） ----
if [[ ! -s "$ROOT/dist/$cur/web-dist.tar.gz" ]]; then
    for f in web-dist.tar.gz; do
        url="${API}/releases/${cur}/attach_files?filename=${f}"
        alt="https://gitee.com/${GITEE_OWNER}/${GITEE_REPO}/releases/download/${cur}/${f}"
        if curl -fsSL -m 300 "$url" -o "$ROOT/dist/$cur/$f" \
           || curl -fsSL -m 300 "$alt" -o "$ROOT/dist/$cur/$f"; then
            log "synced(补) $f"
        else
            log "WARN: $cur 仍无 web-dist.tar.gz"
            rm -f "$ROOT/dist/$cur/$f"
        fi
    done
fi

# ---- 清单重算（覆盖所有版本目录 + 安装器） ----
( cd "$ROOT" && find . -type f ! -name 'checksums.txt' -printf '%P\n' | sort | xargs sha256sum ) > "$ROOT/checksums.tmp"
for d in "$ROOT"/dist/v*; do
    [[ -d "$d" ]] || continue
    v="$(basename "$d")"
    # 每版本清单 = 该版本发行包（含 web-dist.tar.gz）+ 站点根的三个安装器
    # install-overseas.sh fail-closed 校验要求清单里有以 install.sh 结尾的条目
    ( cd "$ROOT" && grep -E "dist/$v/|[[:space:]]install(\.sh|-overseas\.sh|\.sh|-overseas\.sh)$|frontend-install\.sh$" "$ROOT/checksums.tmp" | grep -E "dist/$v/|[[:space:]](install\.sh|install-overseas\.sh|frontend-install\.sh)$" ) > "$d/checksums.txt"
done
mv "$ROOT/checksums.tmp" "$ROOT/checksums.txt"
chmod 0644 "$ROOT/checksums.txt" "$ROOT"/dist/v*/checksums.txt

# ---- 自检 ----
# 80 端口在 TLS 启用后是 301 跳转；业务自检一律走 https（--resolve 钉到本机回环）
fail=0
systemctl is-active nginx >/dev/null || { log "ERROR: nginx down"; fail=1; }
for p in install.sh install-overseas.sh frontend-install.sh; do
    code=$(curl -s -o /dev/null -w '%{http_code}' -m 8 --resolve "$DOMAIN:443:127.0.0.1" "https://$DOMAIN/$p")
    [[ "$code" == 200 ]] || { log "ERROR: https /$p → $code"; fail=1; }
done
http_code=$(curl -s -o /dev/null -w '%{http_code}' -m 5 -H "Host: $DOMAIN" "http://127.0.0.1/install.sh")
[[ "$http_code" == 301 ]] || { log "ERROR: http /install.sh → $http_code"; fail=1; }
for d in "$ROOT"/dist/v*; do
    v="$(basename "$d")"
    for p in "dist/$v/checksums.txt" "dist/$v/kvmcloud-agent_linux_amd64.tar.gz" "dist/$v/kvmcloud-control_linux_amd64.tar.gz"; do
        code=$(curl -s -o /dev/null -w '%{http_code}' -m 8 --resolve "$DOMAIN:443:127.0.0.1" "https://$DOMAIN/$p")
        [[ "$code" == 200 ]] || { log "ERROR: https /$p → $code"; fail=1; }
    done
    # web-dist 仅在存在时自检（未发布的 tag 不强制）
    if [[ -s "$ROOT/dist/$v/web-dist.tar.gz" ]]; then
        code=$(curl -s -o /dev/null -w '%{http_code}' -m 8 --resolve "$DOMAIN:443:127.0.0.1" "https://$DOMAIN/dist/$v/web-dist.tar.gz")
        [[ "$code" == 200 ]] || { log "ERROR: https /dist/$v/web-dist.tar.gz → $code"; fail=1; }
    fi
done
[[ $fail -eq 0 ]] && log "=== sync OK ($cur) ===" || log "=== sync FAILED ==="
exit $fail
