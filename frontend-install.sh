#!/usr/bin/env bash
# ============================================================================
# kvmcloud 控制台（前端）一键安装
#
# 一行命令（两步式：先下载校验，再执行）：
#   curl -fsSL https://cdn.kvm.mianyun.cloud/frontend-install.sh -o /tmp/kc-web.sh \
#     && sudo bash /tmp/kc-web.sh
#
# 行为:
#   1) 安装 nginx（已装则跳过）
#   2) 从发行通道下载 web-dist.tar.gz 并按版本 checksums.txt 校验 sha256（fail-closed）
#   3) 解包到 /var/www/kvmcloud，写入 nginx 站点：静态托管 + /api/ 反代本机控制面 :8080
#   4) 验活：index 200 / SPA 路由 200 / API 反代可达性
#
# 前提：本机 8080 已有 kvmcloud-control（install.sh control / all-in-one 装的）。
#       控制面在其它机器时用 --api-addr 指向它（http://IP:8080）。
#
# 安全约束：前端包仅从固定 https 主机下载；checksums.txt 校验失败即终止；
#   不改动 nginx 其它站点配置（只新增 /etc/nginx/sites-available/kvmcloud）。
# ============================================================================
set -euo pipefail

RED=$'\e[31m'; GREEN=$'\e[32m'; YELLOW=$'\e[33m'; CYAN=$'\e[36m'; NC=$'\e[0m'
info()  { echo "${GREEN}[INFO]${NC} $*"; }
warn()  { echo "${YELLOW}[WARN]${NC} $*"; }
die()   { echo "${RED}[ERROR]${NC} $*" >&2; exit 1; }

VERSION="${KC_VERSION:-v1.2.0}"
KC_MIRROR="${KC_MIRROR:-cdn}"             # cdn（默认，海外自建分发站）| gitee | github
API_ADDR="http://127.0.0.1:8080"          # 控制面 API 反代目标
WEB_ROOT="/var/www/kvmcloud"
CONSOLE_PORT=""                            # 随机控制台对外端口（默认自动取 20000-39999）
CONSOLE_BASE=""                            # 随机后台路径（默认自动生成 /u-<8hex>）
CONSOLE_DOMAIN=""                          # 可选域名：提供时走 acme.sh 签 Let's Encrypt 证书
KC_SKIP_TLS="${KC_SKIP_TLS:-0}"            # 1=跳过证书签发（内网/CDN 场景）

usage() {
    cat <<'EOF'
用法（两步式）:
  curl -fsSL https://cdn.kvm.mianyun.cloud/frontend-install.sh -o /tmp/kc-web.sh \
    && sudo bash /tmp/kc-web.sh

选项:
  --api-addr ADDR    控制面 API 反代目标（默认 http://127.0.0.1:8080；
                     控制面在其它机器时填 http://IP:8080）
  --mirror SRC       下载通道：cdn | gitee | github（默认 cdn）
  --version VER      发行版本（默认 v1.2.0）
  --domain NAME      控制台域名（可选）。提供后自动用 acme.sh 签发 Let's Encrypt
                     证书并以 https <域名> 发布；不提供则 http 随机端口。
  --port N           控制台端口（仅 --domain 未提供时生效；默认随机 20000-39999）
环境变量: KC_VERSION、KC_MIRROR、KC_SKIP_TLS=1（跳过证书签发）
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --api-addr) API_ADDR="$2"; shift 2 ;;
        --mirror)   KC_MIRROR="$2"; shift 2 ;;
        --version)  VERSION="$2"; shift 2 ;;
        --domain)   CONSOLE_DOMAIN="$2"; shift 2 ;;
        --port)     CONSOLE_PORT="$2"; shift 2 ;;
        -h|--help)  usage; exit 0 ;;
        *)          die "未知参数: $1（--help 查看用法）" ;;
    esac
done

