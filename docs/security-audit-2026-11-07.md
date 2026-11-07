# kvmcloud 安全审计报告

- 审计时间：2026-11-07
- 审计对象：`F:\my\idc.mian\kvm`（当前工作区，基线 commit `99b6209`，含未提交修复）
- 审计方式：只读静态审计（read/grep + 逐调用链核对），未修改源码、配置或数据库
- 审计范围：控制面（`cmd/control`、`internal/api`、`internal/coreapi`、`internal/coredb`）、计算节点（`cmd/agent`、`internal/agentlib`）、gRPC/注册/心跳、安装器与分发链、内置 TLS、Vue3 控制台
- 分项报告（含更细的行号、调用链与 PoC）：
  - [.audit/auth.md](../.audit/auth.md) — 鉴权/会话/API Key/租户隔离
  - [.audit/agent.md](../.audit/agent.md) — Agent 通道/命令执行/注入/更新器
  - [.audit/infra.md](../.audit/infra.md) — 安装器/部署/TLS/前端
  - [.audit/logic.md](../.audit/logic.md) — 业务逻辑/数据层/coreapi handlers

> 结论：共 **35 条**（Critical 6 / High 9 / Medium 14 / Low 6）。
> 最危险的不是单点 SQL 注入或越权 IDOR（本次未发现可直接横向越权的 IDOR，也未发现 SQL 注入/Shell 注入），
> 而是**信任边界设计**：同端口同时暴露“有鉴权的租户 API”和“完全无鉴权的 legacy/Agent API”；
> Agent 通道以可枚举的 hostname 作为身份；安装/分发链的完整性校验存在 fail-open 与自证循环。

---

## 0. 结论摘要

| 编号 | 级别 | 标题 | 关键位置 |
| --- | --- | --- | --- |
| C-01 | Critical | 未鉴权的 legacy `/api/v1` 管理面与 Agent 任务端点随控制台端口对外暴露 | `internal/api/api.go:74-132`、`install.sh:377-387,412` |
| C-02 | Critical | Agent 命令通道仅凭 hostname 认节点：可匿名领取含明文 root 口令的 `vm.reset_password` 命令并伪造回报 | `internal/coreapi/api.go:118-134`、`agent_commands.go:873-970`、`vm_actions.go:224-270` |
| C-03 | Critical | Agent 拉取命令走明文 HTTP 且无条件信任响应：中间人可注入/窃取命令、接管 VM；域 XML 字段未转义 | `cmd/agent/main.go:89,140`、`command_loop.go:63-88`、`agentlib/provision.go:248-285` |
| C-04 | Critical | 安装器对 `/tmp` 固定名“离线包”不做任何校验即 root 解包 → 本地低权用户提权 root | `install.sh:352-374` |
| C-05 | Critical | 安装器 sha256 校验 fail-open：清单取不到/内容异常就跳过校验，继续 root 安装 | `install.sh:306-350` |
| C-06 | Critical | CDN 分发站“自证循环”：从可变 main 裸拉安装器、允许 `/tmp/kc-pkg-*` 预置包、本地现算 checksums 并每小时覆盖 | `deploy/cdn-setup.sh`、`deploy/cdn-sync.sh`、`install-overseas.sh` |
| H-01 | High | gRPC 心跳完全无鉴权且明文 `:9443`；JOIN_TOKEN 永久共享/随心跳明文重发，节点身份可被伪造 | `internal/grpcserver/server.go:69-83,158-195`、`internal/auth/join_token.go` |
| H-02 | High | 默认无 TLS：HTTP 常开、不跳转、无 HSTS，证书配置坏时静默降级；口令/Bearer/上传私钥明文过网 | `install.sh:404-434`、`cmd/control/main.go:245-280`、`internal/api/api.go:298-333` |
| H-03 | High | 凭据文件“先写后 chmod”存在 0644 可读窗口，`/etc/cloud` 为 0755 | `install.sh:404-435,440-462,522-527` |
| H-04 | High | Resize/Migrate 丢弃容量守卫 0 行结果，变配不更新租户配额账本 → 超额/超开绕过 | `internal/coreapi/lifecycle.go:133-150,315-319` |
| H-05 | High | 带宽变更只改策略，不同步 `nodes/tenant_quotas.used_min_kbps` 账本 | `internal/coreapi/bandwidth.go:110-134,186-251` |
| H-06 | High | nftables 安全组对 tcp/udp/icmp 丢弃 `remote_cidr`：源地址白名单实际失效 | `internal/agentlib/nftables.go:181-215` |
| H-07 | High | 钱包充值无任何支付校验，`billing:write` 可凭空增加余额并购买流量包 | `internal/coreapi/billing.go:476-575` |
| H-08 | High | 静态 `KVMCLOUD_CONSOLE_TOKEN` 无过期/无运行时撤销、全权；`ADMIN_PASSWORD` 为空时同时是 admin 初始密码 | `cmd/control/coreapi.go:90-117,124-143` |
| H-09 | High | owner 角色授予平台级 scope（`platform:read`/`settings:write`/`nodes:enroll`）：多租户下租户 owner 即平台管理员 | `internal/coreapi/auth.go:94-112`、`billing.go:34-49`、`settings.go`、`nodesettings.go`、`enrollment.go` |
| M-01 | Medium | 登录用户名枚举：不存在的用户跳过 bcrypt，存在用户 ~200-400ms 时序差 | `internal/coreapi/auth.go:145-168,219-268` |
| M-02 | Medium | 登录锁定只按用户名计数：匿名 6 次请求即可让 admin 连续 15 分钟被锁（DoS） | `internal/coreapi/auth.go:47-50,144-177` |
| M-03 | Medium | `CreateAPIKey` 不校验请求 scope 是调用者 scope 的子集（静态令牌可铸造 `platform:read` 密钥） | `internal/coreapi/apikeys.go:146-187` |
| M-04 | Medium | 审计缺口：登录/TLS 审计因未绑定 `app.tenant_id` 被 RLS 恒拒；镜像管理全链路无审计 | `auth.go:397-405`、`settings.go:152-181`、`image.go` |
| M-05 | Medium | `/agent/usage` 无认证，仅凭 hostname 可为任意 VM 伪造用量；当前被 RLS 意外挡住，但连接角色一变即可利用 | `internal/coreapi/usage.go:45-151`、`api.go:129-134` |
| M-06 | Medium | 公网 IP 登记不校验地址归属/网关节点；端口转发不校验 IP 是否 active、网关节点是否与 VM 同节点；NAT 快照发往 VM 节点 | `nodesettings.go:234-334`、`portforward.go:113-160`、`agent_commands.go:336-392` |
| M-07 | Medium | 快照无数量/容量配额与计费，可无限占用后端存储 | `snapshots.go:25-137`、`001_schema.sql:265-277` |
| M-08 | Medium | 回收站/恢复状态机断裂：`restoring` 不是合法状态，`deleted_at/purge_after` 永不清理，配额不释放 | `lifecycle.go:544-570`、`agent_commands.go:524-550` |
| M-09 | Medium | 镜像/更新器下载校验不完整：curl 未钉死重定向协议、sha256 可空、更新器 checksums 与二进制同源 | `agentlib/imagepipeline.go:105-133,166-187`、`internal/updater/updater.go:399-409` |
| M-10 | Medium | 重装镜像按 name 匹配不带租户条件；`Provisioner.BaseImage` 被跨请求污染 | `agent_commands.go:238-305`、`agentlib/provision.go:93-100` |
| M-11 | Medium | 敏感口令经 argv/日志：`passwd` 子命令、接入命令明文 token、Agent 失败日志包含 reset-password 命令 JSON | `cmd/control/main.go:103-151`、`enrollment.go:133-141`、`agentlib/qos.go:68-73` |
| M-12 | Medium | 会话/租户生命周期不完整：停用租户只挡 CreateVM，禁用/删成员/改角色不失效既有会话，改密不撤销 API Key | `auth.go:296-344`、`apikeys.go:86-135`、`vm.go:186-193` |
| M-13 | Medium | 运行角色/连接接线错误：HTTP 使用迁移属主连接，`AdminDB` 复用同一连接；默认安装下 API Key 鉴权、审计、安装令牌、用量上报均失败 | `cmd/control/coreapi.go:45-49,118`、`install.sh:261-278`、`002_roles.sql`、`007_api_keys.sql`、`010_platform_read.sql` |
| M-14 | Medium | Agent HTTP 控制面地址固定推导为 `http://<host>:8080`，安装器却随机 20000-29000；默认命令通道不可用，且 8080 被占用时可向 Agent 伪造响应 | `cmd/agent/main.go:140`、`provision_loop.go:21-30`、`install.sh:438-462` |
| L-01 | Low | `/healthz` 未鉴权泄露版本、`core_api` 状态与内部错误 | `internal/api/api.go:78-95` |
| L-02 | Low | “隐身入口”可被 `/index.html` 绕过；无 CSP/XFO/nosniff/HSTS | `internal/api/api.go:190-289` |
| L-03 | Low | 会话令牌存 localStorage，XSS 即可窃取（当前未发现 v-html/eval 注入点） | `web/src/api.js:5-8` |
| L-04 | Low | Redis 会话快照未签名且默认无认证：能访问 Redis 者可伪造任意会话 | `internal/coreapi/auth.go:71-74,303-344`、`install.sh:431` |
| L-05 | Low | `/control-plane/status` 向任意 `dashboard:read` 暴露进程/主机绝对路径/DB 池统计 | `internal/coreapi/controlplane.go:19-109` |
| L-06 | Low | 镜像源 `base_url` 允许任意 https 主机（含 IP 字面量）；`PullLocalImage.platform` 缺少平台级授权；同步 worker 当前未实现 | `internal/coreapi/image.go:30-39,138-168,410-477` |

