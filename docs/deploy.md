# kvmcloud 部署指南

四种使用路径：**单机全栈**（开发/体验/小规模生产）、**主控+多节点**（生产集群）、
**单节点接入已有主控**（扩容）、**源码部署**。

> 通用端口规划：HTTP 8080（仅 loopback）/ HTTPS 443 / gRPC TLS 9443 / PostgreSQL 5432 / Redis 6379 / NATS 4222。
> Agent 不监听端口（主动连主控）。

---

## 0. 准备：获取二进制

方式 A —— Release 包（推荐）：

```bash
# 从 GitHub Releases 下载 kvmcloud-control 与 kvmcloud-agent
# 或 make release 生成本地发行包（goreleaser）
```

方式 B —— 源码编译：

```bash
git clone https://gitee.com/yuntianojo/kvmcloud.git kvmcloud
cd kvmcloud && make build
# 产物：bin/kvmcloud-control  bin/kvmcloud-agent
```

---

## 1. 单机全栈（all-in-one）

```bash
export DATABASE_URL="postgres://kvmcloud:<密码>@127.0.0.1:5432/kvmcloud"
sudo -E ./install.sh all-in-one
```

安装器行为：

1. 装 PostgreSQL/Redis（**只装一份**），启动 `cloud-control`；
2. 自动生成注册令牌 `/etc/cloud/join-token`（0600）；
3. 装 KVM/libvirt，Agent 以 `CONTROL_ADDR=127.0.0.1:9443` 接入（不经外部网络）；
4. systemd 顺序：`cloud-agent.service` `After=cloud-control.service`。

本机 all-in-one 的 HTTP 与 gRPC 明文仅绑定/接受 loopback。远程管理与远程 Agent
必须在控制面配置可被 Agent 信任的 TLS 证书后使用 HTTPS 和 gRPC TLS。

验证：

```bash
systemctl is-active cloud-control cloud-agent   # 均 active
curl -s http://127.0.0.1:8080/healthz           # {"status":"ok"...}
curl -s http://127.0.0.1:8080/api/v1/nodes      # 至少 1 个节点 online
```

---

## 2. 主控 + 多节点（生产推荐）

### 2.1 主控机

```bash
export DATABASE_URL="postgres://kvmcloud:<密码>@<db-host>:5432/kvmcloud"
export CONTROL_JOIN_TOKEN="<随机 40+ 位令牌>"   # 或让安装器生成
sudo -E ./install.sh control
# 安装器会打印/保存令牌：cat /etc/cloud/join-token
# 远程启用前，配置 CONTROL_TLS_CERT/CONTROL_TLS_KEY 并重启；或经 SSH 隧道打开
# 本机 HTTP 控制台上传证书。未配置有效证书时，远端 gRPC TLS 握手会失败。
```

节点安装令牌向导目前保持禁用。`POST /api/v1/nodes/install-token` 返回
`503 install_token_enrollment_unavailable`。当前 bootstrap 仍使用共享 JOIN_TOKEN：
新节点注册使用该令牌，已有节点重注册必须使用本节点 secret；`/agent/enroll` 仍允许
共享令牌为尚未签发 secret 的已登记节点首次签发，因此首次接入/迁移仍有抢先认领窗口。
不要把共享令牌长期发给不可信节点；该窗口需由未来按节点绑定的一次性迁移令牌彻底关闭。

后续实现时，公开接入地址需要在 `/etc/cloud/control.env` 中配置：

```ini
CONTROL_PUBLIC_GRPC_ADDR=control.example.com:9443
CONTROL_PUBLIC_HTTP_URL=https://control.example.com
```

gRPC 地址必须是有效的 `host:port`；HTTPS 地址必须是无路径、查询或片段的
`https://` origin。两者的主机名都必须能通过 Agent 的 TLS 证书校验（SAN 与
系统信任链匹配）。当前这些设置仅供后续接通注册协议使用。

可选令牌策略（`/etc/cloud/control.env`）：

```ini
CONTROL_JOIN_TOKEN_TTL_HOURS=24       # 有效期
CONTROL_JOIN_TOKEN_SINGLE_USE=false   # 进程内按节点限制；重启/多副本不构成持久单次令牌
```