[[ "$VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "版本号非法: $VERSION"
case "$KC_MIRROR" in cdn|gitee|github) ;; *) die "mirror 只支持 cdn|gitee|github" ;; esac
# 反代目标限制协议 + 主机字符集，杜绝 Location 头注入；path 不允许（后缀拼接语义）
[[ "$API_ADDR" =~ ^https?://[A-Za-z0-9._-]+(\[[0-9A-Fa-f:]+\])?(:[0-9]+)?$ ]] || die "api-addr 非法: $API_ADDR（仅允许 http(s)://host[:port]，不带路径）"
[[ "$(id -u)" -eq 0 ]] || die "请以 root 运行：sudo bash /tmp/kc-web.sh"

# 域名字符集校验（防注入 nginx/acme 参数）
if [[ -n "$CONSOLE_DOMAIN" ]]; then
    [[ "$CONSOLE_DOMAIN" =~ ^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)+$ ]] \
        || die "域名非法: $CONSOLE_DOMAIN"
fi
# 随机端口 + 随机后台路径（不经过 --port/--domain 的默认路径）
rand_port() { shuf -i 20000-39999 -n 1 2>/dev/null || echo $((RANDOM % 20000 + 20000)); }
rand_base() { echo "/u-$(head -c 64 /dev/urandom | od -An -tx1 | tr -d ' \n' | head -c 8)"; }
if [[ -z "$CONSOLE_DOMAIN" && "$KC_SKIP_TLS" != "1" ]]; then
    [[ "$CONSOLE_PORT" =~ ^[0-9]+$ ]] || CONSOLE_PORT="$(rand_port)"
    [[ "$CONSOLE_PORT" =~ ^[0-9]+$ && "$CONSOLE_PORT" -ge 1024 && "$CONSOLE_PORT" -le 65535 ]] \
        || die "端口非法: $CONSOLE_PORT（1024-65535）"
    [[ -n "$CONSOLE_BASE" ]] || CONSOLE_BASE="$(rand_base)"
fi

command -v curl >/dev/null || command -v wget >/dev/null || die "需要 curl 或 wget"
command -v tar >/dev/null || die "需要 tar"

fetch() { # $1=url $2=dest（仅 https，主机白名单由调用方保证）
    if command -v curl >/dev/null; then
        curl -fsSL --proto '=https' --retry 3 --connect-timeout 10 -o "$2" "$1"
    else
        wget -q -T 20 -t 3 -O "$2" "$1"
    fi
}

asset_url() { # $1=name $2=channel
    case "$2" in
        gitee)  echo "https://gitee.com/yuntianojo/kvmcloud/releases/download/${VERSION}/$1" ;;
        github) echo "https://github.com/ojoti/kvmcloud/releases/download/${VERSION}/$1" ;;
        *)      echo "https://cdn.kvm.mianyun.cloud/dist/${VERSION}/$1" ;;
    esac
}

verify_checksum() { # $1=文件路径 $2=文件名 $3=下载通道 → fail-closed
    local sums="/tmp/kvmcloud-web-checksums-${VERSION}.txt"
    fetch "$(asset_url checksums.txt "$3")" "$sums" || die "checksums.txt 下载失败（fail-closed，不安装未校验的前端包）"
    # Gitee 附件可能带固定的 CRLF 前缀，和主安装器一样仅在校验前去掉这两个字节。
    if [[ "$3" == "gitee" && "$(head -c 2 "$1" | od -An -tx1 | tr -d ' \n')" == "0d0a" ]]; then
        local clean
        clean="$(mktemp)"
        tail -c +3 "$1" > "$clean"
        mv -f "$clean" "$1"
    fi
    local expected
    expected="$(grep -E "(/|[[:space:]])${2}\$" "$sums" | awk '{print $1}' | head -1)"
    [[ -n "$expected" ]] || die "checksums.txt 无 $2 条目（fail-closed）"
    local actual
    actual="$(sha256sum "$1" | awk '{print $1}')"
    [[ "$actual" == "$expected" ]] || die "sha256 校验失败：$2"
    info "sha256 校验通过（$2）"
}

# ---------------- 1) nginx ----------------
if ! command -v nginx >/dev/null; then
    info "安装 nginx"
    if command -v apt-get >/dev/null; then
        export DEBIAN_FRONTEND=noninteractive
        apt-get update -qq && apt-get install -y -qq nginx >/dev/null
    elif command -v dnf >/dev/null; then dnf install -y -q nginx >/dev/null
    elif command -v yum >/dev/null; then yum install -y -q nginx >/dev/null
    else die "不支持的包管理器，请手动安装 nginx"; fi
else
    info "nginx 已安装，跳过"
fi