### 三条最可能的攻击链

1. **公网匿名 → 控制面/节点沦陷（无需任何凭据）**
   扫描 20000-29000 → `GET /api/v1/nodes`（legacy，无鉴权）拿到 hostname/node_id →
   `GET /api/v1/agent/commands/pending?hostname=...` 领取 command payload；若已配置 worker DSN/BYPASSRLS，
   可直接读到 `vm.reset_password` 的明文 root 口令 → 登录租户 VM；同时可 `POST .../report` 伪造任务终态。
   若 8080 被本机低权用户占用，Agent 还会信任其伪造的 pending 响应（C-03/M-14）。
2. **供应链 / 本地提权 → 全平台 root**
   `/tmp/kvmcloud-control-v0.9.5.tar.gz` 预置恶意包 → 管理员重装/升级 → root 执行；
   或让 checksums.txt 不可用/内容异常 → 安装器跳过校验 → 下载链被劫持即 root 执行；
   CDN 同步链从可变 main 拉安装器并现算校验和 → 仓库写权限/CDN 主机/本地用户任一被控即影响所有新装用户。
3. **已认证租户 → 资源超开 / 财务伪造**
   建一台最小规格 VM → `POST /vms/{id}/resize` 直接改到 4096 vCPU/16TiB（守卫 0 行被忽略、租户配额不更新）→
   再配合带宽变更不更新 `used_min_kbps`、钱包充值无支付校验，形成资源与账务双重绕过。

---

## 1. Critical

### C-01 未鉴权的 legacy `/api/v1` 管理面与 Agent 任务端点

- **位置**：`internal/api/api.go:74-132`（`/api/v1` 路由组只挂 `gin.Recovery()` 与日志，没有任何 identity 中间件；含 `/nodes`、`/nodes/:id/ratios`、`/legacy/vms`、`/agent/tasks/pending|report`、`/pools`、`/policies`、`/events`、`/alerts`）；`cmd/control/main.go:165,277`（`CONTROL_HTTP_ADDR` 默认 `:8080` 或安装器随机端口，Go 的 `:PORT` 绑定全部网卡）；`install.sh:377-387,412`（随机端口 20000-29000，仅混淆）；`docs/api/core-design.md:11` 自述“旧 internal/api …公网免鉴权等行为不属于此安全基线；正式切换前必须关停旧入口”。
- **根因**：新 coreapi 使用 `identity()` 子组，legacy 路由仍注册在无中间件的父组上，两者共享同一监听端口；安装器全程不配置防火墙，且 README/安装摘要鼓励用公网 IP + 随机端口访问控制台。
- **PoC**：
  ```bash
  curl -s http://IP:PORT/api/v1/nodes
  curl -s -X POST http://IP:PORT/api/v1/nodes -H 'Content-Type: application/json' \
    -d '{"hostname":"x","physical_vcpus":64,"physical_mem_mb":65536,"physical_disk_gb":1000,"physical_nic_bandwidth_kbps":1000000}'
  curl -s -X PUT http://IP:PORT/api/v1/nodes/<id>/ratios -H 'Content-Type: application/json' \
    -d '{"cpu_overcommit_ratio":100,"mem_overcommit_ratio":100,"disk_overcommit_ratio":100,"bw_overcommit_ratio":100}'
  curl -s http://IP:PORT/api/v1/legacy/vms
  curl -s 'http://IP:PORT/api/v1/agent/tasks/pending?node_id=<id>'
  ```
  最后两个接口分别泄露 VM 清单和待建机任务；`POST /api/v1/agent/tasks/report` 可反复把 legacy VM 置 running/error 并触发 `ReleaseVM`（`GREATEST(...,0)` 会掩盖重复扣减，反向压低节点已分配容量）。
