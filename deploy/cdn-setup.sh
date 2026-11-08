#!/usr/bin/env bash
# ============================================================================
# kvmcloud 海外 CDN 分发站一键部署（Debian 12+ / Ubuntu 22+，root 执行）
#
# 在分发机上执行：
#   curl -fsSL https://gitee.com/yuntianojo/kvmcloud/raw/main/deploy/cdn-setup.sh \
#     | bash -s -- [初始版本，默认取 gitee latest release]
#
# 行为:
#   1) nginx + 站点目录 /var/www/kvmcloud-cdn
#   2) 从 gitee 拉取 install.sh / install-overseas.sh 与指定版本发行包
#   3) 重算 checksums.txt（含 install.sh 自身，供海外入口 fail-closed 校验）
#   4) 安装 cdn-sync 定时任务（自动跟踪 gitee 最新 release 更新本站）
#   5) certbot 签发 TLS（失败则 HTTP 先行，可重跑本脚本重试）
#   6) 自检：磁盘/nginx/本地回环下载
# ============================================================================
set -euo pipefail
umask 077

RED=$'\e[31m'; GREEN=$'\e[32m'; YELLOW=$'\e[33m'; NC=$'\e[0m'
info()  { echo "${GREEN}[INFO]${NC} $*"; }
warn()  { echo "${YELLOW}[WARN]${NC} $*"; }
die()   { echo "${RED}[ERROR]${NC} $*" >&2; exit 1; }

[[ "$(id -u)" -eq 0 ]] || die "请以 root 运行"
DOMAIN="${KC_CDN_DOMAIN:-cdn.kvm.mianyun.cloud}"
GITEE_OWNER="${KC_GITEE_OWNER:-yuntianojo}"
GITEE_REPO="${KC_GITEE_REPO:-kvmcloud}"
API="https://gitee.com/api/v5/repos/${GITEE_OWNER}/${GITEE_REPO}"
V="${1:-}"

command -v curl >/dev/null || { apt-get update -qq; apt-get install -y -qq curl ca-certificates; }

