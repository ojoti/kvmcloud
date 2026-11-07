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

# ---- 安装器同步（钉 tag，不跟 main） ----
# 历史实现每小时从 raw/main 拉安装器覆盖本站——仓库写权限一旦被拿到，
# 一小时内所有经本站安装的机器都会执行带后门的脚本，且本站现算的
# checksums 会"证明"它是正版（C-06 自证循环）。
# 现在改为：只从**固定 tag** 取安装器，与发行包同源同版本。
INSTALLER_TAG="${KC_INSTALLER_TAG:-v0.9.5}"
if [[ ! "$INSTALLER_TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    log "WARN: KC_INSTALLER_TAG 非法（$INSTALLER_TAG），保留现有安装器"
else
    for f in install.sh install-overseas.sh frontend-install.sh; do
        url="https://gitee.com/${GITEE_OWNER}/${GITEE_REPO}/raw/${INSTALLER_TAG}/${f}"
        if curl -fsSL -m 30 "$url" -o "$ROOT/$f.new"; then
            # 内容形态检查：必须是可执行的 shell 脚本（有 shebang 且非空）。
            if [[ -s "$ROOT/$f.new" ]] && head -1 "$ROOT/$f.new" | grep -q '^#!'; then
                if cmp -s "$ROOT/$f.new" "$ROOT/$f"; then
                    rm -f "$ROOT/$f.new"
                else
                    mv "$ROOT/$f.new" "$ROOT/$f"
                    chmod 0644 "$ROOT/$f"
                    log "updated $f (from $INSTALLER_TAG)"
                fi
            else
                rm -f "$ROOT/$f.new"
                log "WARN: $f 拉取内容异常，保留旧版"
            fi
        else
            log "WARN: $f 拉取失败（$INSTALLER_TAG），保留旧版"
        fi
    done
fi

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
    cur="$latest"   # 同步成功后立刻更新，否则下面的 web-dist 兜底会补到旧版本
    log "已更新到 $latest"
fi

# ---- 历史版本回填 ----
# 每小时只跟踪 latest，两个 tag 在同一个小时窗口内先后发布时（如 v0.9.2 被
# v0.9.3 覆盖）前者会被永久跳过，dist/v0.9.2 从不存在。这里枚举最近的 release，
# 对缺失的版本目录补同步（只补 control/agent 四个包，失败不阻断）。
#
# 注意 Gitee 的 releases 列表是**按创建时间升序**返回的：per_page=1 拿到的
# 是最旧的那个，v0.2.1 —— 不是最新的。因此这里比较所有页的 tag，
# 取版本号最大者，不能取第一页第一条。
backfill_versions() {
    local page list tags t f ok_all
    tags=""
    for page in 1 2 3; do
        list="$(curl -fsSL -m 30 "${API}/releases?per_page=30&page=${page}" 2>/dev/null || true)"
        [[ -n "$list" ]] || break
        local found
        found="$(printf '%s' "$list" | grep -oE '"tag_name"[[:space:]]*:[[:space:]]*"[^"]+"' \
            | sed -E 's/.*"([^"]+)"$/\1/' | sort -u)"
        [[ -z "$found" ]] && break
        tags="$(printf '%s\n%s\n' "$tags" "$found" | grep -v '^$' | sort -u)"
    done
    [[ -n "$tags" ]] || { log "WARN: 无法枚举历史版本，跳过回填"; return 0; }
    # 只回填最近若干版本，避免每次把远古版本都重试一遍
    local recent
    recent="$(printf '%s\n' "$tags" | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | sort -V | tail -5)"
    for t in $recent; do
        [[ "$t" == "$latest" ]] && continue
        [[ -d "$ROOT/dist/$t" ]] && continue
        log "回填缺失版本 $t"
        mkdir -p "$ROOT/dist/$t"
        ok_all=1
        for f in kvmcloud-control_linux_amd64.tar.gz kvmcloud-control_linux_arm64.tar.gz \
                 kvmcloud-agent_linux_amd64.tar.gz kvmcloud-agent_linux_arm64.tar.gz; do
            if curl -fsSL -m 300 "${API}/releases/${t}/attach_files?filename=${f}" -o "$ROOT/dist/$t/$f" \
               || curl -fsSL -m 300 "https://gitee.com/${GITEE_OWNER}/${GITEE_REPO}/releases/download/${t}/${f}" -o "$ROOT/dist/$t/$f"; then
                :
            else
                ok_all=0
                break
            fi
        done
        if [[ $ok_all -eq 1 ]]; then
            log "回填完成 $t"
        else
            log "WARN: $t 回填失败（发行页可能已无该版本资产），清理半成品"
            rm -rf "$ROOT/dist/$t"
        fi
    done
}
backfill_versions

# ---- web-dist 兜底补拉：遍历所有版本目录（不只最新版） ----
# 前端包与后端同 tag 发布，但历史 tag 可能缺附件 / 曾因下载失败被跳过。
# 遍历全部目录可自愈历史缺口，且不依赖上面的 cur 是否正确。
for d in "$ROOT"/dist/v*; do
    [[ -d "$d" ]] || continue
    v="$(basename "$d")"
    [[ -s "$d/web-dist.tar.gz" ]] && continue
    url="${API}/releases/${v}/attach_files?filename=web-dist.tar.gz"
    alt="https://gitee.com/${GITEE_OWNER}/${GITEE_REPO}/releases/download/${v}/web-dist.tar.gz"
    if curl -fsSL -m 300 "$url" -o "$d/web-dist.tar.gz" \
       || curl -fsSL -m 300 "$alt" -o "$d/web-dist.tar.gz"; then
        log "synced(补) $v/web-dist.tar.gz"
    else
        log "WARN: $v 无 web-dist.tar.gz（该 tag 可能未发布前端包）"
        rm -f "$d/web-dist.tar.gz"
    fi
done

# ---- 清单重算（覆盖所有版本目录 + 安装器） ----
# 临时文件必须放在 $ROOT 之外：写在 $ROOT 里会被下面的 find 收进清单，
# 历史上站点根 checksums.txt 就因此混进了一条 "checksums.tmp" 条目。
TMP_LIST="$(mktemp)"
( cd "$ROOT" && find . -type f ! -name 'checksums.txt' -printf '%P\n' | sort | xargs sha256sum ) > "$TMP_LIST"
for d in "$ROOT"/dist/v*; do
    [[ -d "$d" ]] || continue
    v="$(basename "$d")"
    # 每版本清单 = 该版本全部发行包（control/agent/web-dist）+ 站点根的三个安装器
    # 注意 sha256sum 行以哈希开头，dist 路径在行中，不能用 ^ 锚定
    ( cd "$ROOT" && grep -E "dist/$v/|[[:space:]](install\.sh|install-overseas\.sh|frontend-install\.sh)$" "$TMP_LIST" ) > "$d/checksums.txt"
done
mv "$TMP_LIST" "$ROOT/checksums.txt"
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