### 2.2 每台计算节点

```bash
sudo ./install.sh agent \
  --control-addr control.example.com:9443 \
  --control-http-url https://control.example.com \
  --token-stdin \
  --node-name node-01 \
  --cpu-ratio 4 --mem-ratio 1.5 --disk-ratio 2 --bw-ratio 1
```

运行后在隐藏提示中输入 JOIN_TOKEN。也可从受控 stdin 管道传入；不要将令牌放进命令参数、
shell 历史或环境变量。安装器会先把令牌写入权限为 `0600` 的 Agent 环境文件；Agent 成功
签发并持久化节点 secret 后会从该文件移除 JOIN_TOKEN，后续注册和心跳只用逐节点 secret。
升级未 enroll 的存量节点时，需确保该节点已同步到 core 节点表，并重启新版 Agent 完成签发；
若签发未完成，已有节点的共享令牌注册会被拒绝，需检查控制面日志和 core 节点映射。

- agent 模式 **不安装 PG/Redis/NATS**，只装 KVM/libvirt/TC；
- 远程 `CONTROL_ADDR` 必须使用 TLS 证书 SAN 匹配的主机名/IP；默认使用系统 CA。
  私有 CA 可预先放到 Agent 主机并传入 `--control-ca-cert /etc/cloud/control-ca.pem`；
  仅当 gRPC 地址是 IP/别名而证书 SAN 使用另一个 DNS 名时，额外传
  `--control-tls-server-name control.example.com`。HTTP API 始终必须是 HTTPS；
- 注册幂等：同 `--node-name` 重装返回同一节点 ID；
- 验收：主控上 `GET /api/v1/nodes` 可见全部节点且 `status=online`。

---

## 3. 单节点接入已有主控

与 2.2 完全一致（节点零控制面依赖）：

```bash
sudo ./install.sh agent --control-addr control.example.com:9443 \
  --control-http-url https://control.example.com --token-stdin
```

安装器会通过隐藏提示读取 JOIN_TOKEN；不要把令牌作为命令行参数传递。

远程节点命令请使用控制面 TLS 证书域名，并配置 `--control-http-url https://域名`；
仅在该域名不是公有 CA 信任链时添加 `--control-ca-cert`。旧的远程明文 `http://`
与 gRPC insecure 连接会被拒绝，不再有回退路径。

已装环境跳过系统依赖：

```bash
sudo ./install.sh agent --control-addr control.example.com:9443 \
  --control-http-url https://control.example.com --token-stdin --no-deps
```

---

## 4. 源码直跑（开发）

```bash
# 1) 准备数据库
createdb kvmcloud

# 2) 控制面
export DATABASE_URL="postgres://postgres@127.0.0.1:5432/kvmcloud?sslmode=disable"
export CONTROL_JOIN_TOKEN="dev-token-123"
go run ./cmd/control

# 3) Agent（另一终端；无 KVM 的开发机可正常注册，libvirt 相关功能自动降级）
export CONTROL_ADDR="127.0.0.1:9443"
export JOIN_TOKEN="dev-token-123"
export NODE_NAME="dev-node"
go run ./cmd/agent
```

---

## 5. 放置 VM 与带宽语义