# 初始版本：未指定时取 gitee latest release
if [[ -z "$V" ]]; then
    V="$(curl -fsSL --proto '=https' --proto-redir '=https' -m 15 "${API}/releases/latest" | grep -oE '"tag_name"\s*:\s*"[^"]+"' | head -1 | cut -d'"' -f4 || true)"
fi
[[ "$V" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "无法确定初始版本（gitee API 不可达或无 release），请传参指定，如: $0 v0.3.0"
RAW="https://gitee.com/${GITEE_OWNER}/${GITEE_REPO}/raw/${V}"
info "分发版本: $V"

export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq nginx curl ca-certificates >/dev/null

ROOT=/var/www/kvmcloud-cdn
[[ ! -L "$ROOT" ]] || die "CDN 根目录不能是符号链接"
[[ ! -L "$ROOT/dist" && ! -L "$ROOT/.well-known" ]] || die "CDN 公共目录不能是符号链接"
mkdir -p "$ROOT/dist" "$ROOT/.well-known" /var/lib/kvmcloud-cdn
[[ ! -L "$ROOT/dist" && ! -L "$ROOT/.well-known" ]] || die "CDN 公共目录不能是符号链接"
chown root:root "$ROOT" "$ROOT/dist" "$ROOT/.well-known"
chmod 0755 "$ROOT" "$ROOT/dist" "$ROOT/.well-known"
[[ ! -L /var/lib/kvmcloud-cdn ]] || die "CDN 状态目录不能是符号链接"
chown root:root /var/lib/kvmcloud-cdn
chmod 0700 /var/lib/kvmcloud-cdn
STAGE="$(mktemp -d /var/tmp/kvmcloud-cdn-setup.XXXXXX)"
trap 'rm -rf -- "$STAGE"' EXIT
mkdir -p "$STAGE/dist/$V"

# ---- 拉取安装器与发行包（gitee raw + release 资产） ----
fetch() { curl -fsSL --proto '=https' --proto-redir '=https' --retry 3 --connect-timeout 15 --max-time 300 -o "$2" "$1"; }
fetch "$RAW/install.sh"          "$STAGE/install.sh"
fetch "$RAW/install-overseas.sh" "$STAGE/install-overseas.sh"
fetch "${API}/releases/${V}/attach_files?filename=checksums.txt" "$STAGE/upstream-checksums.txt" \
    || fetch "https://gitee.com/${GITEE_OWNER}/${GITEE_REPO}/releases/download/${V}/checksums.txt" "$STAGE/upstream-checksums.txt" \
    || die "无法获取 ${V} 上游 checksums.txt，拒绝发布"
grep -qE '^[0-9a-f]{64}[[:space:]]' "$STAGE/upstream-checksums.txt" \
    || die "上游 checksums.txt 格式异常，拒绝发布"
verify_asset() {
    local name="$1" path="$2" expected actual
    expected="$(awk -v n="$name" '$2 == n || $2 == "*" n {print $1; exit}' "$STAGE/upstream-checksums.txt")"
    [[ "$expected" =~ ^[0-9a-f]{64}$ ]] || die "上游清单缺少有效条目：$name"
    actual="$(sha256sum "$path" | awk '{print $1}')"
    [[ "$actual" == "$expected" ]] || die "上游发行包校验失败：$name"
}
for f in kvmcloud-control_linux_amd64.tar.gz kvmcloud-control_linux_arm64.tar.gz \
         kvmcloud-agent_linux_amd64.tar.gz kvmcloud-agent_linux_arm64.tar.gz; do
    info "拉取 $f"
    fetch "${API}/releases/${V}/attach_files?filename=${f}" "$STAGE/dist/$V/$f" \
        || fetch "https://gitee.com/${GITEE_OWNER}/${GITEE_REPO}/releases/download/${V}/${f}" "$STAGE/dist/$V/$f" \
        || die "发行包拉取失败: $f"
    verify_asset "$f" "$STAGE/dist/$V/$f"
done
chmod 0644 "$STAGE/install.sh" "$STAGE/install-overseas.sh" "$STAGE"/dist/$V/*
mv -f -- "$STAGE/install.sh" "$ROOT/install.sh"
mv -f -- "$STAGE/install-overseas.sh" "$ROOT/install-overseas.sh"
mkdir -p "$ROOT/dist/$V"
[[ ! -L "$ROOT/dist/$V" ]] || die "版本目录不能是符号链接：$V"
chmod 0755 "$ROOT/dist/$V"
mv -f -- "$STAGE"/dist/$V/* "$ROOT/dist/$V/"
version_tmp="$(mktemp /var/lib/kvmcloud-cdn/.version.XXXXXX)"
printf '%s\n' "$V" > "$version_tmp"
chmod 0600 "$version_tmp"
mv -f -- "$version_tmp" /var/lib/kvmcloud-cdn/version

# ---- 清单重算（含 install.sh 自身；路径相对站点根） ----
( cd "$ROOT" && find . -type f ! -name 'checksums.txt' -printf '%P\n' | sort | xargs sha256sum ) > "$ROOT/dist/$V/checksums.txt"
cp "$ROOT/dist/$V/checksums.txt" "$ROOT/checksums.txt"
chmod 0644 "$ROOT/checksums.txt"

# ---- nginx 站点 ----
cat > /etc/nginx/sites-available/kvmcloud-cdn <<'CONF'
server {
    listen 80;
    server_name cdn.kvm.mianyun.cloud;
    root /var/www/kvmcloud-cdn;
    autoindex off;

    location / {
        try_files $uri =404;
        add_header Cache-Control "public, max-age=300";
    }
    location = /install.sh {
        default_type text/x-shellscript;
        add_header Cache-Control "no-cache";
    }
    location = /install-overseas.sh {
        default_type text/x-shellscript;
        add_header Cache-Control "no-cache";
    }
}
CONF
rm -f /etc/nginx/sites-enabled/default
ln -sf /etc/nginx/sites-available/kvmcloud-cdn /etc/nginx/sites-enabled/kvmcloud-cdn
nginx -t
systemctl enable --now nginx
systemctl reload nginx

# ---- 自动更新：cdn-sync 每小时跟踪 gitee latest release ----
fetch "$RAW/deploy/cdn-sync.sh" /usr/local/bin/kvmcloud-cdn-sync
chmod 0755 /usr/local/bin/kvmcloud-cdn-sync
cat > /etc/systemd/system/kvmcloud-cdn-sync.service <<'EOF'
[Unit]
Description=kvmcloud CDN sync (track gitee latest release)

[Service]
Type=oneshot
ExecStart=/usr/local/bin/kvmcloud-cdn-sync
EOF
cat > /etc/systemd/system/kvmcloud-cdn-sync.timer <<'EOF'
[Unit]
Description=kvmcloud CDN sync timer

[Timer]
OnCalendar=hourly
RandomizedDelaySec=300
Persistent=true

[Install]
WantedBy=timers.target
EOF
systemctl daemon-reload
systemctl enable --now kvmcloud-cdn-sync.timer

# ---- TLS（Let's Encrypt；失败不阻断，HTTP 先行可重跑重试） ----
if ! command -v certbot >/dev/null; then
    apt-get install -y -qq certbot python3-certbot-nginx >/dev/null || warn "certbot 安装失败"
fi
if command -v certbot >/dev/null; then
    certbot --nginx -d "$DOMAIN" --non-interactive --agree-tos \
        --register-unsafely-without-email 2>&1 | tail -3 \
        && info "TLS 就绪: https://$DOMAIN" \
        || warn "TLS 签发失败（DNS/80 端口未生效？），HTTP 先行，可稍后重跑本脚本"
fi

# ---- 自检 ----
echo "──────────────────────────────────────────────"
info "自检 [$DOMAIN] 版本 $V"
df -h / | tail -1 | awk '{print "  磁盘: 已用 "$3" / "$2" ("$5")"}'
systemctl is-active nginx >/dev/null && echo "  nginx: active" || warn "nginx 未运行"
for p in install.sh install-overseas.sh "dist/$V/checksums.txt" "dist/$V/kvmcloud-control_linux_amd64.tar.gz"; do
    code=$(curl -s -o /dev/null -w '%{http_code}' -m 5 "http://127.0.0.1/$p")
    echo "  /$p → $code"
done
echo "──────────────────────────────────────────────"
info "CDN 就绪: https://$DOMAIN/install-overseas.sh"