# ---------------- 2) 下载 + 校验 ----------------
TMP="/tmp/kvmcloud-web-${VERSION}.tar.gz"
channel="$KC_MIRROR"
# 离线优先：/tmp 已有同名包（SFTP 预传/内网拷贝）直接使用
if [[ -s "$TMP" ]]; then
    info "使用已存在的本地包 ${TMP}"
else
    ok=0
    channels=("$KC_MIRROR")
    if [[ "$KC_MIRROR" == "cdn" ]]; then channels+=(gitee github); fi
    for channel in "${channels[@]}"; do
        info "下载 web-dist.tar.gz（${channel}）"
        if fetch "$(asset_url web-dist.tar.gz "$channel")" "$TMP"; then ok=1; break; fi
        warn "通道 ${channel} 不可用"
    done
    [[ $ok -eq 1 ]] || die "前端包下载失败（${channels[*]}）。备选：本地 make web-build 后打包上传到 ${TMP}"
fi
verify_checksum "$TMP" "web-dist.tar.gz" "$channel"
tar -tzf "$TMP" >/dev/null 2>&1 || die "包损坏：tar 列表失败"
tar -xzf "$TMP" -C /tmp && [[ -f /tmp/index.html ]] || die "包结构异常（缺 index.html）"

# ---------------- 3) 落地 + nginx 站点 ----------------
info "解包到 ${WEB_ROOT}"
mkdir -p "$WEB_ROOT"
rm -rf "${WEB_ROOT:?}/"*
mv /tmp/index.html /tmp/assets "$WEB_ROOT"/ 2>/dev/null || mv /tmp/index.html "$WEB_ROOT"/

info "写入 nginx 站点（反代控制面 ${API_ADDR}）"
mkdir -p /etc/nginx/sites-available /etc/nginx/sites-enabled 2>/dev/null || true
if [[ -d /etc/nginx/sites-enabled ]]; then
    SITES_DIR="/etc/nginx/sites-available"; ENABLED="/etc/nginx/sites-enabled"
    # 清掉本安装器历史版本可能的旧文件名（kvmcloud 无后缀），避免与 kvmcloud.conf 双份冲突
    rm -f "$ENABLED/kvmcloud" "${SITES_DIR}/kvmcloud"
else
    # RHEL 系无 sites-enabled：用 conf.d 单文件
    SITES_DIR="/etc/nginx/conf.d"; ENABLED=""
