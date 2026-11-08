#!/usr/bin/env bash
# ============================================================================
# kvmcloud 极客模式一键安装（Ubuntu/Debian/CentOS/Rocky/Alma）
#
# 一行命令（两步式：先下载校验，再执行）：
#   curl -fsSL https://gitee.com/yuntianojo/kvmcloud/raw/main/install.sh -o /tmp/kvmcloud-install.sh \
#     && sudo bash /tmp/kvmcloud-install.sh all-in-one
#
# 角色:
#   all-in-one    单机全栈：主控 + 本机计算节点
#   control       仅主控
#   agent         仅计算节点（接入已有主控）
#   deps          仅系统依赖
#   uninstall     卸载
#
# 特性:
#   - 双通道自动选择（国内 Gitee / 海外 GitHub，失败自动回退）
#   - 自动识别发行版并替换国内镜像源（--no-mirror-swap 关闭，原文件 .bak 备份）
#   - 全静默安装；all-in-one/control 自动开通 PostgreSQL 库号（免手配 DATABASE_URL）
#   - env / systemd 单元由脚本内联生成，不依赖仓库检出
#   - 二进制 sha256 校验（release checksums.txt）；端口占用 / KVM 可用性预检
#   - 安装完成打印摘要与下一步命令
#
# 安全约束：二进制仅从固定 https 主机（gitee.com / github.com）下载并校验摘要；
#   版本号强校验；注册令牌与数据库口令 0600 落盘，不进源码、不进日志。
# ============================================================================
set -euo pipefail
# 默认收紧权限：本脚本会写 DATABASE_URL / ADMIN_PASSWORD / JOIN_TOKEN 等凭据，
# 历史实现是 "cat > file" 之后再 chmod 0600，中间有一段 0644 可读窗口
# （同机低权用户轮询 /etc/cloud 即可读到）。umask 077 让新建文件默认 0600。
umask 077

RED=$'\e[31m'; GREEN=$'\e[32m'; YELLOW=$'\e[33m'; CYAN=$'\e[36m'; NC=$'\e[0m'
info()  { echo "${GREEN}[INFO]${NC} $*"; }
warn()  { echo "${YELLOW}[WARN]${NC} $*"; }
die()   { echo "${RED}[ERROR]${NC} $*" >&2; exit 1; }

# ---------------- 默认值 ----------------
ROLE="menu"
VERSION="${KC_VERSION:-v1.1.1}"
KC_MIRROR="${KC_MIRROR:-auto}"           # auto | gitee | github | cdn
SWAP_MIRRORS=true
CONTROL_ADDR=""; JOIN_TOKEN=""; TOKEN_STDIN=false; CONTROL_HTTP_URL=""; CONTROL_CA_CERT=""; CONTROL_TLS_SERVER_NAME=""
NODE_NAME="$(hostname 2>/dev/null || echo node)"; NO_DEPS=false
NODE_ID=""; CLUSTER_ID=""
LOCAL_PKG=""; LOCAL_SHA256=""     # 离线安装：显式指定包与摘要（不再信任 /tmp 同名文件）
CPU_RATIO="4"; MEM_RATIO="1.5"; DISK_RATIO="2"; BW_RATIO="1"
DB_PASSWORD="${KC_DB_PASSWORD:-}"

usage() {
    cat <<'EOF'
用法（推荐两步式：下载后校验执行）:
  curl -fsSL https://gitee.com/yuntianojo/kvmcloud/raw/main/install.sh -o /tmp/kvmcloud-install.sh \
    && sudo bash /tmp/kvmcloud-install.sh all-in-one
  curl -fsSL https://raw.githubusercontent.com/yuntianojo/kvmcloud/main/install.sh -o /tmp/kvmcloud-install.sh \
    && sudo bash /tmp/kvmcloud-install.sh control

角色:
  all-in-one          单机全栈：主控 + 本机计算节点（数据库自动开通）
  control             仅主控（PostgreSQL/Redis 自动装并自动建库）
  agent               仅计算节点（只装 KVM/libvirt/TC，零控制面依赖）
  deps                仅安装系统依赖
  uninstall [target]  卸载（control|agent|all，默认 all）

选项:
  --control-addr ADDR   主控 gRPC 地址（agent 必填）
  --control-http-url URL 主控 HTTPS API 基址（远程可选，默认 https://<gRPC主机>:443）
  --control-ca-cert PATH 私有 CA PEM 路径（远程 agent 使用；公有 CA 留空）
  --control-tls-server-name NAME TLS 证书名称（CONTROL_ADDR 使用 IP/别名时配置）
  --token-stdin         从隐藏终端提示或 stdin 读取节点注册令牌（agent 必填）
  --node-name NAME      节点名（默认 $(hostname)）
  --mirror SRC          下载通道：gitee | github | cdn（默认 auto 探测；海外入口 install-overseas.sh 默认 cdn）
  --local-pkg PATH      离线安装：使用本地发行包（必须同时给 --local-sha256）
  --local-sha256 HEX    本地包 sha256（64 位小写十六进制；离线安装同样强制校验）
  --version VER         发行版本（默认 v0.9.9）
  --no-deps             路过系统依赖安装
  --no-mirror-swap      不替换国内镜像源
  --db-password PASS    自动建库口令（默认随机生成）
  --cpu-ratio R 等      四维超开比（默认 4 / 1.5 / 2 / 1）
环境变量: DATABASE_URL（外部数据库）、CONTROL_JOIN_TOKEN、KC_VERSION、KC_MIRROR
EOF
}

# ---------------- 参数解析 ----------------
while [[ $# -gt 0 ]]; do
    case "$1" in
        all-in-one|control|agent|deps) ROLE="$1"; shift ;;
        uninstall) ROLE="uninstall"; [[ -n "${2:-}" && "$2" != -* ]] && { UNINSTALL_TARGET="$2"; shift; }; shift ;;
        --control-addr) CONTROL_ADDR="$2"; shift 2 ;;
        --control-http-url) CONTROL_HTTP_URL="$2"; shift 2 ;;
        --control-ca-cert) CONTROL_CA_CERT="$2"; shift 2 ;;
        --control-tls-server-name) CONTROL_TLS_SERVER_NAME="$2"; shift 2 ;;
        --token)        die "不接受明文 --token 参数；请使用 --token-stdin" ;;
        --token-stdin)  TOKEN_STDIN=true; shift ;;
        --node-name)    NODE_NAME="$2"; shift 2 ;;
        # 接入向导生成的命令会带这两个参数（core 节点身份）；agent.env 记录后
        # 由控制面按 hostname 关联，当前仅接受以避免"未知参数"退出。
        --node-id)      NODE_ID="$2"; shift 2 ;;
        --cluster-id)   CLUSTER_ID="$2"; shift 2 ;;
        --mirror)       KC_MIRROR="$2"; shift 2 ;;
        --version)      VERSION="$2"; shift 2 ;;
        --local-pkg)    LOCAL_PKG="$2"; shift 2 ;;
        --local-sha256) LOCAL_SHA256="$2"; shift 2 ;;
        --no-deps)      NO_DEPS=true; shift ;;
        --no-mirror-swap) SWAP_MIRRORS=false; shift ;;
        --db-password)  DB_PASSWORD="$2"; shift 2 ;;
        --cpu-ratio)    CPU_RATIO="$2"; shift 2 ;;
        --mem-ratio)    MEM_RATIO="$2"; shift 2 ;;
        --disk-ratio)   DISK_RATIO="$2"; shift 2 ;;
        --bw-ratio)     BW_RATIO="$2"; shift 2 ;;
        -h|--help)      usage; exit 0 ;;
        *)              die "未知参数: $1（--help 查看用法）" ;;
    esac