- **影响**：未授权读取节点/VM/带宽/告警等基础设施信息；未授权写入节点、超开比、池、策略、借用；伪造 legacy Agent 任务结果，破坏调度账本。当前 core 调度使用另一套 `kvmcloud_core` 表，因此“直接接管 core VM”不成立，但这是完整的管理面暴露，且升级/旧数据场景危害更大。
- **修复**：给 legacy 路由组统一加认证（至少控制台 Bearer/静态令牌）；或仅监听 `127.0.0.1`/Unix socket，并通过独立反代暴露必要端点；`/agent/*` 移入独立监听 + 节点凭据（mTLS）；安装器默认不开放公网，防火墙仅放行管理网段。不要把“随机端口/隐藏路径”当作访问控制。
- **置信度**：高（路由注册与绑定地址均为确定代码事实）。

### C-02 Agent 命令通道仅凭 hostname：匿名领取含明文 root 口令的命令并伪造回报

- **位置**：`internal/coreapi/api.go:118-134`（`/agent/commands/pending|report`、`/agent/usage` 注册在 `identity()` 之外）；`internal/coreapi/agent_commands.go:873-919`（pending）、`922-970`（report）、`89-109`（hostname → core node_id）、`124-134`（按 node_id 用 `FOR UPDATE SKIP LOCKED` 领取并加 30 分钟租约）、`193-230`（payload 原样返回）；`internal/coreapi/vm_actions.go:224-236`（新 root 口令以明文写入 outbox payload）、`262-270`（同一口令写入幂等响应）；`cmd/control/coreapi.go:147-163`（`KVMCLOUD_CORE_WORKER_DSN` 可选注入，缺省回退主 DSN）。
- **根因**：
  1. 节点身份 = URL 里的 `hostname`，无共享密钥、无签名、无 mTLS、无 nonce、无 IP 白名单；hostname 可从无鉴权的 `GET /api/v1/nodes` 枚举，本身也高度可猜。
  2. `reset-password` 把明文口令写进 `outbox_events.payload` 与 `idempotency_keys.response_body`；`AgentClaimCommands` 对 `vm.reset_password` 不做脱敏/加密富化，原样返回。
  3. 领取事件即写 `lease_owner`，真实 Agent 在 30 分钟租约内取不到；攻击者再用响应中的 `event_id/task_id` 调 report 即可伪造成功/失败。
- **前置条件（重要）**：默认安装器的 `kvmcloud` 属主连接受 `FORCE RLS` 约束，而命令领取事务未设置 `app.tenant_id`，因此**默认安装下该通道可能返回空队列（功能失效）**。但这不是安全控制：只要按 `docs/api/core-design.md:183-188` 的加固建议配置 `KVMCLOUD_CORE_WORKER_DSN`（worker 角色策略 `USING(true)`），或部署使用 superuser/BYPASSRLS DSN，接口即完全可匿名利用。
- **PoC**（worker DSN 或 BYPASSRLS 场景）：
  ```bash
  curl -s http://IP:PORT/api/v1/nodes
  # 循环轮询，抢在真实 Agent 前领取
  while :; do curl -s 'http://IP:PORT/api/v1/agent/commands/pending?hostname=<node-01>'; done
  # 命中后返回：
  # {"commands":[{"event_id":"...","task_id":"...","kind":"vm.reset_password",
  #   "payload":{"vm_id":"...","username":"root","password":"<16位明文>"}}]}
  curl -s -X POST 'http://IP:PORT/api/v1/agent/commands/report?hostname=<node-01>' \
    -H 'Content-Type: application/json' \
    -d '{"event_id":"...","task_id":"...","ok":true,"vm_state":"running"}'
  ```
- **影响**：任意租户 VM 的 root 口令被窃取（VM 完全接管）；可领取/阻断建机、重装、迁移、电源、回收等全部命令；可伪造任务终态，使账本与真实状态不一致；可持续抢租约对节点批量 DoS。明文口令还会长期留在 outbox 与幂等表中（无清理任务）。
- **修复**：节点接入签发每节点唯一凭据（mTLS 客户端证书或 node secret），命令通道双向认证；领取/回报带 lease token 或 HMAC(body+ts+nonce)；`vm.reset_password` 改为 Agent 侧生成或节点公钥加密，outbox/幂等表一律不落明文；完成后清除敏感 payload；去掉 `ORDER BY created_at LIMIT 1` 的 hostname 隐式选择，改用不可猜测的 node_id + cluster 维度。
- **置信度**：高（明文落点与匿名领取路径均为确定代码；利用程度依赖 worker DSN/RLS 前置条件，与 `infra.md #4`、`logic.md #1` 同根因）。

### C-03 Agent 命令拉取走明文 HTTP 且无条件信任响应（中间人注入/窃取）

- **位置**：`cmd/agent/main.go:89`（gRPC `insecure.NewCredentials()`）、`140-166`（`commandClient`/`provisionClient` 使用 `http.Client`，baseURL 来自 `CONTROL_HTTP_ADDR` 或推导）；`cmd/agent/provision_loop.go:21-30`（`deriveHTTPAddr` 固定拼 `http://`）；`cmd/agent/command_loop.go:63-88`（只检查 HTTP 200 + JSON 可解析，无签名/证书/来源校验）、`250-585`（按 kind 直接执行）；`internal/agentlib/provision.go:229-286`（`<title>%s`、`<source bridge='%s'/>`、`<mac address='%s'/>` 全部裸字符串拼接）。
- **根因**：控制面 HTTP/gRPC 都是明文；Agent 不校验响应来源，也不对 payload 做二次格式校验；`vm.reset_password`、`vm.reinstall`、`vm.power`、`vm.recycle`、`vm.create` 等命令会被无条件执行。
- **PoC（同网段/路径中间人）**：伪造 pending 响应：
  ```json
  {"commands":[{"event_id":"11111111-1111-4111-8111-111111111111",
   "task_id":"22222222-2222-4222-8222-222222222222",
   "kind":"vm.reset_password",
   "payload":{"vm_id":"<目标VM UUID>","username":"root","password":"Attacker123"}}]}
  ```
  Agent 会执行 `virsh qemu-agent-command ... guest-set-user-password`，把租户 VM 的 root 口令改为攻击者值；被动嗅探同一明文响应也可直接读到真实 reset 口令。`vm.create` 还可注入攻击者 `ssh_public_keys`、`bridge/MAC` 等未转义字段；`spec.name` 进入 `<title>`，MAC/bridge 进入 XML，存在构造非预期 libvirt 域（如挂载宿主目录）的注入面，具体利用需按 libvirt 解析行为进一步验证。