fi
# default_server 冲突检测：排除自身 kvmcloud.conf 后，若已有其它 server 块声明则不重复声明
OTHER_DEFAULT=0
for f in "$ENABLED"/* "${SITES_DIR}"/*.conf; do
    [[ -f "$f" ]] || continue
    base="$(basename "$f")"
    [[ "$base" == "kvmcloud.conf" ]] && continue
    if grep -qs "listen[^;]*default_server" "$f"; then OTHER_DEFAULT=1; fi
done 2>/dev/null || true
if [[ $OTHER_DEFAULT -eq 1 ]]; then
    warn "已有其它 default_server 站点：kvmcloud 以 server_name 匹配"
fi
DEFAULT_OPT=""
if [[ $OTHER_DEFAULT -ne 1 ]]; then DEFAULT_OPT="default_server"; fi

# ---- 三种发布模式 ----
# 域名模式: 以 CONSOLE_DOMAIN 为 server_name，acme.sh 签 Let's Encrypt 证书，listen 443 ssl
# TLS 跳过: KC_SKIP_TLS=1， listen 80 / 默认 server_name（内网或前置 CDN 场景）
# 默认模式: listen 随机端口 CONSOLE_PORT，SPA/API 挂在随机路径 CONSOLE_BASE 下
TLS_CERT=""; TLS_KEY=""
if [[ -n "$CONSOLE_DOMAIN" ]]; then
    SERVER_NAME="$CONSOLE_DOMAIN"
    API_BASE="/"
    LISTEN_PORT="80"
elif [[ "$KC_SKIP_TLS" == "1" ]]; then
    SERVER_NAME="_ kvmcloud.local"
    API_BASE="/"
    LISTEN_PORT="80"
else
    SERVER_NAME="_"
    API_BASE="$CONSOLE_BASE"
    LISTEN_PORT="$CONSOLE_PORT"
fi
if [[ -n "$CONSOLE_DOMAIN" && "$KC_SKIP_TLS" != "1" ]]; then
    # ---- 证书签发：acme.sh standalone（HTTP-01 走本安装器占位的 80 站点）----
    if ! command -v acme.sh >/dev/null 2>&1 && [[ ! -s /root/.acme.sh/acme.sh ]]; then
        info "安装 acme.sh（Let's Encrypt 客户端）"
        export DEBIAN_FRONTEND=noninteractive
        (command -v apt-get >/dev/null && apt-get install -y -qq socat cron >/dev/null) || \
        (command -v dnf >/dev/null && dnf install -y -q socat cronie >/dev/null) || \
        (command -v yum >/dev/null && yum install -y -q socat cronie >/dev/null) || true
        curl -fsSL --proto '=https' https://get.acme.sh -o /tmp/getacme.sh 2>/dev/null \
            && sh /tmp/getacme.sh >/dev/null 2>&1 || die "acme.sh 安装失败，无法为 ${CONSOLE_DOMAIN} 签发证书"
    fi
    ACME="/root/.acme.sh/acme.sh"
    [[ -s "$ACME" ]] || ACME="$(command -v acme.sh)"
    [[ -n "$ACME" && -s "$ACME" ]] || die "acme.sh 不可用"
    CERT_DIR="/etc/nginx/ssl/${CONSOLE_DOMAIN}"
    mkdir -p "$CERT_DIR"
    info "签发 Let's Encrypt 证书（HTTP-01，需 ${CONSOLE_DOMAIN} 已解析到本机且 80 可出网）"
    "$ACME" --issue -d "$CONSOLE_DOMAIN" --standalone --install-cert "$CONSOLE_DOMAIN" \
        --key-file       "$CERT_DIR/key.pem" \
        --fullchain-file "$CERT_DIR/fullchain.pem" \
        --reloadcmd      "systemctl reload nginx 2>/dev/null || systemctl restart nginx" \
        --server letsencrypt >/dev/null 2>&1 \
        || die "证书签发失败：检查 ${CONSOLE_DOMAIN} DNS 解析与 80 端口可达性（或改用 KC_SKIP_TLS=1）"
    TLS_CERT="$CERT_DIR/fullchain.pem"
    TLS_KEY="$CERT_DIR/key.pem"
fi

cat > "${SITES_DIR}/kvmcloud.conf" <<CONF
server {
    listen ${LISTEN_PORT} ${DEFAULT_OPT};
    server_name ${SERVER_NAME};
    root ${WEB_ROOT};
    index index.html;
    access_log /var/log/nginx/kvmcloud.access.log;

    location /api/ {
        proxy_pass ${API_ADDR};
        proxy_set_header Host \$host;
        proxy_set_header X-Real-IP \$remote_addr;
        proxy_read_timeout 30s;
    }
    location = /healthz {
        proxy_pass ${API_ADDR}/healthz;
        access_log off;
    }
CONF
# 随机后台路径模式：把 /u-<hex>/ 整段映射为 SPA 根（root 试文件 → 失败回 index.html）
if [[ "$API_BASE" != "/" ]]; then
    cat >> "${SITES_DIR}/kvmcloud.conf" <<CONF
    location ${API_BASE}/ {
        alias ${WEB_ROOT}/;
        try_files \$uri \$uri/ ${API_BASE}/index.html;
    }
CONF
fi
cat >> "${SITES_DIR}/kvmcloud.conf" <<CONF
    location / { try_files \$uri \$uri/ /index.html; }
}
CONF
# HTTPS 站点（域名模式）：443 + ssl 证书 + API 反代同根；整体重写覆盖上面的 HTTP 配置，
# 80 站点仅保留 acme HTTP-01 与 301 跳转
if [[ -n "$TLS_CERT" ]]; then
    cat > "${SITES_DIR}/kvmcloud.conf" <<CONF
server {
    listen 80;
    server_name ${CONSOLE_DOMAIN};
    location /.well-known/acme-challenge/ { root /var/www/html; }
    location / { return 301 https://\$host\$request_uri; }
}
server {
    listen 443 ssl;
    http2 on;
    server_name ${CONSOLE_DOMAIN};
    root ${WEB_ROOT};
    index index.html;
    ssl_certificate     ${TLS_CERT};
    ssl_certificate_key ${TLS_KEY};
    ssl_protocols TLSv1.2 TLSv1.3;
    access_log /var/log/nginx/kvmcloud.access.log;

    location /api/ {
        proxy_pass ${API_ADDR};
        proxy_set_header Host \$host;
        proxy_set_header X-Real-IP \$remote_addr;
        proxy_read_timeout 30s;
    }
    location = /healthz {
        proxy_pass ${API_ADDR}/healthz;
        access_log off;
    }
    location / { try_files \$uri \$uri/ /index.html; }
}
CONF
fi
if [[ -n "$ENABLED" ]]; then
    # 仅移除发行版默认示例站（Debian default）；用户自建站点不动
    rm -f "$ENABLED/default"
    ln -sf "${SITES_DIR}/kvmcloud.conf" "$ENABLED/kvmcloud.conf"
fi
nginx -t || { journalctl -u nginx --no-pager | tail -5; die "nginx 配置校验失败"; }
systemctl enable --now nginx >/dev/null 2>&1 || true
systemctl reload nginx 2>/dev/null || systemctl restart nginx

# ---------------- 4) 验活 ----------------
sleep 1
ip=$(hostname -I 2>/dev/null | awk '{print $1}')
if [[ -n "$TLS_CERT" ]]; then
    # HTTPS 域名模式：同根，/api/ 反代不受后台路径影响
    code=$(curl -sk -o /dev/null -w '%{http_code}' -m 5 "https://${CONSOLE_DOMAIN}/" \
        --resolve "${CONSOLE_DOMAIN}:443:127.0.0.1")
    api=$(curl -sk -o /dev/null -w '%{http_code}' -m 5 "https://${CONSOLE_DOMAIN}/api/v1/nodes" \
        --resolve "${CONSOLE_DOMAIN}:443:127.0.0.1")
    spa=$code
    ACCESS_URL="https://${CONSOLE_DOMAIN}/"
    LISTEN_DESC="域名 ${CONSOLE_DOMAIN}（证书自动续期：acme.sh cron）"
else
    # 随机端口 + 随机后台路径模式；API 反代仍固定 /api/（SPA 注入的 base 前缀不需特别配置）
    code=$(curl -s -o /dev/null -w '%{http_code}' -m 5 "http://127.0.0.1:${LISTEN_PORT}${API_BASE}/")
    api=$(curl -s -o /dev/null -w '%{http_code}' -m 5 "http://127.0.0.1:${LISTEN_PORT}/api/v1/nodes")
    spa=$(curl -s -o /dev/null -w '%{http_code}' -m 5 "http://127.0.0.1:${LISTEN_PORT}${API_BASE}/vms")
    ACCESS_URL="http://${ip}:${LISTEN_PORT}${API_BASE}/"
    LISTEN_DESC="端口 ${LISTEN_PORT}，后台路径 ${API_BASE}"
fi

echo
echo "${CYAN}──────────────────────────────────────────────────────────${NC}"
echo "${GREEN}  kvmcloud 控制台 ${VERSION} 安装完成${NC}"
echo "${CYAN}──────────────────────────────────────────────────────────${NC}"
echo "  页面       : ${ACCESS_URL}   (index=$code spa=$spa)"
echo "  监听       : ${LISTEN_DESC}"
echo "  API 反代   : ${API_ADDR}  (/api/* → $api；502=控制面未启动)"
echo "  页面目录   : ${WEB_ROOT}（重新安装直接重跑本脚本即覆盖升级）"
if [[ -n "$TLS_CERT" ]]; then
    echo "  证书       : /etc/nginx/ssl/${CONSOLE_DOMAIN}/（acme.sh 自动续期）"
else
    echo "  提示       : 后台路径唯一入口为上述 URL；/ 根路径无页面。"
fi
if [[ "$api" != "200" ]]; then
    warn "API 反代返回 ${api}：本机 8080 未运行控制面。"
    echo "  下一步     : 先跑主控安装（all-in-one/control），再回来刷新页面："
    echo "               curl -fsSL https://cdn.kvm.mianyun.cloud/install.sh -o /tmp/kc.sh \\"
    echo "                 && sudo bash /tmp/kc.sh all-in-one"
fi
echo "  服务管理   : systemctl status nginx"
echo "${CYAN}──────────────────────────────────────────────────────────${NC}"