done

[[ "$VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "版本号非法: $VERSION"
case "$KC_MIRROR" in auto|gitee|github|cdn) ;; *) die "mirror 只支持 auto|gitee|github|cdn" ;; esac
[[ ${#NODE_NAME} -le 255 && "$NODE_NAME" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]] ||
    die "节点名只能包含 1-255 位字母、数字、点、下划线和连字符，且不能以符号开头"
uuid_re='^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$'
[[ -z "$NODE_ID" || "$NODE_ID" =~ $uuid_re ]] || die "NODE_ID 必须是 UUID"
[[ -z "$CLUSTER_ID" || "$CLUSTER_ID" =~ $uuid_re ]] || die "CLUSTER_ID 必须是 UUID"
for ratio in "$CPU_RATIO" "$MEM_RATIO" "$DISK_RATIO" "$BW_RATIO"; do
    [[ "$ratio" =~ ^[0-9]+([.][0-9]+)?$ ]] || die "资源超开比必须是非负十进制数"
done
[[ "$(id -u)" -eq 0 ]] || die "请以 root 运行：curl -fsSL <url> -o /tmp/kvmcloud-install.sh && sudo bash /tmp/kvmcloud-install.sh ${ROLE}"

if [[ "$ROLE" == "agent" ]]; then
    [[ "$TOKEN_STDIN" == "true" ]] || die "agent 模式需要 --token-stdin；不要把令牌放在命令参数中"
    if [[ -t 0 ]]; then
        [[ -r /dev/tty ]] || die "无法读取终端；请通过 stdin 安全传入令牌"
        IFS= read -r -s -p "JOIN_TOKEN: " JOIN_TOKEN </dev/tty || die "读取 JOIN_TOKEN 失败"
        printf '\n' >/dev/tty
    else
        IFS= read -r JOIN_TOKEN || [[ -n "$JOIN_TOKEN" ]] || die "stdin 中没有 JOIN_TOKEN"
    fi
    [[ "$JOIN_TOKEN" =~ ^[A-Za-z0-9._~+/=-]{1,512}$ ]] ||
        die "JOIN_TOKEN 为空、过长或包含不支持的字符（允许 1-512 位字母、数字及 ._~+/=-）"
fi

# ---------------- 基础探测 ----------------
command -v curl >/dev/null || die "需要 curl（必须支持 HTTPS-only 重定向校验）"

http_probe() { # $1=url → 0=可达
    if command -v curl >/dev/null; then curl -m 3 -fsSI "$1" >/dev/null 2>&1
    else wget -q -T 3 --spider "$1" >/dev/null 2>&1; fi
}

fetch() { # $1=url $2=dest（仅 https，由调用方保证主机白名单）
    # --proto/--proto-redir 双约束：初始请求与所有重定向都必须是 https，
    # 防止 30x 降级到明文 HTTP。GNU Wget 的 --https-only 不提供同等保证。
    curl -fsSL --proto '=https' --proto-redir '=https' \
        --retry 3 --connect-timeout 10 -o "$2" "$1"
}

# 下载通道：gitee（国内快）/ github / cdn（海外自建分发站）；auto 优先探测 gitee，不通回退 github。
detect_channel() {
    [[ "$KC_MIRROR" != "auto" ]] && { echo "$KC_MIRROR"; return; }
    if http_probe "https://gitee.com"; then echo "gitee"; else echo "github"; fi
}
CHANNEL=$(detect_channel)
case "$CHANNEL" in gitee|github|cdn) ;; *) CHANNEL="gitee" ;; esac

detect_pkg() {
    if command -v apt-get >/dev/null; then echo "apt";
    elif command -v dnf >/dev/null; then echo "dnf";
    elif command -v yum >/dev/null; then echo "yum";
    else echo "unknown"; fi
}
PKG=$(detect_pkg)

detect_arch() {
    case "$(uname -m)" in
        x86_64)  echo "amd64" ;;
        aarch64) echo "arm64" ;;
        *)       echo "unsupported" ;;
    esac
}
ARCH=$(detect_arch)