```bash
# 建共享池：100 Mbps
curl -X POST http://127.0.0.1:8080/api/v1/pools \
  -H 'Content-Type: application/json' \
  -d '{"tenant_name":"t1","name":"pool-a","total_capacity_kbps":100000}'

# 放置 VM（四维校验：cpu/mem/disk/bw 任一超限返回 409 overcommit_exceeded）
curl -X POST http://127.0.0.1:8080/api/v1/vms \
  -H 'Content-Type: application/json' \
  -d '{"tenant_name":"t1","name":"vm-1","flavor":"2c4g","vcpus":2,"mem_mb":4096,
       "disk_gb":40,"min_kbps":10000,"max_kbps":50000,
       "shared_pool_id":"<pool-id>"}'

# 借用（池余量足→granted；不足→抢占低优先级→仍不足→denied）
curl -X POST http://127.0.0.1:8080/api/v1/policies/<policy-id>/borrow \
  -H 'Content-Type: application/json' -d '{"requested_kbps":30000}'

# 回收借用
curl -X POST http://127.0.0.1:8080/api/v1/policies/<policy-id>/release

# 借用审计 / 水位告警
curl -s http://127.0.0.1:8080/api/v1/events
curl -s http://127.0.0.1:8080/api/v1/alerts

# 节点超开比调优（在线生效）
curl -X PUT http://127.0.0.1:8080/api/v1/nodes/<node-id>/ratios \
  -H 'Content-Type: application/json' \
  -d '{"cpu_overcommit_ratio":4,"mem_overcommit_ratio":1.5,
       "disk_overcommit_ratio":2,"bw_overcommit_ratio":1}'
```

---

## 6. 控制台与新架构 API（12 模块 + 镜像模块）

主控启动时自动装配新架构租户面（`internal/coreapi`）到 :8080，与 legacy 引擎共享端口。
**任一前置缺失自动降级 legacy-only（旧控制台功能不受影响）**，降级原因见主控日志：

| 前置 | 环境变量 | 说明 |
| --- | --- | --- |
| kvmcloud_core 基线 | `KVMCLOUD_CORE_MIGRATE=true`（默认）、`KVMCLOUD_CORE_DSN`（默认 DATABASE_URL） | 首次启动幂等应用 001→002→003（+004/005 增量补建）并种子平台租户/默认网络；迁移账号需 CREATEROLE（安装器已保证） |
| Redis | `REDIS_URL`（默认 `redis://127.0.0.1:6379`，`none` 显式关闭） | 登录限速、会话与带宽指标缓存 |
| 控制台鉴权 | `KVMCLOUD_CONSOLE_TOKEN`（安装器随机生成） | 新架构 API 的静态 Bearer；浏览器首次访问控制台时粘贴一次（存 localStorage） |
| 节点接入向导 | 暂不可用 | 短期安装令牌尚未接入注册/凭据签发；端点固定 fail-closed 返回 503，不会签发不可用凭据 |

### 控制台前端内嵌（v0.5.0 起）

前端产物（Vue3 + Vite 构建）**直接 embed 进主控二进制**（`go:embed web/dist`）：
安装主控即自带控制台，浏览器打开 `http://<主控IP>:8080/` 直接使用——无 nginx、无 CDN 依赖。

- 路由规则：`/api/*` / `/grpc*` 等业务前缀之外的 GET 返回静态资源；未命中的前端路由回退
  `index.html`（SPA fallback）；`/api/*` 未命中返回 JSON 404（不回 HTML）；
- `web/dist` 缺产物时仍可编译（`.placeholder` 占位），访问返回 JSON 404 提示——
  `make control` 已把 `frontend` 设为前置依赖，正常构建必有 UI；
- 历史 nginx 安装器（frontend-install.sh）继续可用，适合需要 CDN 分发/自定义静态层的部署。

### 控制台隐身入口（随机路径 + 随机端口）

控制台默认**不可扫描发现**：安装器生成随机 HTTP 端口（20000-29000），
HTTP 仅绑定 `127.0.0.1`；主控自动生成随机入口路径并持久化。入口形如
`http://127.0.0.1:24371/kc-9f8e2d1a/`。远程访问使用 HTTPS，或通过 SSH 本地端口转发。

| 项 | 行为 |
| --- | --- |
| 随机端口 | 安装器写入 `CONTROL_HTTP_ADDR=127.0.0.1:<随机>`（重装保留旧值；`KC_HTTP_PORT=8080` 固定；旧 `:<port>` 自动迁移到 loopback；非 loopback 值拒绝） |
| 随机路径 | `CONTROL_UI_PREFIX` 未配置时自动生成 `/kc-<8hex>`，持久化 `/var/lib/kvmcloud/control-ui-path`（0600，`cat` 找回；升级/重启不变） |
| 生效范围 | 仅前端 SPA：`/` 与任意 SPA 路由返回**通用 404**（与不存在路径无法区分）；正确前缀返回控制台 |
| 不受影响 | `/api/*`（Agent/控制台 API 照常）、`/healthz`、带 hash 的静态资源 `/assets/*`（前端零改动） |
| 关闭/自定义 | env 配 `CONTROL_UI_PREFIX=/my-segment`（单段字母数字-_，8-63 字符）或 `=off`（回到 `/` 直出）；非法值 fail-open 忽略 |
| 找回入口 | `cat /var/lib/kvmcloud/control-ui-path`；安装摘要打印完整入口 URL |