- **影响**：控制面到节点链路失去完整性/机密性；可接管 VM、伪造建机/电源/回收任务，严重时通过域 XML 注入影响宿主机（Agent 以 root 运行）。
- **修复**：Agent→控制面强制 HTTPS（校验服务端证书/固定 SPKI）或 mTLS；对每个响应做 HMAC/签名 + 时间戳/nonce；Agent 侧对 payload 二次白名单校验（UUID、名字正则、MAC、接口名、URL/域名）；域 XML 用 `encoding/xml` 结构化生成并转义，禁止字符串拼接；命令通道与租户 API 分离到独立监听/网络。
- **置信度**：高（明文与无校验为确定事实）；实际可利用性取决于攻击者是否处于 Agent 到控制面的网络路径（同 VPC/同机房常见）。

### C-04 安装器对 `/tmp` 固定名“离线包”不校验即 root 解包（本地提权）

- **位置**：`install.sh:352-374`（`tmp="/tmp/kvmcloud-${name}-${VERSION}.tar.gz"`；`[[ -s "$tmp" ]]` 即直接 `tar -xzf "$tmp" -C /usr/local/bin/` 并 `chmod 0755`，完全绕过 `verify_checksum`）；同类：`kc-agent-setup.sh:11-12`。
- **根因**：`/tmp` 为 1777，文件名可预测（版本号公开）；tar 解包无成员路径/符号链接校验；脚本无 `umask 077`、无 `mktemp -d`。
- **PoC**：
  ```bash
  # 低权本地用户
  tar -czf /tmp/kvmcloud-control-v0.9.5.tar.gz ./kvmcloud-control   # 内含后门/反弹 shell
  # 管理员随后按文档执行 sudo bash install.sh control / all-in-one
  ```
- **影响**：本地低权用户 → root 持久化；重装/升级会反复触发。
- **修复**：删除 `/tmp` 预置包分支；确需离线安装时显式 `--local-pkg PATH --sha256 HASH`；统一下载到 `mktemp -d`（0700）并先校验后解包；tar 加 `--no-same-owner` 并校验成员路径；脚本开头 `umask 077`。
- **置信度**：高。

### C-05 安装器 sha256 校验 fail-open（供应链 root 代码执行）

- **位置**：`install.sh:306-350`：`$got || { warn "checksums.txt 不可用，跳过校验"; return 0; }`（333 行）；“内容不像清单”也 `return 0`（336-339 行）；调用方 `fetch_binary`（352-374）在返回 0 后继续 `tar -xzf` + systemd 启动。另：`fetch` 的 wget 分支（115 行）无 `--https-only`，可被 30x 降级到 HTTP。
- **根因**：完整性校验不是强制门禁；把“拿不到清单”当作“可以继续”，而攻击者恰好可以影响“是否拿得到清单”。
- **PoC**：令 `checksums.txt` 请求失败或返回 HTML 错误页/空文件 → 安装器 warn 后跳过校验 → 返回攻击者 tarball → 解包为 `kvmcloud-control`/`kvmcloud-agent` → systemd 以 root 启动。
- **影响**：安装即 root 代码执行；安全性完全依赖“清单刚好可用且刚好正确”。
- **修复**：改为 fail-closed（清单缺失/格式异常 = 拒绝安装并给离线指引）；用 minisign/GPG 对发布物离线签名，安装器内置公钥；curl 加 `--proto-redir '=https'`、wget 加 `--https-only`；先校验归档再解包/chmod。
- **置信度**：高。

### C-06 CDN 分发站“自证循环”：可变 main + `/tmp` 预置包 + 本地现算校验和

- **位置**：`deploy/cdn-setup.sh:49-71,101-103`（从 `https://gitee.com/<owner>/<repo>/raw/main` 裸拉 `install.sh`/`install-overseas.sh`；支持 `/tmp/kc-pkg-*.tar.gz` 预置包；随后本地 `sha256sum` 现算清单）；`deploy/cdn-sync.sh:31-45,69-76,162-175`（仅检查 `#!`，每小时覆盖安装器）；`install-overseas.sh:42-54`（fail-closed 只验证“文件与本站清单一致”）。
- **根因**：清单与安装器由同一台站、同一分支生成，没有独立的信任根（签名）；`cdn-sync.timer` 每小时自动同步可变 `main`；`/tmp` 预置包被直接 `mv` 进 `dist/<ver>/` 并写入官方 checksums。
- **PoC**（任一前提）：
  - 获得 Gitee 仓库 `main` 写权限/维护者令牌 → 推送带后门 `install.sh` → 一小时内 CDN 自动覆盖并重算校验和 → 新用户 `curl … | sudo bash` 即中招；
  - 获得 CDN 主机任意本地用户 → `cp evil.tar.gz /tmp/kc-pkg-kvmcloud-control_linux_amd64.tar.gz` → 下次同步被当作发行包并写入官方清单。
- **影响**：全量新装用户 root 级供应链沦陷，且现有校验机制无法发现（校验和正是被控端生成的）。
- **修复**：发布物用离线私钥签名（minisign/GPG），安装器/更新器内置公钥验签而非同源清单；CDN 只镜像已签名的 tag 产物，禁止从 `main` 直接分发；禁止从 `/tmp` 采集发布物；同步脚本自身钉版本并校验。
- **置信度**：高（机制确定；利用需仓库写权限 / CDN 主机控制 / CDN 本地用户之一）。

---

## 2. High

### H-01 gRPC 心跳无鉴权、明文传输、全局永久 JOIN_TOKEN