# ---------------- 国内镜像源自动替换（备份 + 一次性） ----------------
swap_mirrors() {
    [[ "$SWAP_MIRRORS" == true && "$CHANNEL" == "gitee" ]] || return 0
    [[ "$PKG" == "unknown" ]] && return 0
    mkdir -p /var/lib/kvmcloud
    local marker="/var/lib/kvmcloud/.mirrors-swapped"
    [[ -e "$marker" ]] && return 0
    case "$PKG" in
        apt)
            local f
            for f in /etc/apt/sources.list /etc/apt/sources.list.d/ubuntu.sources; do
                [[ -f "$f" ]] || continue
                cp -n "$f" "${f}.kvmcloud.bak" 2>/dev/null || true
                sed -i -E \
                  -e 's#(https?)://(archive\.ubuntu\.com|security\.ubuntu\.com|cn\.archive\.ubuntu\.com)#https://mirrors.aliyun.com#g' \
                  -e 's#(https?)://(deb\.debian\.org|security\.debian\.org)#https://mirrors.aliyun.com#g' \
                  "$f"
            done
            info "已替换 apt 镜像源为阿里云（原文件 *.kvmcloud.bak）"
            ;;
        dnf|yum)
            local f swapped=false
            for f in /etc/yum.repos.d/*.repo; do
                [[ -f "$f" ]] || continue
                if grep -q "dl.rockylinux.org" "$f"; then
                    cp -n "$f" "${f}.kvmcloud.bak" 2>/dev/null || true
                    sed -i -e 's|^mirrorlist=|#mirrorlist=|' \
                        -e 's|^#baseurl=http://dl\.rockylinux\.org/\$contentdir|baseurl=https://mirrors.aliyun.com/rockylinux|' "$f"
                    swapped=true
                elif grep -q "dl.almalinux.org" "$f"; then
                    cp -n "$f" "${f}.kvmcloud.bak" 2>/dev/null || true
                    sed -i -e 's|^mirrorlist=|#mirrorlist=|' \
                        -e 's|^#baseurl=http://dl\.almalinux\.org/\$contentdir|baseurl=https://mirrors.aliyun.com/almalinux|' "$f"
                    swapped=true
                elif grep -q "mirror.centos.org" "$f"; then
                    cp -n "$f" "${f}.kvmcloud.bak" 2>/dev/null || true
                    sed -i -e 's|^mirrorlist=|#mirrorlist=|' \
                        -e 's|# baseurl=http://mirror.centos.org|baseurl=https://mirrors.aliyun.com/centos|' \
                        -e 's|^baseurl=http://mirror.centos.org|baseurl=https://mirrors.aliyun.com/centos|' "$f"
                    swapped=true
                fi
            done
            $swapped && info "已替换 yum/dnf 镜像源为阿里云（原文件 *.kvmcloud.bak）"
            ;;
    esac
    touch "$marker"
}

# ---------------- 端口预检 ----------------
preflight_ports() {
    command -v ss >/dev/null || return 0
    local port
    # HTTP 端口可能与 control.env 旧配置（升级）或随机端口（新装）不同，两处都查。
    for port in 8080 9443; do
        if ss -ltn 2>/dev/null | awk '{print $4}' | grep -qE "[:.]${port}\$"; then
            warn "端口 ${port} 已被监听（升级/重装属正常现象，新服务将复用）"
        fi
    done
}

# ---------------- 依赖安装 ----------------
install_deps_control() {
    info "安装控制面依赖（PostgreSQL/Redis）[${PKG}]"
    case "$PKG" in
        apt)
            export DEBIAN_FRONTEND=noninteractive
            apt-get update -qq
            apt-get install -y -qq postgresql redis-server curl ca-certificates >/dev/null
            ;;
        dnf|yum)
            $PKG install -y -q postgresql-server postgresql-contrib redis curl ca-certificates >/dev/null
            postgresql-setup --initdb >/dev/null 2>&1 || true
            ;;
        *) die "不支持的包管理器，请手动安装 PostgreSQL/Redis" ;;
    esac
    systemctl enable --now postgresql redis-server 2>/dev/null \
        || systemctl enable --now postgresql redis 2>/dev/null || true
    info "依赖服务已启动（仅此一份，agent 复用）"
}

install_deps_agent() {
    info "安装计算节点依赖（KVM/libvirt/TC/NAT）[${PKG}] —— 不安装 PG/Redis"
    case "$PKG" in
        apt)
            export DEBIAN_FRONTEND=noninteractive
            apt-get update -qq
            apt-get install -y -qq qemu-kvm libvirt-daemon-system libvirt-clients \
                bridge-utils iproute2 curl genisoimage nftables >/dev/null
            ;;
        dnf|yum)
            $PKG install -y -q qemu-kvm libvirt bridge-utils iproute-tc curl genisoimage nftables >/dev/null
            ;;
        *) die "不支持的包管理器，请手动安装 KVM/libvirt/iproute-tc" ;;
    esac
    systemctl enable --now libvirtd
    # NAT 模式前置：IPv4 转发持久化（Agent 启动时也会即时写入，此处保证重启后仍生效）。
    if [[ ! -f /etc/sysctl.d/99-kvmcloud.conf ]]; then
        cat > /etc/sysctl.d/99-kvmcloud.conf <<'SYSCTL'
# kvmcloud：端口转发（DNAT/masquerade）依赖 IPv4 转发
net.ipv4.ip_forward = 1
SYSCTL
        chmod 0644 /etc/sysctl.d/99-kvmcloud.conf
    fi
    sysctl -q -p /etc/sysctl.d/99-kvmcloud.conf 2>/dev/null || true
    if ! grep -qE 'vmx|svm' /proc/cpuinfo; then
        warn "未检测到硬件虚拟化（vmx/svm），KVM 将不可用（允许嵌套虚拟化场景）"
    fi
}

# ---------------- 数据库自动开通（all-in-one / control 免手配） ----------------
provision_database() {
    [[ -n "${DATABASE_URL:-}" ]] && return 0
    command -v pg_isready >/dev/null || command -v psql >/dev/null || \
        die "未检测到本地 PostgreSQL 且未提供 DATABASE_URL；请导出 DATABASE_URL 或去掉 --no-deps 重试"
    local i
    for i in 1 2 3 4 5 6 7 8 9 10; do pg_isready -h 127.0.0.1 -q && break; sleep 1; done
    [[ -z "$DB_PASSWORD" ]] && DB_PASSWORD="$(head -c 24 /dev/urandom | base64 | tr -dc 'a-zA-Z0-9' | head -c 24)"
    [[ "$DB_PASSWORD" =~ ^[A-Za-z0-9._~-]{16,128}$ ]] ||
        die "数据库口令必须为 16-128 位 URL 安全字符（字母、数字、. _ ~ -）"
    if ! sudo -u postgres psql -tAc "SELECT 1 FROM pg_roles WHERE rolname='kvmcloud'" 2>/dev/null | grep -q 1; then
        sudo -u postgres psql -qc "CREATE ROLE kvmcloud LOGIN PASSWORD '${DB_PASSWORD}' CREATEDB CREATEROLE" >/dev/null
    else
        # 重跑幂等：角色已存在时同步口令，保证 DATABASE_URL 与实际口令一致
        sudo -u postgres psql -qc "ALTER ROLE kvmcloud WITH PASSWORD '${DB_PASSWORD}'" >/dev/null
    fi
    if ! sudo -u postgres psql -tAc "SELECT 1 FROM pg_database WHERE datname='kvmcloud'" 2>/dev/null | grep -q 1; then
        sudo -u postgres createdb -O kvmcloud kvmcloud
    fi
    # 本机 TCP 口令认证：默认 pg_hba 通常已含 scram；显式置顶一条确保万无一失
    local pghba
    pghba="$(sudo -u postgres psql -tAc 'SHOW hba_file;' 2>/dev/null | head -1 || true)"
    if [[ -n "$pghba" && -f "$pghba" ]] && ! grep -q "^host kvmcloud kvmcloud" "$pghba"; then
        cp -n "$pghba" "${pghba}.kvmcloud.bak" 2>/dev/null || true
        sed -i "1i host kvmcloud kvmcloud 127.0.0.1/32 scram-sha-256" "$pghba"
        sudo -u postgres psql -qc "SELECT pg_reload_conf()" >/dev/null
    fi
    DATABASE_URL="postgres://kvmcloud:${DB_PASSWORD}@127.0.0.1:5432/kvmcloud?sslmode=disable"
    info "已自动开通数据库 kvmcloud（口令存于 /etc/cloud/control.env，0600）"
}

# ---------------- 二进制下载（双通道 + sha256 校验 + 回退） ----------------
release_asset_url() { # $1=name $2=channel → 固定 https 主机 + 已校验版本号
    case "$2" in
        github) echo "https://github.com/yuntianojo/kvmcloud/releases/download/${VERSION}/kvmcloud-${1}_linux_${ARCH}.tar.gz" ;;
        cdn)    echo "https://cdn.kvm.mianyun.cloud/dist/${VERSION}/kvmcloud-${1}_linux_${ARCH}.tar.gz" ;;
        *)      echo "https://gitee.com/yuntianojo/kvmcloud/releases/download/${VERSION}/kvmcloud-${1}_linux_${ARCH}.tar.gz" ;;
    esac
}

# 通道回退顺序：首选通道之后依次尝试其余通道（全部通道都会被试到）。
# 历史实现把备用通道硬编码成 github——而 GitHub 账号已封禁，
# `--mirror cdn` 一旦缺版本就变成"双通道全灭"，海外安装直接失败。
fallback_channels() {
    local order=() ch
    case "$CHANNEL" in
        cdn)    order=(cdn gitee github) ;;
        github) order=(github cdn gitee) ;;
        *)      order=(gitee cdn github) ;;
    esac
    for ch in "${order[@]}"; do
        echo "$ch"
    done
}

verify_checksum() { # $1=发行资产名 $2=tarball本地路径 $3=通道
    # 资产名（查清单）与本地路径（算哈希）必须分开传：
    #   - /tmp 临时包名带版本号（kvmcloud-control-v0.6.0.tar.gz），basename 匹配不上清单；
    #   - 清单条目无版本号（kvmcloud-control_linux_amd64.tar.gz），推导路径会双重前缀。
    local fname="$1" tarball="$2" channel="$3"
    # 清单落盘用 mktemp（0700），不用 /tmp 固定名——固定名可被预置/覆盖。
    local sums root
    sums="$(mktemp)" || die "无法创建临时文件"
    trap 'rm -f "'"$sums"'"' RETURN
    local url
    case "$channel" in
        github) url="https://github.com/yuntianojo/kvmcloud/releases/download/${VERSION}/checksums.txt" ;;
        cdn)    url="https://cdn.kvm.mianyun.cloud/dist/${VERSION}/checksums.txt" ;;
        *)      url="https://gitee.com/yuntianojo/kvmcloud/releases/download/${VERSION}/checksums.txt" ;;
    esac
    local got=false
    if fetch "$url" "$sums"; then
        got=true
    elif [[ "$channel" == "cdn" ]]; then
        # CDN 的版本目录清单可能缺失（同步滞后于 Gitee 发版）：
        # 站点根清单覆盖所有已同步版本，条目形如 "dist/<版本>/<资产>"，
        # 过滤出本版本后仍走同一套 sha256 校验（不降级为"跳过校验"）。
        local root
        root="$(mktemp)" || die "无法创建临时文件"
        if fetch "https://cdn.kvm.mianyun.cloud/checksums.txt" "$root" \
            && grep -E "[[:space:]]dist/${VERSION}/${fname}\$" "$root" > "$sums" \
            && [[ -s "$sums" ]]; then
            got=true
            info "版本目录清单缺失，改用 CDN 站点根清单校验"
        fi
        rm -f "$root"
    fi
    # fail-closed（C-05）：清单拿不到 = 拒绝安装。
    # 历史实现打印一句 warn 后 return 0 继续 tar 解包 —— 而"让清单拿不到"
    # 恰恰是供应链攻击最容易做到的一步，等于校验形同虚设。
    if ! $got; then
        die "无法获取 ${VERSION} 的 checksums.txt，拒绝安装（离线安装请用 --local-pkg + --local-sha256）"
    fi
    # Gitee 附件存储会给每个附件前面插入 "\r\n"（实测 v1.1.0：包与清单都多 2 字节，
    # 剥掉后与本地字节完全一致）。不处理的话 sha256 必然不符 → 默认 gitee 通道
    # 的安装全部 fail-closed 失败。这里在**校验前**剥掉，且仅限 gitee 通道；
    # CDN/GitHub 渠道不做任何字节改动（各自本来就干净）。
    if [[ "$channel" == "gitee" ]]; then
        strip_gitee_asset_padding "$sums"
        strip_gitee_asset_padding "$tarball"
    fi
    # 内容形态防御（Gitee 新附件传播延迟/错误页场景）：不像清单即拒装。
    if ! grep -qE '^[0-9a-f]{64}[[:space:]]' "$sums"; then
        die "checksums.txt 内容异常（不是有效清单），拒绝安装"
    fi
    local expected
    # 条目形态有两种：`<hash>  <资产名>`（版本目录/发行页清单）与
    # `<hash>  dist/<版本>/<资产名>`（CDN 站点根清单）。两者都要能取到哈希，
    # 否则根清单回退会把"有该资产"误判成"缺条目"而 fail-closed 拒装。
    expected="$(grep -E "[[:space:]](dist/[^[:space:]]*/)?${fname}\$" "$sums" | awk '{print $1}' | head -1)"
    [[ -n "$expected" ]] || die "checksums.txt 缺少 ${fname} 条目（发行包与清单不一致），拒绝安装"
    local actual
    actual="$(sha256sum "$tarball" | awk '{print $1}')"
    [[ "$actual" == "$expected" ]] || die "二进制 sha256 校验失败：${fname}"
    info "sha256 校验通过"
}