隐身路径仅是 UI 路由，不是安全边界。Agent/API 经 `/api/` 前缀，与 UI 前缀无关；
HTTP listener loopback 限制与该路径独立生效。

### 内置 HTTPS（TLS 证书）

主控内置 HTTPS 监听（`internal/tlsmgr`），同一证书也供远程 gRPC TLS 使用；
远端 Agent 校验证书链和主机名。证书两种来源，**互斥、部署配置优先**：

| 方式 | 配置 | 热生效 | 适用 |
| --- | --- | --- | --- |
| control.env | `CONTROL_TLS_CERT` / `CONTROL_TLS_KEY`（PEM 绝对路径）+ `CONTROL_HTTPS_ADDR`（默认 :443） | 外部 acme.sh 续期替换文件后热生效（无需重启） | 生产（脚本化签发管线） |
| 控制台上传 | 控制台 →「系统设置」→ 证书/私钥 PEM + 域名 | 保存即热生效 | 快速启用（无签发管线） |

- env 配置后控制台上传被拒（409 `tls_env_mode`），防止静默覆盖部署侧配置；
- 上传证书校验 fail-closed：cert/key 配对（`tls.X509KeyPair`）、证书域名与所填域名
  匹配（精确或单级通配 `*.example.com`）；失败返回 422（不含密钥材料）；
- 上传的证书持久化在主控数据目录 `$KVCLOUD_DATA_DIR/tls/`（0600，默认
  `/var/lib/kvmcloud/tls/`），重启自动恢复；私钥不入数据库、API 永不回显；
- 证书状态（模式/域名/签发者/有效期/剩余天数）：`GET /api/v1/settings/tls`
  （scope `settings:read`）；上传：`PUT /api/v1/settings/tls`（scope `settings:write`）；
- HTTP 始终只监听 loopback；`:443` 与远程 gRPC listener 在证书未就绪时拒绝 TLS 握手，
  不回退明文。gRPC 只在 loopback 接受明文，以兼容同机 all-in-one Agent。
- 初次上传证书可通过 SSH tunnel 转发 `127.0.0.1:<CONTROL_HTTP_ADDR端口>`，再访问控制台
  设置页；不要通过公网 HTTP 上传私钥。
- 远程 Agent 的公有 CA 证书无需额外配置；私有 CA 以只包含 CA 证书的 PEM 文件通过
  `--control-ca-cert` 提供。不要设置跳过证书验证的选项，客户端不提供此类回退。

**acme.sh 示例（DNS 验证签发 + 自动续期，续期后热生效）**：

```bash
mkdir -p /etc/cloud/tls
acme.sh --issue --dns dns_cf -d panel.example.com
acme.sh --install-cert -d panel.example.com \
  --fullchain-file /etc/cloud/tls/panel.example.com.fullchain.pem \
  --key-file      /etc/cloud/tls/panel.example.com.key \
  --reloadcmd     "kill -HUP \$(pgrep -f kvmcloud-control)"
# control.env 配置 CONTROL_TLS_CERT=/etc/cloud/tls/panel.example.com.fullchain.pem
#             CONTROL_TLS_KEY=/etc/cloud/tls/panel.example.com.key 后重启一次即可；
# 之后每次续期 acme.sh 会自动发 SIGHUP，证书热生效（无需重启）。
```

### 控制台页面（web/，14 个）