- **位置**：`internal/grpcserver/server.go:69-83`（`grpc.NewServer()` 无 TLS/拦截器）、`158-195`（`Heartbeat` 全程不调用 `joinAuth.Validate`，也不与请求 node 做凭据绑定；快照容量直接覆盖并 `syncCore`）；`internal/auth/join_token.go:30-43,57-74`（TTL 空则永不过期，默认非一次性）；`install.sh:407-409,522-527`（默认 `TTL=`、`SINGLE_USE=false`，所有节点共用一个 token）；`cmd/agent/main.go:216-230`（每次心跳都发送 token，服务端丢弃）。
- **根因**：`Register` 校验 token，`Heartbeat` 只凭 `node_id` 查节点；node_id 可经无鉴权 `GET /api/v1/nodes` 枚举。心跳容量字段被无条件写入并用 `syncCore` 同步到 core 调度表。
- **PoC**：用公开 proto 生成客户端，以已知 node_id 发送 `Heartbeat`，把 `physical_vcpus/memory/disk/nic` 改成超大值 → `kvmcloud_core.nodes` 容量被覆盖，调度器把新 VM 调度到该节点；持续伪造心跳可让已死节点保持 online；也可用全局 JOIN_TOKEN 注册幽灵节点参与调度。
- **影响**：调度容量污染、资源超卖/拒绝服务、节点身份伪造；token 一旦泄露无法吊销（只能重装/改配置）。
- **修复**：gRPC 强制 TLS + 节点证书/mTLS；心跳校验节点凭据（token 或证书 SAN）；JOIN_TOKEN 默认 TTL + 单次使用，禁止 argv 传递；心跳容量只允许节点证书对应节点写入。
- **置信度**：高。

### H-02 默认无 TLS：HTTP 常开、不跳转、无 HSTS，证书故障静默降级

- **位置**：`install.sh:404-434`（默认只写 `CONTROL_HTTP_ADDR`，TLS 相关行全注释）；`cmd/control/main.go:245-280`（HTTP 无条件监听，HTTPS 仅额外监听 `:443`；证书加载失败只 warn，不启动 HTTPS）；`internal/api/api.go:298-333`（HTTP/HTTPS 并存，无 301/HSTS）；`internal/tlsmgr/tlsmgr.go:95-121`（env 证书解析失败返回错误，调用方只降级）；`web/src/views/Settings.vue`（页面上传私钥，HTTP 下明文）。
- **PoC**：管理员经 `http://IP:PORT/kc-xxxx/` 登录 → 同网段/路径攻击者抓取登录口令或 `Authorization: Bearer`（24h 滑动会话）→ 接管控制台；上传证书时抓取 PEM 私钥；已启用 HTTPS 的部署也可被 SSL-strip（无 HSTS/跳转）。
- **影响**：管理员/租户会话、登录口令、TLS 私钥在明文信道传输。
- **修复**：默认仅监听 `127.0.0.1` 或自签证书强制 HTTPS；HTTP 一律 301 + `Strict-Transport-Security`；证书加载失败 fail-closed（拒绝启动或 503）；前端在非安全上下文禁止上传私钥；补 CSP/XFO/nosniff/Referrer-Policy。
- **置信度**：高。

### H-03 凭据文件“先写后 chmod”（0644 窗口）

- **位置**：`install.sh:390`（`mkdir -p /etc/cloud`，默认 0755）、`404-435`（`cat > /etc/cloud/control.env` 写完才 chmod 0600）、`440-462`（agent.env 同）、`525-526`（join-token 同）；脚本无 `umask 077`。
- **PoC**：同机低权用户 `inotifywait -m /etc/cloud` 或轮询；安装/重装瞬间读取 `DATABASE_URL`、`ADMIN_PASSWORD`、`KVMCLOUD_CONSOLE_TOKEN`、`JOIN_TOKEN`；若安装中断则长期保持 0644。
- **影响**：本地低权用户 → 平台管理员 / 节点身份。
- **修复**：脚本开头 `umask 077`；用 `install -m 0600 /dev/null <path>` 先建空文件再写，或写临时文件后 `mv`；`/etc/cloud` 0700；写后自检权限，失败即 die。
- **置信度**：高。

### H-04 Resize/Migrate 丢弃容量守卫 0 行结果，变配不更新租户配额

- **位置**：`internal/coreapi/lifecycle.go:133-150`：`result, err := exec(...节点四维守卫 UPDATE...)`；`if _, err = changed(result, err); err != nil` 只判 err、忽略 bool（守卫失败 0 行仍继续）；`lifecycle.go:152-186` 随后无条件写新规格并建任务；`lifecycle.go:315-319` 迁移目标 `reserveNode` 同样忽略 0 行结果，320-338 行继续释放源节点；`lifecycle.go` 全文无 `tenant_quotas` 更新。
- **PoC**：租户建最小 VM → `POST /api/v1/vms/{id}/resize` 把 vcpus/memory/disk 改到上限（4096/16TiB/1PiB）→ 节点守卫允许则正常，不允许时 0 行被忽略，VM 规格照样落库；租户配额 `used_*` 从不增加，可对每台 VM 重复操作。迁移则先释放源节点、目标节点未成功预留也继续迁移，导致目标节点 `used_*` 少计。
- **影响**：租户配额与节点超开账本双绕过；资源超卖/拒绝服务；账本损坏后水位告警与调度失真。
- **修复**：所有守卫 UPDATE 必须检查 RowsAffected，0 行返回 409/回滚；Resize 在同一事务更新 `tenant_quotas.used_vcpus/memory/disk`（含缩容回退）；Migrate 的目标预留失败必须终止；补账本一致性检查/对账任务。
- **置信度**：高（静态即可证，不依赖并发）。

### H-05 带宽变更不同步 `used_min_kbps` 账本

- **位置**：`internal/coreapi/bandwidth.go:110-134`（只更新 `bandwidth_policies`）、`186-251`（只维护共享池 `guaranteed_kbps`）；账本扣减点只有 `vm.go:609-616`（CreateVM 的 `reserveNode`）与 `vm.go:573-586`（tenant_quotas）。
- **PoC**：创建 VM 时 min_kbps 很小 → `PUT /vms/{id}/bandwidth` 把 min/max 调到 1Tbps；节点 `used_min_kbps` 与租户 `used_min_kbps` 均不增加，池容量校验也被绕过。
- **影响**：带宽维度超开、抢占/保障语义失真；共享池账本与真实策略不一致。
- **修复**：带宽变更事务内按 delta 更新 `nodes.used_min_kbps` 与 `tenant_quotas.used_min_kbps`，带守卫与回滚；补对账。
- **置信度**：高。

### H-06 nftables 安全组丢弃 `remote_cidr`（源地址白名单失效）

- **位置**：`internal/agentlib/nftables.go:181-215`：`secRule` 对 `tcp/udp` 只生成 `<family> <proto> dport ...`，对 `icmp/icmpv6` 只生成 `type/code`，**没有拼接 `saddr <remote_cidr>`**；只有 `protocol=any` 分支拼了 `saddr`。
- **PoC**：租户创建安全组规则“仅允许 10.0.0.1/32 访问 22/tcp” → Agent 生成 `oifname "tapX" ip tcp dport 22 accept` → 任意源地址均可访问 22。
- **影响**：安全组源地址白名单完全失效，租户以为受限的端口实际对全网开放；属于安全控制失效，而不是普通功能 bug。
- **修复**：在 tcp/udp/icmp 的所有分支统一加 `<family> saddr <prefix>`（egress 用 `daddr`），并补单测覆盖四类协议 + IPv4/IPv6；规则生成改为结构化构造。
- **置信度**：高（代码直接可证）。