# strip_gitee_asset_padding 去掉 Gitee 附件前缀的 CRLF。
#
# Gitee 的附件存储会给每个附件前面插入 "\r\n"（实测 v1.1.0：tarball 与
# checksums.txt 都多 2 字节，剥掉后与本地 sha256 完全一致）。
#
# 实现注意：不能用 `[[ "$(head -c 2 f)" == "$'\r\n'" ]]` —— 命令替换会
# 吃掉尾部换行，比较永远不成立（第一版就是这么错的，剥离静默无效）。
# 用 od 把前两字节转成十六进制再比。
#
# 只剥这一个固定前缀；剥离后若仍不匹配，verify_checksum 照旧 fail-closed。
strip_gitee_asset_padding() {
    local f="$1"
    [[ -f "$f" ]] || return 0
    local head2
    head2="$(head -c 2 "$f" | od -An -tx1 | tr -d ' \n')"
    if [[ "$head2" == "0d0a" ]]; then
        local tmpf
        tmpf="$(mktemp)" || return 0
        if tail -c +3 "$f" > "$tmpf"; then
            mv -f "$tmpf" "$f"
        else
            rm -f "$tmpf"
        fi
    fi
    return 0
}

fetch_binary() {
    local name="$1"
    [[ "$ARCH" != "unsupported" ]] || die "不支持的 CPU 架构：$(uname -m)（发布含 amd64/arm64）"
    # 工作目录：mktemp -d（0700），不再使用 /tmp 固定文件名。
    local workdir tmp ch
    workdir="$(mktemp -d)" || die "无法创建临时目录"
    trap 'rm -rf "'"$workdir"'"' EXIT
    tmp="$workdir/kvmcloud-${name}-${VERSION}.tar.gz"

    validate_tarball() {
        local archive="$1" expected="$2"
        local listing
        # Validate every member before extraction.  GNU tar's
        # --no-same-owner/--no-same-permissions do not prevent absolute paths
        # or parent-directory traversal.
        listing="$(tar -tzf "$archive")" ||
            die "发行包无法读取，拒绝解包：$archive"
        if grep -Eq '(^/|(^|/)\.\.(/|$))' <<<"$listing"; then
            die "发行包包含非法路径成员，拒绝解包：$archive"
        fi
        [[ "$(grep -Fxc "$expected" <<<"$listing")" == 1 ]] ||
            die "发行包缺少预期二进制：$expected"
    }

    install_tar_binary() {
        local archive="$1" expected="$2" extracted="$workdir/$expected" staged magic
        validate_tarball "$archive" "$expected"
        # Extract only the named entry as data into the private work directory.
        # This avoids honoring archive paths, links, ownership, or permissions.
        tar -xOzf "$archive" "$expected" >"$extracted" ||
            die "无法从发行包提取二进制：$expected"
        magic="$(od -An -tx1 -N4 "$extracted" | tr -d ' \n')"
        [[ "$magic" == "7f454c46" ]] || die "发行包目标不是 ELF 二进制：$expected"
        staged="$(mktemp "/usr/local/bin/.kvmcloud-${name}.XXXXXX")" || die "无法创建二进制暂存文件"
        if ! cp -- "$extracted" "$staged"; then
            rm -f -- "$staged"
            die "无法暂存二进制：$expected"
        fi
        chmod 0755 "$staged"
        mv -f -- "$staged" "/usr/local/bin/kvmcloud-${name}"
    }

    # 离线安装：必须显式 --local-pkg 指定包 + --local-sha256 指定摘要。
    # 历史实现会无条件信任 /tmp/kvmcloud-<name>-<version>.tar.gz：
    # /tmp 是 1777，文件名可预测，任何本地低权用户预先放置同名包即可在
    # 管理员重装时以 root 执行恶意二进制（C-04 本地提权）。
    if [[ -n "$LOCAL_PKG" ]]; then
        [[ -f "$LOCAL_PKG" ]] || die "本地包不存在：$LOCAL_PKG"
        [[ -n "$LOCAL_SHA256" ]] || die "使用 --local-pkg 必须同时提供 --local-sha256（离线包同样要校验）"
        [[ "$LOCAL_SHA256" =~ ^[0-9a-f]{64}$ ]] || die "--local-sha256 必须是 64 位小写十六进制"
        # Hash and extract the same private copy. Reopening the caller-controlled
        # path after hashing would permit replacement between verification/use.
        local local_archive="$workdir/local-package.tar.gz"
        cp -- "$LOCAL_PKG" "$local_archive" || die "无法复制本地包到私有临时目录"
        local actual
        actual="$(sha256sum "$local_archive" | awk '{print $1}')"
        [[ "$actual" == "$LOCAL_SHA256" ]] || die "本地包 sha256 校验失败：$LOCAL_PKG"
        info "本地包 sha256 校验通过"
        install_tar_binary "$local_archive" "kvmcloud-${name}"
        rm -rf -- "$workdir"
        trap - EXIT
        return 0
    fi

    for ch in $(fallback_channels); do
        info "下载 kvmcloud-${name}（${ch}）"
        if fetch "$(release_asset_url "$name" "$ch")" "$tmp" \
            && verify_checksum "kvmcloud-${name}_linux_${ARCH}.tar.gz" "$tmp" "$ch" \
            && install_tar_binary "$tmp" "kvmcloud-${name}"; then
            rm -rf -- "$workdir"
            trap - EXIT
            return 0
        fi
        rm -f "$tmp"
        warn "通道 ${ch} 不可用，尝试下一个通道"
    done
    die "二进制下载失败（gitee/cdn/github 均不可达）。备选：--local-pkg 指定本地包，或 --mirror 指定通道"
}