仪表盘（新架构聚合）/ 虚拟机（创建：本地镜像或远端按需拉取 202+任务轮询；行内变配/迁移/回收站/带宽调整）/
镜像市场（源 CRUD/同步、远端多选拉取、本地 pull_state 七态轮询）/ 云盘快照 / 安全组（绑定=全量替换）/
端口转发 / 流量包（购买+余量）/ 节点（接入向导：安装命令+复制+Token 倒计时）/ 带宽策略（+VM 指标图）/
共享池 / 任务中心 / 审计日志（keyset 分页）/ 水位告警 / 系统设置（TLS 证书上传与热生效）。

### 控制台安装（frontend-install.sh）

前端用独立安装器（两步式：下载后执行；nginx 未装则自动装；包从发行通道下载并按
`checksums.txt` 做 sha256 校验，**fail-closed**）：

```bash
curl -fsSL https://cdn.kvm.mianyun.cloud/frontend-install.sh -o /tmp/kc-web.sh \
  && sudo bash /tmp/kc-web.sh
```

- 落地 `/var/www/kvmcloud`，站点配置 `/etc/nginx/sites-available/kvmcloud.conf`
  （静态托管 + `/api/` 反代 `--api-addr`，默认 `http://127.0.0.1:8080`；SPA 路由回退 index.html）；
- 自动处理 `default_server` 冲突（已有其它 default 站点时改用 server_name 匹配并告警）、
  Debian/RHEL 站点目录差异；只清理发行版示例站与历史遗留同名 vhost，用户自建站点不动；
- 验活输出 index/SPA/API 状态码；API 为 502 时提示先装主控（all-in-one/control）；
- 重新执行脚本即覆盖升级；断网环境可预先把 `web-dist.tar.gz` 放到目标机
  `/tmp/kvmcloud-web-<版本>.tar.gz`，脚本优先使用本地包；
- 下载通道：默认 CDN（`cdn.kvm.mianyun.cloud`），`--mirror gitee|github` 切换，
  `--version` / `KC_VERSION` 指定版本（默认脚本内置的当前发行版）。

开发态仍是 `npm run dev`（5173 代理 8080）；本地打包 `npm run build` +
`tar -czf web-dist.tar.gz -C dist .`。

### 对接模块行为（计费/客户区）

- **暂停/解除暂停**：仅计费层暂停（Cron 正常流转），core API 不参与，上游跳过并提示——
  回收站（recycling，7 天 purge）是删除语义，禁止当暂停用。
- **客户区按钮**：按 `GET /vms` 列表项 / `GET /vms/{id}` 详情返回的 `capabilities`
  自动隐藏（power/reset_password/reinstall/resize/migrate/bandwidth/delete/restore）。
- **实例状态同步**：`GET /vms?ids=`（≤100）按已知 ID 精确批查；走列表时固定最近
  200 条（`limit` 上限 500），列表外实例标记 unknown，不误判删除。
- **电源**：`POST /vms/{id}/actions/{start|stop|reboot}?hard=`；202 时 VM 状态不变，
  由 Agent qemu 状态回报收敛（回报通道落地前以 `desired_version` 标记意图）。
- **重置密码**：`POST /vms/{id}/reset-password`（仅 running）——新口令响应一次性
  展示；**创建请求禁止携带 password/SSH 凭据**（未知字段直接 400），初始凭据由
  客户在来宾系统交付或用 `ssh_public_keys`（公钥非机密，Cloud-Init 注入）。
- **重装**：`POST /vms/{id}/reinstall`（仅 stopped，保留 IP 与账本）。
- **回收站**：DELETE → recycling（任务 `vm.recycle`）；保留期内 `POST
  /vms/{id}/restore` 回退到删除前状态（缺省 stopped）。
- **任务保留期**：建议 ≥30 天（TASK_RETENTION_DAYS，清理 worker 后续版本）；
  任务查询 `GET /tasks?vm_id=` 按实例对账。

### 验收清单（Linux 主控）

1. 主控日志出现 `kvmcloud_core baseline ready` 与 `core api mounted`；
2. 浏览器打开控制台 → 粘贴 `grep KVMCLOUD_CONSOLE_TOKEN /etc/cloud/control.env` 的值 → 进入；
3. 镜像市场添加 custom 源（域名白名单）→ 同步 → 任务 succeeded → 远端列表出现 → 勾选拉取 → 本地镜像
   pending→…→available；