### H-07 钱包充值无支付校验：`billing:write` 可凭空增加余额

- **位置**：`internal/coreapi/billing.go:476-575`（`TopupWallet`：`amount_minor` 由请求任意指定、无外部支付凭据校验、`external_ref` 只校验长度且不落库）；`auth.go:94-112`（owner 与 billing 角色都含 `billing:write`）；`create_extra.go:189-215`（购买流量包直接从钱包扣款）。
- **前置条件**：钱包已初始化（仓库未种子钱包/商品，需运维手工初始化），故当前默认空库不可直接利用。
- **PoC**：以 owner/billing 会话或持有 `billing:write` 的 API Key：
  `POST /api/v1/billing/wallets/CNY/topups {"amount_minor":10000000000,"external_ref":"fake"}` → 余额凭空 +1 亿元 → 购买流量包。
- **影响**：财务完整性破坏；多租户/对外 API Key 场景下等于免费资源。
- **修复**：充值只能由受信支付网关回调（验签 + 幂等 external_ref + 金额/币种核对）或平台管理员双人复核；控制台角色不应拥有 `billing:write`；给 `billing_ledger` 增加 external_ref/支付流水并唯一约束。
- **置信度**：高（逻辑确定；依赖钱包初始化）。

### H-08 静态 `KVMCLOUD_CONSOLE_TOKEN` 无过期/无运行时撤销、全权

- **位置**：`cmd/control/coreapi.go:90-117`（`authenticate` 在会话/API Key 之后回退常数时间比较静态 token）、`27-32`（`consoleScopes` 含 `vms:write`、`settings:write`、`billing:write` 等）、`124-143`（`ADMIN_PASSWORD` 为空时把 console token 当 admin 初始密码）；`internal/coreapi/auth.go:356-357,409-430`（epoch 只由 `SetPassword` bump）；`config/control.env.example:41-46`（示例 `ADMIN_PASSWORD=` 与 `KVMCLOUD_CONSOLE_TOKEN=` 均为空，手工配置时容易只填后者）。
- **影响**：token 一旦泄露（日志/备份/env 读取/安装摘要），攻击者获得永久全权，改密码/禁用 admin 均不能撤销；若同时被用作 admin 初始密码，则口令与 break-glass 等价。
- **修复**：静态 token 默认关闭；启用时加独立过期时间与撤销列表（Redis/DB），并参与 epoch；发布新版本时一次性迁移并清空；不要把 token 作为管理员初始密码（缺 ADMIN_PASSWORD 时拒绝启动或生成随机密码并只打印一次）。
- **置信度**：高。

### H-09 owner 角色授予平台级 scope（多租户下越权）

- **位置**：`internal/coreapi/auth.go:94-112`（`roleScopes("owner")` 含 `platform:read`、`settings:read/write`、`nodes:enroll`）；`billing.go:34-49`（持 `platform:read` 即 `set_config('app.platform_read','true')`）；`platform_data.go:21-64`、`billing.go:230-464`（跨租户账务/租户/VM/卷查询）；`settings.go:67-118`（全局 TLS 证书热加载）；`nodesettings.go:128-223`（全局节点 NAT/公网 IP）；`enrollment.go:47-141`（为任意 cluster 签发节点接入令牌并返回可执行安装命令）。
- **前置条件**：存在“非平台租户的 owner 账号”。当前仓库没有创建租户/用户的 HTTP 接口，默认只有平台租户；但产品/Roadmap 明确多租户模型，运维 SQL 建第二个租户即可触发。
- **影响**：租户 owner 可跨租户读取财务/VM/卷、替换全平台 TLS 证书、改节点网络/公网 IP、签发节点接入令牌（进一步注册恶意节点）。
- **修复**：拆分“平台管理员”与“租户 owner”角色；`platform:read`、`settings:*`、`nodes:enroll` 只授予平台级主体；`beginPlatformRead` 除 scope 外再校验主体属于平台租户；节点/全局设置端点加平台管理员校验。
- **置信度**：高（代码确定；可利用性依赖多租户启用）。

---

## 3. Medium

### M-01 登录用户名枚举（时序）
`auth.go:145-168` 统一 401，但 `verifyPassword`（`219-268`）对不存在用户直接 `sql.ErrNoRows`，对存在用户执行 bcrypt cost 12（~200-400ms）；攻击者可按响应时间枚举账号。建议对不存在用户执行一次固定 cost 的 dummy bcrypt，或统一恒定延迟。

### M-02 登录锁定只按用户名（DoS）
`auth.go:47-50,144-151,164-177`：失败计数键为 `sha256(lower(username))`，与 IP 无关，且在密码校验前自增；匿名 6 次请求即可让 admin 锁定 15 分钟，正确密码也被拒。建议 IP+用户名双维度限速、指数退避、锁定不影响已存在会话与本机 `passwd` 通道。

### M-03 `CreateAPIKey` 未限制 scope 子集
`apikeys.go:146-187` 只对照 `apiKeyScopesAllowed` 白名单，不校验请求 scope 是否属于调用者自身 scope；`cmd/control/coreapi.go:27-32` 的静态 console token 不含 `platform:read`，却可铸造含 `platform:read` 的 API Key。建议 `requestedScopes ⊆ p.Scopes`，并对 `platform:read` 单独平台管理员校验。

### M-04 审计缺口
`auth.go:397-405` 的 `auditNoTx` 直接 `a.DB.ExecContext` 插入 `audit_logs`，但 `audit_logs` 为 FORCE RLS 且事务未 `set_config('app.tenant_id')` → INSERT 被拒；`179-182` 吞掉错误，登录审计静默丢失。`settings.go:152-181` 同样未绑定租户，TLS 上传在证书已热加载后才 503。镜像 CRUD 全链路无审计。建议统一 `beginTenant`/平台租户 GUC 后写审计；审计失败对敏感操作 fail-closed；镜像写路径补审计。

### M-05 `/agent/usage` 无认证与伪造计量
`usage.go:45-151` 仅凭 `?hostname=`，`recordUsage` 先查 VM 归属再 `set_config`，`debitFIFO` 按上报值扣流量包/记 overage；无条数/增量上限。当前默认属主连接下 RLS 会挡住（查询未绑 GUC），但换 worker/BYPASSRLS 或修复 RLS 后即可为任意 VM 伪造巨额用量（刷爆租户流量包/账单）。建议节点凭据 + 签名 + 反重放 + 单次增量上限 + 归属校验。