# ---------------- 内联配置与 systemd 单元（独立执行无仓库依赖） ----------------
pick_http_port() {
    # HTTP is loopback-only; remote console and Agent traffic must use HTTPS.
    local addr=""
    if [[ -n "${CONTROL_HTTP_ADDR:-}" ]]; then
        addr="$CONTROL_HTTP_ADDR"
    elif [[ -n "${KC_HTTP_PORT:-}" ]]; then
        addr="127.0.0.1:${KC_HTTP_PORT}"
    elif [[ -f /etc/cloud/control.env ]] && grep -q '^CONTROL_HTTP_ADDR=' /etc/cloud/control.env; then
        addr="$(grep '^CONTROL_HTTP_ADDR=' /etc/cloud/control.env | head -1 | cut -d= -f2)"
    else
        addr="127.0.0.1:$((20000 + RANDOM % 9001))"
    fi
    # Migrate prior wildcard-only forms to loopback; reject all other interfaces.
    if [[ "$addr" =~ ^:([0-9]+)$ ]]; then addr="127.0.0.1:${BASH_REMATCH[1]}"; fi
    if [[ ! "$addr" =~ ^(127\.0\.0\.1|localhost|\[::1\]):[0-9]+$ ]]; then
        die "CONTROL_HTTP_ADDR 必须绑定 loopback（如 127.0.0.1:8080）；远程访问请配置 HTTPS"
    fi
    echo "$addr"
}

write_control_env() {
    mkdir -p /etc/cloud /var/log/cloud
    # 目录本身也收紧（默认 mkdir 是 0755，即使文件 0600，文件名与存在性仍可枚举）。
    chmod 0700 /etc/cloud 2>/dev/null || true
    local console_token admin_password
    # 控制台令牌：与 provision_database 的口令生成同源同形（0600 env 内）。
    console_token="$(head -c 24 /dev/urandom | base64 | tr -dc 'a-zA-Z0-9' | head -c 48)"
    # 初始管理员密码（v0.6.0 登录体系）：主控启动时惰性建号 admin。
    # 升级场景不覆盖已有密码（env 已存在时保留原值，见 pick_http_port 同模式）。
    admin_password="$(head -c 24 /dev/urandom | base64 | tr -dc 'a-zA-Z0-9' | head -c 16)"
    if [[ -f /etc/cloud/control.env ]] && grep -q '^ADMIN_PASSWORD=' /etc/cloud/control.env; then
        admin_password="$(grep '^ADMIN_PASSWORD=' /etc/cloud/control.env | head -1 | cut -d= -f2-)"
    fi
    local dsn_re='^postgres(ql)?://[^[:space:]]+$' backslash=$'\\' double_quote='"' single_quote="'"
    [[ "${DATABASE_URL:-}" =~ $dsn_re ]] &&
        [[ "$DATABASE_URL" != *"$backslash"* && "$DATABASE_URL" != *"$double_quote"* &&
           "$DATABASE_URL" != *"$single_quote"* ]] ||
        die "DATABASE_URL 必须是单行 PostgreSQL URI（特殊字符需 URL 编码）"
    [[ "${CONTROL_JOIN_TOKEN:-}" =~ ^[A-Za-z0-9._~+/=-]{1,512}$ ]] ||
        die "CONTROL_JOIN_TOKEN 格式非法"
    [[ "$admin_password" =~ ^[A-Za-z0-9._~!@%+=:-]{8,128}$ ]] ||
        die "ADMIN_PASSWORD 必须为 8-128 位安全字符"
    local http_addr; http_addr="$(pick_http_port)"
    write_private_file /etc/cloud/control.env <<EOF
# kvmcloud-control 配置（0600；由安装器生成，含凭据勿提交）
DATABASE_URL=${DATABASE_URL}
CONTROL_JOIN_TOKEN=${CONTROL_JOIN_TOKEN}
CONTROL_JOIN_TOKEN_TTL_HOURS=
CONTROL_JOIN_TOKEN_SINGLE_USE=false
# 控制台随机端口（防扫描；改回 :8080 亦可）与隐身入口：
# 入口路径自动生成并持久化在 /var/lib/kvmcloud/control-ui-path（cat 查看）。
CONTROL_HTTP_ADDR=${http_addr}
CONTROL_GRPC_ADDR=:9443
# 控制台登录（v0.6.0）：初始管理员账号/密码，主控首次启动时自动建号；
# 修改密码用：kvmcloud-control passwd <用户名> <新密码>（旧会话全体失效）。
ADMIN_USERNAME=admin
ADMIN_PASSWORD=${admin_password}
# HTTP 只监听 loopback；远程控制台及 Agent 必须走 HTTPS。
# 证书可用 env 配置，或经本机/SSH 隧道访问控制台后上传；gRPC 远端复用同一证书。
#CONTROL_TLS_CERT=/etc/cloud/tls/panel.example.com.fullchain.pem
#CONTROL_TLS_KEY=/etc/cloud/tls/panel.example.com.key
#CONTROL_HTTPS_ADDR=:443
OVERCOMMIT_ALERT_THRESHOLD=0.90
DISK_FULL_PROTECT_THRESHOLD=0.95
MONITOR_INTERVAL=10s
NODE_STALE_AFTER=90s
NODE_WATCHDOG_INTERVAL=30s
# 控制台静态令牌（v0.6.0 起 fallback/break-glass 用，日常用账号密码登录）
KVMCLOUD_CONSOLE_TOKEN=${console_token}
KVMCLOUD_CORE_MIGRATE=true
REDIS_URL=redis://127.0.0.1:6379
EOF
}

