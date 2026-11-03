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

VERSION="${KC_VERSION:-v0.3.0}"
KC_MIRROR="${KC_MIRROR:-cdn}"             # cdn（默认，海外自建分发站）| gitee | github
API_ADDR="http://127.0.0.1:8080"          # 控制面 API 反代目标
WEB_ROOT="/var/www/kvmcloud"

usage() {
    cat <<'EOF'
用法（两步式）:
  curl -fsSL https://cdn.kvm.mianyun.cloud/frontend-install.sh -o /tmp/kc-web.sh \
    && sudo bash /tmp/kc-web.sh

选项:
  --api-addr ADDR   控制面 API 反代目标（默认 http://127.0.0.1:8080；
                    控制面在其它机器时填 http://IP:8080）
  --mirror SRC      下载通道：cdn | gitee | github（默认 cdn）
  --version VER     发行版本（默认 v0.3.0）
环境变量: KC_VERSION、KC_MIRROR
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --api-addr) API_ADDR="$2"; shift 2 ;;
        --mirror)   KC_MIRROR="$2"; shift 2 ;;
        --version)  VERSION="$2"; shift 2 ;;
        -h|--help)  usage; exit 0 ;;
        *)          die "未知参数: $1（--help 查看用法）" ;;
    esac
done

[[ "$VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "版本号非法: $VERSION"
case "$KC_MIRROR" in cdn|gitee|github) ;; *) die "mirror 只支持 cdn|gitee|github" ;; esac
# 反代目标限制协议 + 主机字符集，杜绝 Location 头注入；path 不允许（后缀拼接语义）
[[ "$API_ADDR" =~ ^https?://[A-Za-z0-9._-]+(\[[0-9A-Fa-f:]+\])?(:[0-9]+)?$ ]] || die "api-addr 非法: $API_ADDR（仅允许 http(s)://host[:port]，不带路径）"
[[ "$(id -u)" -eq 0 ]] || die "请以 root 运行：sudo bash /tmp/kc-web.sh"

command -v curl >/dev/null || command -v wget >/dev/null || die "需要 curl 或 wget"
command -v tar >/dev/null || die "需要 tar"

fetch() { # $1=url $2=dest（仅 https，主机白名单由调用方保证）
    if command -v curl >/dev/null; then
        curl -fsSL --proto '=https' --retry 3 --connect-timeout 10 -o "$2" "$1"
    else
        wget -q -T 20 -t 3 -O "$2" "$1"
    fi
}

asset_url() { # $1=name
    case "$KC_MIRROR" in
        gitee)  echo "https://gitee.com/yuntianojo/kvmcloud/releases/download/${VERSION}/$1" ;;
        github) echo "https://github.com/yuntianojo/kvmcloud/releases/download/${VERSION}/$1" ;;
        *)      echo "https://cdn.kvm.mianyun.cloud/dist/${VERSION}/$1" ;;
    esac
}

verify_checksum() { # $1=文件路径 $2=文件名 → fail-closed
    local sums="/tmp/kvmcloud-web-checksums-${VERSION}.txt"
    fetch "$(asset_url checksums.txt)" "$sums" || die "checksums.txt 下载失败（fail-closed，不安装未校验的前端包）"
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
# 离线优先：/tmp 已有同名包（SFTP 预传/内网拷贝）直接使用
if [[ -s "$TMP" ]]; then
    info "使用已存在的本地包 ${TMP}"
else
    ok=0
    for ch in "$KC_MIRROR" gitee github; do
        [[ "$ch" == "$KC_MIRROR" ]] || { [[ "$KC_MIRROR" == "cdn" ]] || continue; }
        info "下载 web-dist.tar.gz（${ch}）"
        if fetch "$(asset_url web-dist.tar.gz)" "$TMP"; then ok=1; break; fi
        warn "通道 ${ch} 不可用"
    done
    [[ $ok -eq 1 ]] || die "前端包下载失败（cdn/gitee 均不可达）。备选：本地 make web-build 后打包上传到 ${TMP}"
fi
verify_checksum "$TMP" "web-dist.tar.gz"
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
done
if [[ $OTHER_DEFAULT -eq 1 ]]; then
    DEFAULT_OPT=""
    warn "已有其它 default_server 站点：kvmcloud 以 server_name 匹配"
else
    DEFAULT_OPT="default_server"
fi
cat > "${SITES_DIR}/kvmcloud.conf" <<CONF
server {
    listen 80 ${DEFAULT_OPT};
    server_name _ kvmcloud.local;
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
    location / { try_files \$uri \$uri/ /index.html; }
}
CONF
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
code=$(curl -s -o /dev/null -w '%{http_code}' -m 5 http://127.0.0.1/)
api=$(curl -s -o /dev/null -w '%{http_code}' -m 5 http://127.0.0.1/api/v1/nodes)
spa=$(curl -s -o /dev/null -w '%{http_code}' -m 5 http://127.0.0.1/vms)
ip=$(hostname -I 2>/dev/null | awk '{print $1}')

echo
echo "${CYAN}──────────────────────────────────────────────────────────${NC}"
echo "${GREEN}  kvmcloud 控制台 ${VERSION} 安装完成${NC}"
echo "${CYAN}──────────────────────────────────────────────────────────${NC}"
echo "  页面       : http://${ip}/   (index=$code spa=$spa)"
echo "  API 反代   : ${API_ADDR}  (/api/* → $api；502=控制面未启动)"
echo "  页面目录   : ${WEB_ROOT}（重新安装直接重跑本脚本即覆盖升级）"
if [[ "$api" != "200" ]]; then
    warn "API 反代返回 ${api}：本机 8080 未运行控制面。"
    echo "  下一步     : 先跑主控安装（all-in-one/control），再回来刷新页面："
    echo "               curl -fsSL https://cdn.kvm.mianyun.cloud/install.sh -o /tmp/kc.sh \\"
    echo "                 && sudo bash /tmp/kc.sh all-in-one"
fi
echo "  服务管理   : systemctl status nginx"
echo "${CYAN}──────────────────────────────────────────────────────────${NC}"