### M-06 公网 IP/端口转发状态与节点一致性
`nodesettings.go:234-334`：`CreatePublicIP` 只做 `ParseAddr/Is4/IsLoopback/IsPrivate/IsUnspecified`，未拒绝 link-local/multicast/CGNAT，也不校验地址库存/网关节点；`DeletePublicIP` 只置 disabled，不拒绝/清理关联转发。`portforward.go:113-160` 只校验公网 IP 属于本租户，不校验 `state='active'`，也不校验 `gateway_node_id` 与 VM 同节点；而 `enrichNATPayload` 以任务节点（VM 节点）为准（`agent_commands.go:336-392`），网关不同节点时转发不会生效。建议校验地址归属/可路由性、状态与网关一致性；禁用 IP 时级联停用转发。

### M-07 快照无配额/计费
`snapshots.go:25-137` 只校验卷状态；`001_schema.sql:265-277` 无 per-tenant 数量/空间约束，计费商品只有流量包。租户可无限创建快照占用后端存储。建议按租户限制快照数量/容量并计量计费。

### M-08 回收站/恢复状态机断裂与配额泄漏
`lifecycle.go:544-570` 把 `state` 写成 target 并清空 `pre_delete_state`，但不清 `deleted_at/purge_after`；`001_schema.sql:155-167` 的 state CHECK 不含 `restoring`；`agent_commands.go:524-550` 的 `vm.restore` 收敛要求 `state='restoring'`，实际永远匹配不到。`DeleteVM` 不释放配额/节点账本，且没有 `vm.purge` 消费者，配额永久占用。建议修正状态集合与收敛条件、引入真正的 purge worker 并释放账本。

### M-09 镜像/更新器下载校验不完整
`agentlib/imagepipeline.go:105-113` 的 curl 只有 `--proto '=https'`，没有 `--proto-redir '=https'`（重定向可降级到 HTTP）；`VerifyImage` 在 `expect==""` 时直接成功（`118-133`），源未提供 CHECKSUM 即无完整性校验；`checkURL`（`166-187`）不做 DNS 解析后的私网地址校验。`internal/updater/updater.go:399-409` 的 checksums.txt 与二进制同源，只防传输错误不防源被控。建议 `--proto-redir '=https'`；强制 sha256（缺失则拒绝或人工确认）；下载后解析 DNS/拒绝私网；发布物签名。

### M-10 重装镜像解析与 `Provisioner.BaseImage` 污染
`agent_commands.go:238-305` 的 `enrichReinstallPayload` 按 `li.name` 查 `local_images`，**没有 tenant_id 条件**（依赖 RLS），多租户/worker 连接下可能匹配到其他租户同名镜像；`agentlib/provision.go:93-100` 把 `spec.ImagePath` 直接赋给 `p.BaseImage`（跨请求共享的 Provisioner 字段），后续未带镜像路径的建机会沿用上一个租户的镜像。建议查询显式带 tenant_id、Provisioner 不保存请求级状态。

### M-11 敏感口令经 argv/日志
`cmd/control/main.go:103-151` 的 `passwd <user> <password>` 把新密码放 argv（`/proc/<pid>/cmdline`/shell history）；`enrollment.go:133-141` 把一次性 join token 明文拼进 `install_command` 返回；`agentlib/qos.go:68-73` 的 `combined()` 在错误里包含完整命令行，而 `command_loop.go` 对 `vm.reset_password` 失败会记录 `err`（含明文口令 JSON）到 journald。建议口令从 stdin/文件/交互读取，日志对命令参数脱敏（尤其 `guest-set-user-password`）。

### M-12 会话/租户生命周期不完整
`auth.go:296-344` 的 `ResolveSession` 只读 Redis 快照与 epoch，不查 `principals.disabled_at`/membership/租户状态；`apikeys.go:86-135` 只看 principal disabled，不看租户 suspended；`vm.go:186-193` 是唯一检查 `tenants.state='active'` 的 handler。仓库没有禁用/改密/改角色/删成员端点，运维只能用 SQL。建议鉴权中间件统一校验 principal/tenant 状态，提供会话/密钥撤销 API，改密 bump epoch 且撤销 API Key。

### M-13 运行角色/连接接线错误（最小权限未生效）
`cmd/control/coreapi.go:45-49,118` 只建一个 `coreDB` 同时作 `DB` 与 `AdminDB`；`install.sh:261-278` 用迁移属主 `kvmcloud` 连接。于是 `002_roles.sql` 设计的 `kvmcloud_core_api`/`enrollment` 最小权限角色未生效；`007_api_keys.sql` 的 `api_key_auth_lookup` 与 `010_platform_read.sql` 的策略只 `TO kvmcloud_core_api`，默认安装下 API Key 鉴权恒 401、`GenerateInstallToken` 因 tenant=NULL 审计被 RLS 拒而 503、登录/TLS 审计丢失、`/agent/usage` 被 RLS 挡。安全上这意味着“安全控制依赖连接角色恰好是 owner”这一偶然性；功能上多项特性不可用。建议分别为 HTTP/enrollment/worker 建立 DSN 并授予最小角色，默认安装即按设计接线。

### M-14 Agent HTTP 地址推导与安装器随机端口不一致
`cmd/agent/main.go:140`：`controlHTTP := envOr("CONTROL_HTTP_ADDR", deriveHTTPAddr(controlAddr, envOr("CONTROL_HTTP_PORT","8080")))`；`provision_loop.go:21-30` 固定拼 `http://`；`install.sh:438-462` 的 agent.env 不写 `CONTROL_HTTP_ADDR`，而控制面默认随机 20000-29000。默认部署下 Agent 连 `http://<control>:8080`（通常无人监听）→ 命令/建机通道不可用；若 8080 被本机低权用户或同网段攻击者占用，Agent 会以 root 信任其返回的“命令”（放大 C-03）。建议安装器把实际 HTTP 地址写入 agent.env，Agent 强制 HTTPS/mTLS，并校验响应签名。

---

## 4. Low