write_agent_env() { # $1=control_addr $2=join_token $3=control_http_url（可空）
    mkdir -p /etc/cloud /var/log/cloud /var/lib/kvmcloud
    [[ "$1" =~ ^(\[[0-9A-Fa-f:]+\]|[A-Za-z0-9.-]+):[0-9]{1,5}$ ]] || die "CONTROL_ADDR 必须是 host:port"
    # Local all-in-one uses loopback HTTP; remote nodes use a verified HTTPS URL.
    local http_line="" ca_line="" tls_name_line="" http_url="${CONTROL_HTTP_URL:-${KC_CONTROL_HTTP_URL:-}}"
    [[ -n "$3" || -n "$http_url" ]] && http_url="${http_url:-$3}"
    if [[ -n "$http_url" ]]; then
        if [[ ! "$http_url" =~ ^https://(\[[0-9A-Fa-f:]+\]|[A-Za-z0-9.-]+)(:[0-9]{1,5})?$ ]] &&
            [[ ! "$http_url" =~ ^http://(localhost|127\.0\.0\.1)(:[0-9]{1,5})?$ ]] &&
            [[ ! "$http_url" =~ ^http://\[::1\](:[0-9]{1,5})?$ ]]; then
            die "Agent 控制面 URL 必须为 HTTPS（loopback 可用 HTTP）"
        fi
        http_line="CONTROL_HTTP_ADDR=${http_url}"
    fi
    local ca_cert="${CONTROL_CA_CERT:-${KC_CONTROL_CA_CERT:-}}"
    if [[ -n "$ca_cert" ]]; then
        [[ "$ca_cert" =~ ^/[A-Za-z0-9._/-]+$ && -r "$ca_cert" ]] || die "私有 CA 文件必须是可读的安全绝对路径"
        ca_line="AGENT_TLS_CA_CERT=${ca_cert}"
    fi
    local tls_server_name="${CONTROL_TLS_SERVER_NAME:-${KC_CONTROL_TLS_SERVER_NAME:-}}"
    if [[ -n "$tls_server_name" ]]; then
        [[ "$tls_server_name" =~ ^[A-Za-z0-9.-]+$ ]] || die "TLS server name 格式非法"
        tls_name_line="AGENT_TLS_SERVER_NAME=${tls_server_name}"
    fi
    write_private_file /etc/cloud/agent.env <<EOF
# kvmcloud-agent 配置（0600；由安装器生成）
CONTROL_ADDR=$1
${http_line}
${ca_line}
${tls_name_line}
JOIN_TOKEN=$2
NODE_NAME=${NODE_NAME}
# 接入向导下发的 core 节点身份（可选；控制面按 hostname 关联，留空亦可）
NODE_ID=${NODE_ID}
CLUSTER_ID=${CLUSTER_ID}
CPU_RATIO=${CPU_RATIO}
MEM_RATIO=${MEM_RATIO}
DISK_RATIO=${DISK_RATIO}
BW_RATIO=${BW_RATIO}
AGENT_NIC=
AGENT_NIC_BANDWIDTH_KBPS=0
HEARTBEAT_INTERVAL=15s
PROVISION_INTERVAL=10s
AGENT_DATA_DIR=/var/lib/kvmcloud
#AGENT_BASE_IMAGE=/var/lib/kvmcloud/images/base.qcow2
AGENT_BRIDGE=virbr0
MEM_BALLOON_ENABLED=false
KSM_ENABLED=false
EOF
}

# control_http_url 本机控制面的 HTTP 基址（从 control.env 读取端口）。
control_http_url() {
    local port addr
    if [[ -f /etc/cloud/control.env ]] && grep -q '^CONTROL_HTTP_ADDR=' /etc/cloud/control.env; then
        addr="$(grep '^CONTROL_HTTP_ADDR=' /etc/cloud/control.env | head -1 | cut -d= -f2)"
        port="${addr##*:}"
    fi
    [[ -n "$port" ]] || return 0
    echo "http://127.0.0.1:${port}"
}

write_systemd_units() {
    cat > /etc/systemd/system/cloud-control.service <<'EOF'
[Unit]
Description=KVM Cloud Control Plane (HTTP API + gRPC registry + monitor)
After=network-online.target postgresql.service
Wants=network-online.target
Before=cloud-agent.service

[Service]
Type=simple
User=root
EnvironmentFile=/etc/cloud/control.env
ExecStart=/usr/local/bin/kvmcloud-control
Restart=on-failure
RestartSec=5
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
EOF
    cat > /etc/systemd/system/cloud-agent.service <<'EOF'
[Unit]
Description=KVM Cloud Compute Agent (register/heartbeat/QoS/provision)
After=network-online.target libvirtd.service cloud-control.service
Wants=network-online.target
Requires=libvirtd.service

[Service]
Type=simple
User=root
EnvironmentFile=/etc/cloud/agent.env
ExecStart=/usr/local/bin/kvmcloud-agent
Restart=always
RestartSec=5
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
EOF
    systemctl daemon-reload
}

primary_ip() {
    hostname -I 2>/dev/null | awk '{print $1}' || echo "127.0.0.1"
}

mask_url() { # 摘要中隐藏数据库口令
    sed -E 's#//([^:]+):[^@]+@#//\1:***@#' <<<"$1"
}

# require_private_perms 确认凭据文件不对外开放（组/其他位必须为 0）。
# 写后自检：即使某条路径漏了 chmod，也不会把 0644 的凭据留在盘上。
require_private_perms() { # $1=path
    local p="$1" mode
    [[ -f "$p" ]] || return 0
    # 权限模型只在目标平台（Linux/GNU coreutils）上可靠；macOS 的 stat 语义不同、
    # Windows/NTFS 上 chmod 基本无效，这两种情况下不强制（本脚本目标平台是 Linux）。
    [[ "$(uname -s)" == "Linux" ]] || return 0
    mode="$(stat -c '%a' "$p" 2>/dev/null || echo "")"
    [[ -n "$mode" ]] || return 0
    case "$mode" in
        600|400) return 0 ;;
    esac
    chmod 0600 "$p" 2>/dev/null || true
    mode="$(stat -c '%a' "$p" 2>/dev/null || echo "")"
    case "$mode" in
        600|400) return 0 ;;
    esac
    die "凭据文件权限无法收紧到 0600：$p（当前 ${mode:-unknown}）"
}

# write_private_file writes through a same-directory 0600 temporary file and
# atomically replaces the destination.  This avoids exposing an existing
# 0644 credential file while it is being rewritten during upgrades.
write_private_file() { # stdin -> $1
    local path="$1" dir tmp
    dir="${path%/*}"
    [[ "$dir" == "$path" ]] && dir="."
    mkdir -p -- "$dir"
    [[ ! -L "$dir" ]] || die "凭据目录不能是符号链接：$dir"
    chown root:root "$dir" && chmod 0700 "$dir" || die "无法保护凭据目录：$dir"
    tmp="$(mktemp "$dir/.kvmcloud-secret.XXXXXX")" || die "无法创建临时凭据文件：$path"
    chmod 0600 "$tmp"
    if ! cat >"$tmp"; then
        rm -f -- "$tmp"
        die "写入凭据文件失败：$path"
    fi
    mv -f -- "$tmp" "$path"
    require_private_perms "$path"
}

# ---------------- control 侧 ----------------
install_control() {
    [[ "$NO_DEPS" == false ]] && install_deps_control
    [[ -n "${DATABASE_URL:-}" ]] || provision_database
    [[ -n "${DATABASE_URL:-}" ]] || die "缺少 DATABASE_URL（--no-deps 模式必须外部提供）"
    fetch_binary "control"

    if [[ -z "${CONTROL_JOIN_TOKEN:-}" ]]; then
        CONTROL_JOIN_TOKEN="$(head -c 32 /dev/urandom | base64 | tr -dc 'a-zA-Z0-9' | head -c 40)"
        info "已生成注册令牌 /etc/cloud/join-token"
        printf '%s' "${CONTROL_JOIN_TOKEN}" | write_private_file /etc/cloud/join-token
    fi
    write_control_env
    write_systemd_units
    systemctl enable --now cloud-control
    sleep 2
    systemctl is-active --quiet cloud-control || { journalctl -u cloud-control --no-pager | tail -20; die "控制面启动失败"; }
    local http_addr; http_addr="$(grep '^CONTROL_HTTP_ADDR=' /etc/cloud/control.env | head -1 | cut -d= -f2)"
    HTTP_PORT="${http_addr##*:}"
    info "控制面就绪：HTTP ${HTTP_PORT:-8080}  gRPC :9443"
}

# ---------------- agent 侧（同机复用 / 分机独立） ----------------
install_agent_local() {
    [[ "$NO_DEPS" == false ]] && install_deps_agent
    fetch_binary "agent"
    write_agent_env "127.0.0.1:9443" "$(cat /etc/cloud/join-token)" "$(control_http_url)"
    write_systemd_units
    systemctl enable --now cloud-agent
    sleep 3
    systemctl is-active --quiet cloud-agent || { journalctl -u cloud-agent --no-pager | tail -20; die "Agent 启动失败"; }
    info "本机 Agent 已接入 127.0.0.1:9443"
}

install_agent_remote() {
    [[ "$NO_DEPS" == false ]] && install_deps_agent
    fetch_binary "agent"
    write_agent_env "${CONTROL_ADDR}" "${JOIN_TOKEN}"
    write_systemd_units
    systemctl enable --now cloud-agent
    sleep 3
    systemctl is-active --quiet cloud-agent || die "Agent 启动失败，检查 /var/log/cloud/agent.log"
    info "节点 ${NODE_NAME} 已接入主控 ${CONTROL_ADDR}"
}

# ---------------- 授权（v1.0.0） ----------------
# 安装主控时自动向授权站申请授权码，并把结果写入 /etc/cloud/license.env（0600）。
# 授权是"识别部署实例"用的软标记，不是功能开关：申请失败只告警，绝不阻塞安装。
AUTH_SITE="${KC_AUTH_SITE:-https://auth.kvm.mianyun.cloud}"

request_license() {
    local host version install_id body resp
    host="$(hostname 2>/dev/null || echo unknown)"
    version="${VERSION}"
    # install_id：本机一次性标识，用于运营侧区分同机重装
    install_id="$(cat /proc/sys/kernel/random/uuid 2>/dev/null || echo "${host}-$(date +%s)")"

    # 安装令牌：优先环境变量 KC_INSTALL_TOKEN；未配置时改用临时令牌
    # （授权站未设置 AUTHSITE_INSTALL_TOKEN 时不校验该字段，便于内网/自建场景）。
    local token="${KC_INSTALL_TOKEN:-public-install}"
    # 构造请求体（JSON 转义由 printf 保证：字段值均来自受控来源）
    body="$(printf '{"install_token":"%s","hostname":"%s","version":"%s","install_id":"%s"}' \
        "$token" "$host" "$version" "$install_id")"

    resp="$(curl -fsS --proto '=https' --max-time 20 \
        -H 'Content-Type: application/json' \
        -X POST "${AUTH_SITE}/api/install/issue" \
        --data-binary "$body" 2>/dev/null)" || return 1

    local code user pass
    code="$(printf '%s' "$resp" | sed -n 's/.*"code":"\([^"]*\)".*/\1/p')"
    user="$(printf '%s' "$resp" | sed -n 's/.*"username":"\([^"]*\)".*/\1/p')"
    pass="$(printf '%s' "$resp" | sed -n 's/.*"password":"\([^"]*\)".*/\1/p')"
    [[ -n "$code" && -n "$user" && -n "$pass" ]] || return 1

    umask 077
    cat > /etc/cloud/license.env <<EOF
# kvmcloud 授权信息（安装时自动申请；0600）
# 授权站：${AUTH_SITE}
LICENSE_CODE=${code}
LICENSE_USERNAME=${user}
LICENSE_PASSWORD=${pass}
LICENSE_PORTAL=${AUTH_SITE}/app/
LICENSE_ISSUED_AT=$(date -u +%Y-%m-%dT%H:%M:%SZ)
EOF
    chmod 600 /etc/cloud/license.env
    return 0
}

print_license_block() {
    [[ -f /etc/cloud/license.env ]] || return 0
    local code user portal
    code="$(grep '^LICENSE_CODE=' /etc/cloud/license.env | cut -d= -f2)"
    user="$(grep '^LICENSE_USERNAME=' /etc/cloud/license.env | cut -d= -f2)"
    portal="$(grep '^LICENSE_PORTAL=' /etc/cloud/license.env | cut -d= -f2)"
    [[ -n "$code" ]] || return 0
    echo "  授权码     : ${GREEN}${code}${NC}"
    echo "  授权账号   : ${user}（初始密码见 /etc/cloud/license.env，0600）"
    echo "  绑定账户   : ${portal}   首次登录后绑定账户名 / 改密 / 绑邮箱"
}

# ---------------- 安装摘要 ----------------
print_summary() {
    local ip; ip=$(primary_ip)
    local port="8080" ui_path=""
    if [[ -f /etc/cloud/control.env ]]; then
        local http_addr
        http_addr="$(grep '^CONTROL_HTTP_ADDR=' /etc/cloud/control.env | head -1 | cut -d= -f2)"
        [[ -n "$http_addr" ]] && port="${http_addr##*:}"
    fi
    [[ -z "$port" ]] && port="8080"
    [[ -f /var/lib/kvmcloud/control-ui-path ]] && \
        ui_path="$(cat /var/lib/kvmcloud/control-ui-path 2>/dev/null)"
    local base_url="http://127.0.0.1:${port}"
    [[ -n "$ui_path" ]] && base_url="${base_url}${ui_path}/"
    # 主控首次安装时申请授权码（失败只告警，不阻塞安装）
    if [[ "$ROLE" == "control" || "$ROLE" == "all-in-one" ]]; then
        if [[ ! -f /etc/cloud/license.env ]]; then
            if request_license; then
                info "已向授权站申请授权码（/etc/cloud/license.env）"
            else
                warn "授权码申请失败（不影响使用）：可稍后重跑安装器，或手动到 ${AUTH_SITE}/app/ 申请"
            fi
        fi
    fi
    echo
    echo "${CYAN}──────────────────────────────────────────────────────────${NC}"
    echo "${GREEN}  kvmcloud ${VERSION} · ${ROLE} 安装完成${NC}"
    echo "${CYAN}──────────────────────────────────────────────────────────${NC}"
    case "$ROLE" in
        control)
            echo "  控制台入口 : ${GREEN}${base_url}${NC}   （仅本机；远程请用 SSH 隧道或配置 HTTPS）"
            echo "  初始账号   : admin（密码见 /etc/cloud/control.env 的 ADMIN_PASSWORD）"
            [[ -n "$ui_path" ]] && echo "  入口找回   : cat /var/lib/kvmcloud/control-ui-path（隐身路径，/ 不再直接出面板）"
            echo "  健康检查   : curl http://127.0.0.1:${port}/healthz"
            echo "  gRPC 接入  : ${ip}:9443"
            echo "  远程节点   : 需先配置有效 TLS 证书，并使用证书域名接入；远端明文会被拒绝"
            echo "  数据库     : $(mask_url "${DATABASE_URL:-<沿用 control.env>}")"
            echo "  注册令牌   : /etc/cloud/join-token（节点接入用，0600）"
            echo "  添加节点   : curl -fsSL https://gitee.com/yuntianojo/kvmcloud/raw/main/install.sh -o /tmp/kc-agent.sh"
            echo "                 sudo bash /tmp/kc-agent.sh agent --control-addr CONTROL_TLS_DOMAIN:9443 --control-http-url https://CONTROL_TLS_DOMAIN --token-stdin"
            echo "  服务管理   : systemctl status cloud-control"
            print_license_block
            echo
            echo "  配置 HTTPS：${NC}先经 SSH 隧道访问本机控制台并上传证书，或设置"
            echo "    CONTROL_TLS_CERT / CONTROL_TLS_KEY；有效证书启用远程控制台和 Agent TLS。"
            ;;
        all-in-one)
            echo "  控制台入口 : ${GREEN}${base_url}${NC}   （仅本机；远程请用 SSH 隧道或配置 HTTPS）"
            echo "  初始账号   : admin（密码见 /etc/cloud/control.env 的 ADMIN_PASSWORD）"
            [[ -n "$ui_path" ]] && echo "  入口找回   : cat /var/lib/kvmcloud/control-ui-path（隐身路径，/ 不再直接出面板）"
            echo "  健康检查   : curl http://127.0.0.1:${port}/healthz"
            echo "  gRPC       : 127.0.0.1:9443（本机 Agent 已接入）"
            echo "  数据库     : $(mask_url "${DATABASE_URL:-<沿用 control.env>}")"
            echo "  注册令牌   : /etc/cloud/join-token（扩容新节点用）"
            echo "  下一步     : 1) /etc/cloud/agent.env 配置 AGENT_BASE_IMAGE 后重启 cloud-agent"
            echo "             2) 节点就绪检查：curl -s http://127.0.0.1:${port}/api/v1/nodes"
            echo "  服务管理   : systemctl status cloud-control cloud-agent"
            print_license_block
            echo
            echo "  ${YELLOW}远程访问：${NC}HTTP 与 gRPC 明文仅限本机；经 SSH 隧道上传有效 TLS 证书，"
            echo "    或配置 CONTROL_TLS_CERT/CONTROL_TLS_KEY。远端 Agent 使用证书域名和 HTTPS。"
            ;;
        agent)
            echo "  节点名     : ${NODE_NAME}"
            echo "  主控地址   : ${CONTROL_ADDR}"
            echo "  下一步     : 主控上 curl -s http://127.0.0.1:8080/api/v1/nodes 应可见本节点 online"
            echo "             （主控装了随机端口时把 8080 换成主控 control.env 里的端口）"
            echo "  建镜像     : /etc/cloud/agent.env 配置 AGENT_BASE_IMAGE（qcow2）后重启 cloud-agent"
            echo "  服务管理   : systemctl status cloud-agent"
            ;;
    esac
    echo "  下载通道   : ${CHANNEL}（${VERSION}，$(uname -m)）"
    echo "${CYAN}──────────────────────────────────────────────────────────${NC}"
    echo
}

# ---------------- 卸载 ----------------
do_uninstall() {
    local target="${UNINSTALL_TARGET:-all}"
    if [[ "$target" == "agent" || "$target" == "all" ]]; then
        systemctl disable --now cloud-agent 2>/dev/null || true
        rm -f /etc/systemd/system/cloud-agent.service /etc/cloud/agent.env /usr/local/bin/kvmcloud-agent
    fi
    if [[ "$target" == "control" || "$target" == "all" ]]; then
        systemctl disable --now cloud-control 2>/dev/null || true
        rm -f /etc/systemd/system/cloud-control.service /etc/cloud/control.env /usr/local/bin/kvmcloud-control
    fi
    systemctl daemon-reload
    info "卸载完成（target=${target}）。数据库未删除：如需清库请手动 drop database。"
}

# ---------------- 分发 ----------------
case "${ROLE}" in
    all-in-one)
        preflight_ports
        swap_mirrors
        install_control
        install_agent_local
        print_summary
        ;;
    control)
        preflight_ports
        swap_mirrors
        install_control
        print_summary
        ;;
    agent)
        [[ -n "${CONTROL_ADDR}" && -n "${JOIN_TOKEN}" ]] || die "agent 模式需 --control-addr 和 --token-stdin"
        swap_mirrors
        install_agent_remote
        print_summary
        ;;
    deps)
        swap_mirrors
        install_deps_control
        install_deps_agent
        info "系统依赖安装完成"
        ;;
    uninstall) do_uninstall ;;
    *)         usage; exit 1 ;;
esac