4. 虚拟机页创建（远端镜像模式）→ 202 + `image_pull_required` → 任务进度 → 实例列表出现；
5. 行内「删除」→ 状态 recycling（回收站）→ 任务中心可见 `vm.recycle`；
6. 审计页出现对应 `vms.create` / `image.pull` 等记录；
7. `POST /api/v1/nodes/install-token` 返回 `503 install_token_enrollment_unavailable`，确认未签发未接通的节点凭据。

### 预置第三方镜像源

新装部署随迁移自动写入 10 个平台级镜像源（所有租户可见，均为**第三方站点，与本平台无关**）。
镜像源页显示已收录的镜像数与其中带 SHA-256 的数量。校验值由源站提供，下载时由节点核对。

| 名称 | 类型 | 站点 | 说明 |
| --- | --- | --- | --- |
| ubuntu-cloud-24.04 | overseas | Canonical 官方 | Ubuntu 24.04 LTS 云镜像，x86_64 / ARM64 |
| rocky-cloud-9 | overseas | Rocky Linux 官方 | Rocky Linux 9 云镜像，x86_64，包含 GenericCloud QCOW2 |
| aliyun-ubuntu-releases | domestic | 阿里云开源镜像站 | Ubuntu 发行版 ISO（国内直连） |
| tuna-ubuntu-releases | domestic | 清华 TUNA 镜像站 | Ubuntu 发行版 ISO |
| ustc-ubuntu-releases | domestic | 中科大开源镜像站 | Ubuntu 发行版 ISO |
| huawei-ubuntu-releases | domestic | 华为云开源镜像站 | Ubuntu 发行版 ISO |
| tencent-ubuntu-releases | domestic | 腾讯云开源镜像站 | Ubuntu 发行版 ISO |
| ubuntu-official-releases | overseas | Ubuntu/Canonical 官方 | Ubuntu 发行版 ISO |
| microsoft-eval-windows | overseas | 微软官方评估中心 | Windows/Server 评估版；动态页面，目录同步可能为空，直链需运维登记 |
| nju-ubuntu-releases | domestic | 南京大学开源镜像站 | Ubuntu 发行版 ISO（备用，优先级最低） |

升级时，迁移 `023_image_sources.sql` 仅在原有 8 个预置源中至少保留一个时，一次性补入两个云镜像源。
不会覆盖同名平台源，后续执行不会恢复已删除的源或重置启停状态。升级不自动下载或同步镜像。
在“镜像市场 → 镜像源”勾选并批量同步，或单独同步一个已启用的源。同步支持同目录 `SHA256SUMS` 和
`CHECKSUM` 等清单；缺少有效校验值的镜像不可下载。自建源目录必须使用 HTTPS，域名白名单需包含目录主机。

已知边界：VM 带宽指标图依赖 Agent 指标上报管道（本版本接口与图表就绪、数据为空态）；
端口转发的公网 IP 需运维在 `public_ips` 登记；钱包充值接口待后续版本（购买前需余额）；
IP 获取已闭环——开通事务内声明式 IPAM 分配私网地址（默认网络 192.168.124.0/24，
`GET /vms/{id}/addresses` 聚合私网与公网转发视角），与 guest 内 DHCP 实际分配的
对齐校正通道（virsh domifaddr 回报）为后续版本。

---

## 7. 本体自动更新

`kvmcloud-control` 与 `kvmcloud-agent` 内置自更新（`internal/updater`），默认开启：

```bash
# /etc/cloud/control.env / /etc/cloud/agent.env（0600）
KC_AUTO_UPDATE=auto        # auto=后台自更新 | check=仅检测告警 | off=关闭
KC_UPDATE_CHANNEL=auto     # auto=gitee 优先、失败回退 github | gitee | github
KC_UPDATE_INTERVAL=6h      # 检测间隔（下限 10m）
KC_UPDATE_JITTER=30m       # 首检随机延迟（防全节点雷群）
```