- **L-01 `/healthz` 信息泄露**：`internal/api/api.go:78-95` 无鉴权返回版本、`core_api` 状态与 `core_api_error`（可能含 DB/Redis 连接错误细节）。建议仅返回 `{"status":"ok"}` 或限制来源。
- **L-02 “隐身入口”可被绕过 + 缺安全头**：`internal/api/api.go:190-259` 先尝试静态文件，`/index.html` 直接返回控制台；`271-289` 无 CSP/X-Frame-Options/nosniff/HSTS。建议前缀模式下限制 `index.html` 与 assets 的暴露路径，补安全头。
- **L-03 会话令牌存 localStorage**：`web/src/api.js:5-8`；当前未发现 `v-html`/`innerHTML`/`eval`，XSS 面小，但一旦有注入点即可窃取 24h 会话。建议改 HttpOnly+SameSite Cookie（配 CSRF token）或缩短 TTL。
- **L-04 Redis 会话未签名/无认证**：`internal/coreapi/auth.go:71-74,303-344` 直接反序列化 Redis JSON claims；`install.sh:431` 默认 `redis://127.0.0.1:6379` 无 requirepass。能访问 Redis 者可伪造任意主体（含 platform:read）。建议 Redis ACL/密码 + 会话 HMAC 或改用签名 JWT。
- **L-05 `/control-plane/status` 信息泄露**：`internal/coreapi/controlplane.go:19-109` 向任意 `dashboard:read`（含 billing/viewer）暴露进程、主机数据目录绝对路径、Go 版本、DB 池 wait 统计、磁盘容量。建议仅平台管理员可读或裁剪字段。
- **L-06 镜像源潜在 SSRF / 平台镜像越权**：`internal/coreapi/image.go:30-39` 的 `baseURL` 允许任意 https 主机（含 IP 字面量），`138-168` 任何 `images:write` 可建自定义源，`410-477` 的 `PullLocalImage.platform=true` 只校验 `images:write` 就产出平台公共镜像（注释称“仅平台管理员”）。当前 `image.source.sync` 无 worker，暂无直接触发点；一旦补齐同步 worker，控制面将请求租户可控 URL（SSRF）。建议 URL 解析后拒绝私网/元数据地址、`platform` 标志加平台管理员校验。

---

## 5. 已核查、未成立或未单列

以下为四份报告交叉核对后认为**不应单独定级**或**当前不可利用**的点，列出以免误报：

- **SQL 注入**：未发现。全部使用 squirrel 参数绑定；`ORDER BY`/表名/列名为静态常量；`fmt.Sprintf` 只用于参数值或 URL/header，不进 SQL。
- **命令/Shell 注入**：Agent 侧 `ExecRunner` 全部 `exec.Command(字面量, args...)`、不经 shell；VM 名/MAC/IP/端口/接口名有正则或范围校验。唯一相关风险是 C-03 的“中间人注入未转义域 XML 字段”，不是传统 argv 注入。
- **直接横向 IDOR**：未发现可用“A 租户身份操作 B 租户 VM/卷/快照/网卡/公网 IP/任务”的路径；相关 SQL 基本都带 `tenant_id`，RLS 作为纵深。跨租户风险主要来自 H-09 的全局 scope 和 M-13 的角色接线。
- **更新器路径穿越/解压炸弹**：`internal/updater/updater.go:652-708` 有 zip-slip 防护、只接受常规文件、解压总量上限；未发现可利用穿越。
- **TLS 上传端点**：配对校验、大小上限、域名匹配、0600 原子落盘、不回显、env/upload 互斥均正确；问题只在“HTTP 明文传输私钥”（H-02）与审计失败（M-04）。
- **API Key 本身**：只存 SHA-256、明文仅签发一次、前缀/长度固定、不回显不入日志；问题在 scope 子集校验（M-03）与角色接线（M-13）。
- **前端 XSS**：未发现 `v-html`/`innerHTML`/`eval`/`new Function`；Vue 默认转义；Bearer 放 header、无 CORS/CSRF 风险。剩余风险是 localStorage（L-03）与无 CSP（L-02）。
- **凭据生成**：`/dev/urandom` + base64 + 过滤，不可预测；未打印到 stdout/journal（安装摘要只打印 `ADMIN_PASSWORD` 文件位置）；未在 `config/*.env.example` 中发现可用凭据；`web/dist`/`agent.exe` 未发现硬编码密钥。

---

## 6. 修复优先级建议

**P0（立即，阻断外部可利用面）**

1. 给 legacy `/api/v1` 全组加认证，或把控制面默认绑定改为 `127.0.0.1`/独立管理网，并移除 `/agent/*` 的公网可达性（C-01）。
2. Agent 通道改为每节点凭据 + mTLS/HMAC；`vm.reset_password` 明文不再进 outbox/幂等表（C-02）。
3. Agent→控制面 HTTP 改 HTTPS/mTLS；Agent 对 payload 二次校验，域 XML 结构化生成（C-03）。
4. 安装器：删除 `/tmp` 预置包分支、校验 fail-closed、加签名校验；CDN 只分发已签名 tag（C-04/C-05/C-06）。
5. gRPC 强制 TLS，Heartbeat 校验节点凭据，JOIN_TOKEN 默认 TTL + 单次（H-01）。

**P1（本周）**

6. 默认 HTTPS + HSTS/跳转；证书失败 fail-closed；凭据文件 `umask 077` + 先建后写（H-02/H-03）。
7. Resize/Migrate 检查 RowsAffected 并同步 tenant_quotas；带宽变更同步 used_min_kbps（H-04/H-05）。
8. nftables 所有协议补 saddr/daddr（H-06）。
9. 充值改为支付网关验签/管理员复核；控制台角色去掉 billing:write（H-07）。
10. 静态 console token 加过期/撤销/epoch；拆分平台管理员与租户 owner（H-08/H-09）。

**P2（迭代）**

11. 统一登录限速（IP+用户名）与恒定时间校验；审计统一绑定租户 GUC；提供会话/密钥撤销 API（M-01/M-02/M-04/M-12）。
12. 校验公网 IP/端口转发状态与节点一致性；快照配额/计费；修复回收站状态机与 purge（M-06/M-07/M-08）。
13. 镜像/更新器：强制 sha256、curl 钉死重定向协议、发布物签名；重装镜像加 tenant 条件（M-09/M-10）。
14. 默认安装按 `002_roles.sql` 使用最小权限 DSN；把随机 HTTP 端口写入 agent.env（M-13/M-14）。

---

## 附录 A：审计产物

| 文件 | 内容 |
| --- | --- |
| `.audit/auth.md` | 鉴权/会话/API Key/租户隔离，13 条（C1/H1/M9/L2） |
| `.audit/agent.md` | Agent 通道/命令执行/注入/更新器，13 条（C2/H4/M7） |
| `.audit/infra.md` | 安装器/部署/TLS/前端，14 条（C4/H3/M2/L5） |
| `.audit/logic.md` | 业务逻辑/数据层/coreapi handlers，15 条（C1/H6/M5/L3） |

> 本报告为四份分报告的合并、去重与交叉复核版本；分报告中重复的根因（如“legacy 无鉴权”“Agent 通道无认证”“登录限速”）已在合并时归并。
