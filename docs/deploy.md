# kvmcloud 部署指南

适用版本：[v1.2.0](https://github.com/ojoti/kvmcloud/releases/tag/v1.2.0) · [访问控制台](#访问控制台) · [预置镜像源](#预置第三方镜像源) · [故障排查](#10-故障排查)

四种使用路径：**单机全栈**（开发/体验/小规模生产）、**主控+多节点**（生产集群）、
**单节点接入已有主控**（扩容）、**源码部署**。

> 安装器默认将 HTTP 绑定到 `127.0.0.1` 的随机端口（20000–29000），源码直跑默认 `127.0.0.1:8080`。
> 远端 Agent 主动连接主控的 HTTPS 443 和 gRPC TLS 9443。数据库和 Redis 无需对公网开放。

---

## 0. 准备安装器

准备使用 systemd 的 Linux 主机（amd64 或 arm64）、`curl`、`sha256sum` 和管理员权限。计算节点应启用硬件虚拟化并可访问 `/dev/kvm`。以下命令在每台待安装的主机上各执行一次，使用新建的空目录：

```bash
base=https://github.com/ojoti/kvmcloud/releases/download/v1.2.0
curl -fsSL --proto '=https' "$base/install.sh" -o install.sh &&
  echo 'ed504908a0a5de323998bf3eeac57b560e5d1073cf2329869b3fdf9984a66e4e  install.sh' | sha256sum -c -
```

确认输出 `install.sh: OK` 后再选择下面的一种安装角色。校验失败时停止，核对发行版与 `checksums.txt`，不要跳过验证。

`--mirror github` 优先从 GitHub 取包；也可选 `gitee` 或 `cdn`，失败时安装器会尝试其他通道。使用 Gitee 通道时，如需保留系统软件源，加 `--no-mirror-swap`。主控首次安装时默认向 `auth.kvm.mianyun.cloud` 发送安装令牌、主机名、版本和安装标识申请授权；申请失败不阻塞安装。授权信息保存在 `/etc/cloud/license.env`，与控制台登录账号不同。

---

## 1. 单机全栈（all-in-one）

```bash
sudo bash install.sh all-in-one --mirror github --version v1.2.0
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
systemctl is-active cloud-control cloud-agent
addr=$(sudo sed -n 's/^CONTROL_HTTP_ADDR=//p' /etc/cloud/control.env)
curl -fsS "http://$addr/healthz"
```

两个服务都应显示 `active`，健康检查应包含 `"status":"ok"` 和 `"core_api":"mounted"`。若 `core_api` 是 `disabled`，即使 HTTP 返回 200 也不能正常登录，请检查 `journalctl -u cloud-control` 中的数据库迁移、Redis 和令牌配置错误。

### 访问控制台

在主控本机打开安装摘要中的完整 URL。找回默认安装地址时，只需读取监听地址和入口路径，无需输出整个环境文件：

```bash
addr=$(sudo sed -n 's/^CONTROL_HTTP_ADDR=//p' /etc/cloud/control.env)
prefix=$(sudo cat /var/lib/kvmcloud/control-ui-path)
printf 'http://%s%s/\n' "$addr" "$prefix"
```

例如，摘要给出 `http://127.0.0.1:24371/kc-9f8e2d1a/` 时，在**自己的电脑**上建立隧道，将示例主机和远端端口 `24371` 换成实际值：

```bash
ssh -N -L 127.0.0.1:18080:127.0.0.1:24371 ops@control.example.com
```

保持 SSH 连接，在本地浏览器打开 `http://127.0.0.1:18080/kc-9f8e2d1a/`，路径使用安装摘要中的实际值。以 `admin` 和主控 `/etc/cloud/control.env` 中的初始 `ADMIN_PASSWORD` 登录。不要分享环境文件或安装摘要截图。日常远程访问建议配置[内置 HTTPS](#内置-https)。

---

## 2. 主控 + 多节点（生产推荐）

### 2.1 主控机

```bash
sudo bash install.sh control --mirror github --version v1.2.0
```

默认自动建库并将注册令牌存入 `/etc/cloud/join-token`。使用外部 PostgreSQL 时需向安装进程提供 `DATABASE_URL`，并确保迁移账号具备所需权限。先按[访问控制台](#访问控制台)配置 TLS，再接入远端 Agent。

节点安装令牌向导目前保持禁用。`POST /api/v1/nodes/install-token` 返回
`503 install_token_enrollment_unavailable`。当前 bootstrap 仍使用共享 JOIN_TOKEN：
新节点注册使用该令牌，已有节点重注册必须使用本节点 secret；`/agent/enroll` 仍允许
共享令牌为尚未签发 secret 的已登记节点首次签发，因此首次接入/迁移仍有抢先认领窗口。
不要把共享令牌长期发给不可信节点；该窗口需由未来按节点绑定的一次性迁移令牌彻底关闭。

可选令牌策略（`/etc/cloud/control.env`）：下例将注册令牌有效期设为 24 小时。`CONTROL_JOIN_TOKEN_SINGLE_USE` 仅在进程内限制，不能作为跨重启或多副本的一次性凭据。

```ini
CONTROL_JOIN_TOKEN_TTL_HOURS=24
CONTROL_JOIN_TOKEN_SINGLE_USE=false
```

### 2.2 每台计算节点

```bash
sudo bash install.sh agent --mirror github --version v1.2.0 \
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
- 重装同名节点时保留原节点凭据；已有节点不能仅凭共享注册令牌重新注册。
- 验收：在主控的「节点」页确认节点在线，并核对主机名和容量。

---

## 3. 单节点接入已有主控

与 2.2 完全一致（节点零控制面依赖）：

```bash
sudo bash install.sh agent --mirror github --version v1.2.0 --control-addr control.example.com:9443 \
  --control-http-url https://control.example.com --token-stdin
```

安装器会通过隐藏提示读取 JOIN_TOKEN；不要把令牌作为命令行参数传递。

远程节点命令请使用控制面 TLS 证书域名，并配置 `--control-http-url https://域名`；
仅在该域名不是公有 CA 信任链时添加 `--control-ca-cert`。旧的远程明文 `http://`
与 gRPC insecure 连接会被拒绝，不再有回退路径。

已装环境跳过系统依赖：

```bash
sudo bash install.sh agent --mirror github --version v1.2.0 --control-addr control.example.com:9443 \
  --control-http-url https://control.example.com --token-stdin --no-deps
```

---

## 4. 源码直跑（开发）

在隔离的开发环境中准备 PostgreSQL、Redis、Go、Node.js、npm 和 Make。主控需要可写的数据目录。不要复用生产数据库、节点凭据或密钥。

```bash
git clone --branch v1.2.0 https://github.com/ojoti/kvmcloud.git
cd kvmcloud
make build
make test
```

1. 主控：提供 `DATABASE_URL`、`REDIS_URL`、`CONTROL_JOIN_TOKEN`、`KVMCLOUD_CONSOLE_TOKEN` 和 `ADMIN_PASSWORD`。三个凭据应独立生成。运行 `./bin/kvmcloud-control`，检查 `http://127.0.0.1:8080/healthz`。
2. 同机 Agent：设置 `CONTROL_ADDR=127.0.0.1:9443`、`NODE_NAME=dev-node`，首次接入由受控配置提供与主控注册令牌对应的 `JOIN_TOKEN`，运行 `./bin/kvmcloud-agent`。
3. 独立调试前端时在 `web/` 下执行 `npm run dev`，默认代理目标为本机 8080 端口。

---

## 5. 创建虚拟机与查询任务

首次使用可直接在控制台完成[镜像准备和建机](features.md#镜像市场)。服务端对接使用 `https://主控域名/api/v1`，不包含控制台的随机路径。下列请求需要 `Authorization: Bearer <API_KEY>`，密钥只保存在调用方服务端。

控制台默认签发只读密钥。查询需要 `images:read` 和 `vms:read`，建机还需要 `vms:write`。具备 `settings:write` 和所需授权的管理员可以通过 `POST /api/v1/api-keys` 在签发时显式指定 `scopes`。不要给只做查询的系统授予写权限。

1. 从 `GET /local-images?state=available` 取可用镜像的 `id`，从 `GET /networks` 取目标网络的 `id`。
2. **以下请求会实际创建虚拟机并占用配额**。向 `POST /vms` 发送 `Content-Type: application/json` 和 `Idempotency-Key`（每次新建使用独立 UUID）。将示例中的两个 UUID 替换为上一步的实际值。

```json
{
  "name": "web-01",
  "image_id": "11111111-1111-4111-8111-111111111111",
  "network_id": "22222222-2222-4222-8222-222222222222",
  "vcpus": 2,
  "memory_mib": 4096,
  "root_disk_gib": 40,
  "bandwidth": { "min_kbps": 10000, "max_kbps": 50000, "priority": 20 }
}
```

3. `202 Accepted` 只代表请求已受理。保存 `vm_id` 和 `task_id`，用 `GET /tasks/{task_id}` 跟踪任务，再用 `GET /vms/{vm_id}` 和 `GET /vms/{vm_id}/addresses` 核对实例状态与地址。
4. 请求超时时，用**相同的幂等键和请求体**重试。已提交的结果会重放；同键修改参数会收到 `409 idempotency_conflict`。其他字段与响应见 [OpenAPI](api/core-openapi.yaml)。

---

## 6. 控制台与核心 API

控制台、核心 API 和旧版管理接口使用同一主控服务。核心 API 未挂载时，登录和受保护的管理接口不可用；请先检查主控日志和 `/healthz`。

| 前置 | 环境变量 | 说明 |
| --- | --- | --- |
| kvmcloud_core 基线 | `KVMCLOUD_CORE_MIGRATE=true`（默认）、`KVMCLOUD_CORE_DSN`（默认 DATABASE_URL） | 启动时应用迁移，初始化平台租户和默认网络；迁移账号需 CREATEROLE |
| Redis | `REDIS_URL`（默认 `redis://127.0.0.1:6379`，`none` 显式关闭） | 登录限速、会话与带宽指标缓存 |
| 控制台鉴权 | `ADMIN_USERNAME`、`ADMIN_PASSWORD`、`KVMCLOUD_CONSOLE_TOKEN` | 日常用账号密码登录；安装器生成的静态令牌仅作应急凭据，不提供给第三方 |
| 节点接入向导 | 暂不可用 | 短期安装令牌尚未接入注册/凭据签发；端点固定 fail-closed 返回 503，不会签发不可用凭据 |

### 控制台前端内嵌（v0.5.0 起）

前端产物（Vue3 + Vite 构建）**直接 embed 进主控二进制**（`go:embed web/dist`）：
安装主控即自带控制台，使用安装摘要打印的入口，无需另装 nginx。

- 在正确入口前缀下，前端路由回退到 `index.html`；`/api/*` 未命中返回 JSON 404；
- `web/dist` 缺产物时仍可编译（`.placeholder` 占位），访问返回 JSON 404 提示——
  `make control` 已把 `frontend` 设为前置依赖，正常构建必有 UI；
- 历史 nginx 安装器（frontend-install.sh）继续可用，适合需要 CDN 分发/自定义静态层的部署。

### 控制台隐身入口（随机路径 + 随机端口）

新装环境下，安装器生成随机 HTTP 端口（20000-29000），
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

### 内置 HTTPS

主控内置 HTTPS 监听（`internal/tlsmgr`），同一证书也供远程 gRPC TLS 使用；
远端 Agent 校验证书链和主机名。证书两种来源，**互斥、部署配置优先**：

| 方式 | 配置 | 热生效 | 适用 |
| --- | --- | --- | --- |
| control.env | `CONTROL_TLS_CERT` / `CONTROL_TLS_KEY`（PEM 绝对路径）+ `CONTROL_HTTPS_ADDR`（默认 :443） | 首次配置重启服务，后续替换文件后发送 SIGHUP 重载 | 生产（脚本化签发管线） |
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
  --reloadcmd     "systemctl kill --kill-who=main --signal=HUP cloud-control"
# control.env 配置 CONTROL_TLS_CERT=/etc/cloud/tls/panel.example.com.fullchain.pem
#             CONTROL_TLS_KEY=/etc/cloud/tls/panel.example.com.key 后重启一次即可；
# 之后每次续期 acme.sh 会自动发 SIGHUP，证书热生效（无需重启）。
```

### 可选：独立 nginx 前端

一般部署使用内嵌控制台即可。若确需独立部署，在主控机从同一 [Release](https://github.com/ojoti/kvmcloud/releases/tag/v1.2.0) 获取 `frontend-install.sh`，按 `checksums.txt` 核对后执行。使用实际监听地址作为反向代理目标，域名替换为已指向主控的域名：

```bash
addr=$(sudo sed -n 's/^CONTROL_HTTP_ADDR=//p' /etc/cloud/control.env)
sudo bash frontend-install.sh --mirror github --version v1.2.0 \
  --api-addr "http://$addr" --domain console.example.com
```

使用独立 nginx 监听 443 前，先规划主控的 `CONTROL_HTTPS_ADDR`，避免两个服务抢占同一端口；远端 Agent 的控制面地址和证书也需相应调整。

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

- **暂停与删除**：v1.2.0 没有独立的欠费冻结接口。电源关机不等于禁止用户开机，切勿用删除代替暂停。
- **客户区按钮**：按 `GET /vms` 列表项 / `GET /vms/{id}` 详情返回的 `capabilities`
  自动隐藏（power/reset_password/reinstall/resize/migrate/bandwidth/delete/restore）。
- **实例状态同步**：`GET /vms?ids=`（≤100）按已知 ID 精确批查；走列表时固定最近
  200 条（`limit` 上限 500），列表外实例标记 unknown，不误判删除。
- **电源**：`POST /vms/{id}/actions/{start|stop|reboot}`；收到 202 后查询任务和实例状态确认执行结果。
- **重置密码**：`POST /vms/{id}/reset-password`（仅 running）——新口令响应一次性
  展示；**创建请求禁止携带 password/SSH 凭据**（未知字段直接 400），初始凭据由
  客户在来宾系统交付或用 `ssh_public_keys`（公钥非机密，Cloud-Init 注入）。
- **重装**：`POST /vms/{id}/reinstall`（仅 stopped，保留 IP 与账本）。
- **回收站**：DELETE 提交 `vm.recycle`，状态先为 `recycling`，完成后为 `deleted`。保留期 7 天；以 `purge_after` 和 `capabilities.restore` 判断能否通过 `POST /vms/{id}/restore` 恢复。
- **任务查询**：`GET /tasks?vm_id=` 按实例对账，`GET /tasks/{task_id}` 查询单个任务。

### 验收清单（Linux 主控）

1. `/healthz` 返回 `status=ok` 和 `core_api=mounted`。
2. 通过 SSH 隧道或 HTTPS 登录控制台，确认预期节点在线、上报的容量合理。
3. 在「镜像市场 → 镜像源」核对预置目录和同步状态。新装环境尚未同步时，远程列表可以为空。
4. 如已在测试环境执行镜像下载或建机，核对任务结果、对应的本地镜像或实例状态，以及审计记录。验收不需要删除实例。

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

端口转发需先登记公网 IP。`GET /api/v1/vms/{id}/addresses` 提供控制面分配的私网地址和公网转发信息，不代表来宾系统已联网。带宽指标为空或已过期时，不要按零用量处理。

---

## 7. 本体自动更新

`kvmcloud-control` 与 `kvmcloud-agent` 内置自更新（`internal/updater`），默认开启：

```ini
# /etc/cloud/control.env / /etc/cloud/agent.env（0600）
KC_AUTO_UPDATE=auto
KC_UPDATE_CHANNEL=auto
KC_UPDATE_INTERVAL=6h
KC_UPDATE_JITTER=30m
```

`KC_AUTO_UPDATE` 可选 `auto`（后台更新）、`check`（只检测）或 `off`。`KC_UPDATE_CHANNEL=auto` 优先 Gitee，失败回退 GitHub；也可指定 `github` 或 `gitee`。默认每 6 小时检测一次（下限 10 分钟），首次检查随机延迟最多 30 分钟。修改环境文件后重启对应服务。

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
sudo bash install.sh uninstall agent    # 仅计算节点
sudo bash install.sh uninstall control  # 仅主控（不删数据库）
sudo bash install.sh uninstall all      # 全部
```

---

## 10. 故障排查

| 现象 | 排查 |
| --- | --- |
| Agent 起不来 | `journalctl -u cloud-agent`；检查 `CONTROL_ADDR`、TLS 证书和节点凭据，首次接入后移除 `JOIN_TOKEN` 属正常行为 |
| 注册 403 | 主控未配置 `CONTROL_JOIN_TOKEN` 或令牌过期/已一次性消耗 |
| 控制台根路径返回 404 | 使用摘要中的随机入口路径，见[访问控制台](#访问控制台) |
| 登录 503 或 `core_api=disabled` | 查主控日志，检查 PostgreSQL 迁移、Redis 和 `KVMCLOUD_CONSOLE_TOKEN` 配置 |
| 建机 409 `capacity_unavailable` | 检查节点心跳、调度状态、四维余量、镜像所在节点和网卡上限 |
| 建机 409 `quota_exceeded` 或 `ipv4_pool_exhausted` | 分别检查租户剩余配额或目标网络地址池 |
| 借用 409 | 抢占后仍不足（`denied`），查看 `/api/v1/events` |
| 心跳断、节点 offline | 看门狗 90s 无心跳自动置 offline；恢复心跳自动回 online |
| 自更新未生效 | 确认版本非 `dev`；用 `journalctl -u cloud-control -u cloud-agent` 查 `auto update` 日志，再检查 `KC_UPDATE_CHANNEL` |
| 前端安装器报 `checksums.txt 无 web-dist.tar.gz 条目` | 该版本 Release 缺 `web-dist.tar.gz` 附件（见 §8），补传后等 CDN sync；或 `--mirror gitee/github` 换通道 |
| 页面 200 但 `/api/*` 502 | 主控未运行：`systemctl status cloud-control`，或用 `--api-addr` 指向正确主控 |
| nginx -t 报 duplicate default server | 旧版安装器遗留双 vhost；新版已自动清理 `/etc/nginx/sites-enabled/kvmcloud`（无后缀），手工删一份即可 |