工作流程与安全约束：

1. **检测**：拉取发布通道 `releases/latest`（Gitee API / GitHub API），跳过
   draft/prerelease，tag 强校验（`vX.Y.Z`）；`dev` 本地构建不参与自动更新，禁止降级；
2. **校验下载**：仅允许固定 https 主机族（gitee.com / github.com /
   githubusercontent.com，重定向同样受白名单约束）；归档 SHA-256 与
   `checksums.txt` 比对；下载 ≤512MiB / 解压 ≤512MiB / 单请求 15s 硬上限；
3. **原子替换**：解压到二进制同目录（同文件系统保证 rename 原子性），旧版保留
   为 `.bak`，rename 原子替换；
4. **重启与健康探测**：`systemctl restart cloud-control|cloud-agent`（白名单执行器，
   仅 is-active/restart 可达，timeout 强杀兜底）；is-active 探测 ≈10s；
5. **回滚**：重启失败或服务未恢复 → 自动恢复 `.bak` 旧版并再次重启；
   同一 tag 连续失败 3 次熔断，等待下一个新版本。

注意：Agent 自更新发生在任务间隙之外不作特殊协调——建机任务具备幂等语义，
重启后自动恢复；如需精确窗口，将 `KC_AUTO_UPDATE=check` 并手工择机重启。

---

## 8. 发新版本清单（维护者）

1. `make build && make test`；`cd web && npm ci && npm run build`
   && `tar -czf web-dist.tar.gz -C dist .`；
2. 打 tag（`vX.Y.Z` 严格格式，CDN sync 会校验）并提交推送；
3. **Gitee Release 附件必须包含**：`kvmcloud-control_linux_amd64/arm64.tar.gz`、
   `kvmcloud-agent_linux_amd64/arm64.tar.gz`、`web-dist.tar.gz`、各安装器
   （`install.sh` / `install-overseas.sh` / `frontend-install.sh`）——
   **缺 `web-dist.tar.gz` 时 CDN 对该版本不发布前端包**（日志 WARN，安装器会报
   checksums 无条目）；
4. 德国分发站 `kvmcloud-cdn-sync` 定时同步（Gitee 拉取 → 落地 dist/<tag>/ →
   重算每版本 checksums → https 自检）；`web-dist.tar.gz` 不存在时其余资产照常同步。

---

## 9. 卸载

```bash
sudo ./uninstall.sh agent    # 仅计算节点
sudo ./uninstall.sh control  # 仅主控（不删数据库）
sudo ./uninstall.sh all      # 全部
```

---

## 10. 故障排查

| 现象 | 排查 |
| --- | --- |
| Agent 起不来 | `journalctl -u cloud-agent`；确认 `/etc/cloud/agent.env` 的 CONTROL_ADDR/JOIN_TOKEN |
| 注册 403 | 主控未配置 `CONTROL_JOIN_TOKEN` 或令牌过期/已一次性消耗 |
| 放置 409 overcommit_exceeded | 错误信息含维度名（cpu/mem/disk/bw），调超开比或换节点 |
| 借用 409 | 抢占后仍不足（`denied`），查看 `/api/v1/events` |
| 心跳断、节点 offline | 看门狗 90s 无心跳自动置 offline；恢复心跳自动回 online |
| 自更新未生效 | 确认版本非 `dev`（本地构建不更新）；`journalctl -u cloud-control \| -u cloud-agent` 查 `auto update` 日志；Gitee 不可达时确认 `KC_UPDATE_CHANNEL` |
| 前端安装器报 `checksums.txt 无 web-dist.tar.gz 条目` | 该版本 Release 缺 `web-dist.tar.gz` 附件（见 §8），补传后等 CDN sync；或 `--mirror gitee/github` 换通道 |
| 页面 200 但 `/api/*` 502 | 主控未运行：`systemctl status cloud-control`，或用 `--api-addr` 指向正确主控 |
| nginx -t 报 duplicate default server | 旧版安装器遗留双 vhost；新版已自动清理 `/etc/nginx/sites-enabled/kvmcloud`（无后缀），手工删一份即可 |
