# kvmcloud 业务逻辑 / 数据层 / coreapi handlers 安全审计报告

- 审计对象：`F:\my\idc.mian\kvm`（只读审计；本次仅新增本文件 `.audit/logic.md`，未修改任何源码、配置或 git 状态）
- 审计范围：`internal/store/store.go`、`internal/service/vm.go`、`internal/coreapi/` 除 `auth.go` / `apikeys.go` / `agent_commands.go` 之外的 handlers（`vm.go`、`vm_actions.go`、`lifecycle.go`、`snapshots.go`、`portforward.go`、`nodesettings.go`、`nodes.go`、`nodes_readonly.go`、`securitygroups.go`、`image.go`、`bandwidth.go`、`traffic.go`、`usage.go`、`billing.go`、`settings.go`、`create_extra.go`、`list_extra.go`、`readonly.go`、`platform_data.go`、`controlplane.go`、`metrics.go`、`tasks.go`、`audit.go`）、`internal/coredb/*.sql`、`deploy/sql/001_schema.sql`、`internal/store/migration.sql`
- 方法：逐行精读 handler → 核对 scope/租户条件/状态机/SQL 绑定/账本更新/审计写入；交叉核对 RLS 策略、数据库授权、安装器实际数据库角色；对每条给出所需 scope、前置条件与可复现请求。未采信注释中的安全声明，全部以代码实际行为为准。
- 结论：**1 Critical / 6 High / 5 Medium / 3 Low，共 15 条**（其中 #1 与 `infra.md #4` 同一信任根因，建议合并定级）。租户面 IDOR 未发现可直接利用的“A 租户 id 操作 B 租户资源”路径；跨租户风险主要来自全局 scope 授予与平台级端点，而不是漏写 `tenant_id`。

## 审计前提（影响下列条目的可利用性判定）

1. **安装器实际数据库角色**：`install.sh:261-278` 以 `kvmcloud`（非 superuser、非 BYPASSRLS，库/表属主）连接。`internal/coredb/001_schema.sql:529-552` 对所有租户表执行 `ENABLE/FORCE ROW LEVEL SECURITY`，属主同样受 RLS 约束。因此：
   - 大多数租户面 handler 在 `beginTenant` 中 `set_config('app.tenant_id', …)` 后工作正常；
   - 少数原始查询未绑定 `app.tenant_id`，在默认角色下会被 RLS 过滤为 0 行（fail-closed，功能反而失效，如 `usage.go:116-118` 与 agent 命令通道）；
   - `010_platform_read.sql` 的 `platform_read` 策略与 `007_api_keys.sql` 的 `api_key_auth_lookup` 策略都带 `TO kvmcloud_core_api`。若按 `002_roles.sql` 的设计让应用以 `kvmcloud_core_api` 登录（或运维改用超级用户/BYPASSRLS “修复”功能），这些策略才会生效——此时 #6/#7 的跨租户能力才会真正打开。
2. **租户供给**：仓库内没有创建租户的 HTTP 接口，默认只种子平台租户（`coredb.go:588-595`）。#6/#7 属“多租户启用后成立”的设计缺陷，当前单平台租户部署影响受限，但模型、RLS、API Key 都按多租户设计，运维 SQL 建第二个租户即可触发。
3. **计费模块供给**：`tenant_wallets` / `traffic_products` 无任何 API 或 seed 写入（全仓库 grep 仅见读取/更新），需要运维手工初始化后计费功能才可用。因此 #5 的前置条件是“已开通钱包/商品”。

---

## 汇总

| # | 级别 | 标题 | 主要位置 |
|---|------|------|----------|
| 1 | Critical | 重置密码明文口令进入 outbox 队列，未认证 Agent 领取端点可截获 | vm_actions.go:230-270、agent_commands.go:124-134、api.go:118-134 |
| 2 | High | 租户被停用（suspended）后仍可执行除建机外的全部操作 | vm.go:186-193、api.go:217-231、auth.go:219-269 |
| 3 | High | Resize/Migrate 丢弃容量守卫 0 行结果，且变配完全不动租户配额账本 | lifecycle.go:133-150,315-319、vm.go:573-586 |
| 4 | High | 带宽变更只改带宽策略，不同步节点/租户的 `used_min_kbps` 账本 | bandwidth.go:110-134,186-251 |
| 5 | High | 钱包充值无任何支付校验，租户 `billing:write` 可无限自增余额 | billing.go:476-575、auth.go:96-112 |
| 6 | High | `platform:read` 被授予普通租户 owner，可跨租户读取账务/租户/VM/卷 | auth.go:94-101、billing.go:34-49、platform_data.go:21-64 |
| 7 | High | owner 持有 `settings:*` / `nodes:enroll`，任意租户 owner 可改全局 TLS、节点 NAT、公网 IP、签发节点接入令牌 | auth.go:96-100、settings.go:67-118、nodesettings.go:128-290、enrollment.go:47-141 |
| 8 | Medium | 回收站/恢复状态机断裂：`restoring` 不是合法状态、`deleted_at/purge_after` 永不清理 | lifecycle.go:544-570、agent_commands.go:524-550、001_schema.sql:155-167 |
| 9 | Medium | `/agent/usage` 无认证，仅凭 hostname 即可为任意 VM 上报伪造用量（当前被 RLS 意外挡住） | usage.go:45-151、api.go:129-134 |
| 10 | Medium | 审计覆盖缺失：镜像管理全链路无审计；登录/TLS 审计因未绑定 `app.tenant_id` 恒失败 | image.go:138-477、auth.go:398-405、settings.go:154-180 |
| 11 | Medium | 公网 IP 登记不校验地址归属/网关节点，配合端口转发可抢占未登记 IP；禁用后仍可继续建转发 | nodesettings.go:234-290、portforward.go:113-128 |
| 12 | Medium | 快照无数量/容量配额与计费，可无限占用后端存储 | snapshots.go:25-137、001_schema.sql:265-277 |
| 13 | Low | 镜像源任意 https base_url 与 `PullLocalImage.platform` 缺少平台级授权（当前无 worker/被 RLS 兜底） | image.go:30-39,138-168,410-477 |
| 14 | Low | `/control-plane/status` 向任意 `dashboard:read`（含 billing）暴露进程/主机路径/DB 池信息 | controlplane.go:19-109 |
| 15 | Low | RLS 绑定不完整/角色策略不一致：隔离效果依赖连接角色，且多处以 RLS 为唯一租户条件 | billing.go:255,309,387、usage.go:116-118、010_platform_read.sql:21-35 |

---

### [Critical] 重置密码明文口令进入 outbox 队列，未认证 Agent 领取端点可截获（与 infra.md #4 同根因）

- 位置：`internal/coreapi/vm_actions.go:224-236`（生成口令并写入 outbox payload）、`vm_actions.go:262-270`（同一口令写入幂等响应）；`internal/coreapi/agent_commands.go:124-134`（按 hostname 认领任意节点的 outbox 事件）、`agent_commands.go:193-230`（payload 原样返回给调用方）；`internal/coreapi/api.go:118-134`（agent 路由组在 `identity()` 之外，完全无鉴权）；`cmd/control/coreapi.go:93-117`（authenticate 只作用于 `v1` 组）
- 根因：
  1. `ResetVMPassword` 生成的新 root 口令以明文放进 `outbox_events.payload`（`{"username":"root","password":"…"}`），也放进 `idempotency_keys.response_body`。outbox 行在 Agent 回报后只写 `published_at`，payload 永不清理（`001_schema.sql:469-484`），本仓库也没有 agent 命令/outbox 的历史清理任务。
  2. Agent 领取端点为匿名接口：`GET /api/v1/agent/commands/pending?hostname=<节点名>` 不做 Bearer/mTLS/节点凭据校验；`AgentClaimCommands` 直接按 `node_id` 领取事件并原样返回 payload（`vm.reset_password` 不在 `enrichCommandPayload` 的改写分支里）。任何能访问控制面端口的人只要知道节点 hostname，就能以该节点身份领取命令、读取口令，同时让真实 Agent 拿不到该命令（租约独占），并把任务推进到 running。
  3. 该路由与租户面、legacy 面共用同一个 HTTP 端口（默认 `:8080` 或 20000-29000 随机端口，`install.sh:378-412`，无防火墙、无代理鉴权），节点 hostname 可通过匿名 `GET /api/v1/nodes` 获取（该点已由 `infra.md #4` 记录）。
- 攻击场景/PoC：
  - 前置条件：①能访问控制面 HTTP 端口；②Agent 命令通道实际可用（若按 `004_worker_grants.sql` 配置了 `KVMCLOUD_CORE_WORKER_DSN`，或部署以 superuser/BYPASSRLS 连接；默认 `kvmcloud` 属主连接会被 RLS 挡住，见 #15）；③受害租户在攻击者轮询窗口内触发一次重置密码。
  - 操作：先 `GET /api/v1/nodes` 取 hostname，然后循环轮询
    `GET /api/v1/agent/commands/pending?hostname=<node>`；
    受害租户执行 `POST /api/v1/vms/<id>/reset-password`（`Content-Type: application/json`，`Idempotency-Key`，body `{}`）后，事件在 outbox 中可见。攻击者若先于真实 Agent 领取，即获得该 VM 的 root 明文口令（例如 `{"kind":"vm.reset_password","payload":{"vm_id":"…","username":"root","password":"R7x…"}}`），并可按响应里的 `event_id/task_id` 再调用 `POST /api/v1/agent/commands/report?hostname=<node>` 上报成功/失败，掩盖痕迹。
  - 影响：任意租户 VM 的 root 口令被未认证第三方截获 → 虚拟机完全接管；同时可领取任意建机/迁移/重装等指令（含镜像 URL、MAC、卷路径），造成租户数据泄露与建机流程 DoS。该口令还会长期留在 `outbox_events` 与 `idempotency_keys` 中（见下）。
- 修复建议：Agent 通道立即改为 mTLS/每节点短期凭据（仓库已有 `node_join_issuances`/SPKI 模型），下线 hostname 认领；口令改由 Agent 侧生成并经独立密钥通道（或 qemu-ga 一次性注入），禁止把明文写入 outbox/幂等缓存；outbox 事件完成后清理 payload 或至少对敏感字段加密并设保留期；对 `reset_password` 任务在审计中只记动作、不记口令（当前已如此），并增加口令一次性消费标记。
- 置信度：高（明文落点与匿名领取代码均确认；利用程度依赖 worker DSN/RLS 前置条件，与 infra.md #4 建议合并定级）

---

### [High] 租户被停用（suspended）后仍可执行除建机外的全部操作

- 位置：`internal/coreapi/vm.go:186-193`（唯一一处 `tenants.state = 'active'` 校验）、`internal/coreapi/api.go:217-231`（`identity()` 只验主体，不看租户状态）、`internal/coreapi/auth.go:219-269`（`verifyPassword` 只查 memberships）、`auth.go:297-344`（`ResolveSession` 不看租户状态）、`internal/coreapi/apikeys.go:86-135`（`ResolveAPIKey` 不看租户状态）
- 根因：`tenants.state` 只有 `CreateVM` 在事务内 `SELECT … WHERE id=? AND state='active' FOR SHARE`。登录、会话还原、API Key 解析、`principal()` 以及其余所有读/写 handler 完全不检查租户状态。因此平台方把租户置为 `suspended` 后，该租户的现有会话（24h 滑动续期）、新登录、新签发的 API Key 都不受影响，只有“新建虚拟机”返回 403 `tenant_inactive`。
- 攻击场景/PoC：
  - 前置条件：平台方因欠费/违规在 DB 中把 `kvmcloud_core.tenants.state` 改为 `suspended`；攻击者为该租户 owner/operator 或持其 API Key。
  - 操作（任一均可继续成功，不被停用阻止）：
    - `POST /api/v1/vms/<id>/actions/start`（开机/重启）
    - `POST /api/v1/vms/<id>/resize`、`/migrate`、`/reinstall`、`/restore`、`PUT /vms/<id>/bandwidth`
    - `POST /api/v1/vms/<id>/port-forwardings`、`POST /vms/<id>/snapshots`、`DELETE /vms/<id>`
    - `POST /api/v1/billing/wallets/<CUR>/topups`、`POST /tenants/<id>/traffic-packages`
    - `GET` 全部只读端点继续返回数据
    停用后仍可重新登录：`POST /api/v1/auth/login` 只要密码正确即签发新会话。
  - 影响：欠费/封禁租户继续消耗计算、带宽、公网与存储资源，继续对外提供端口转发，仍可充值/购买；停用机制基本失效。对多租户计费平台是直接的收入与隔离绕过。
- 修复建议：在 `identity()`（或 `principal()`）内按 `p.TenantID` 校验 `tenants.state='active'` 并缓存（Redis 短 TTL，停用时主动失效）；登录与 ResolveAPIKey 同样拒绝 suspended；`principal()` 对写权限一律再校验一次；为 `suspended` 定义明确语义（只读/全禁）并在所有 handler 生效。
- 置信度：高（代码路径与唯一校验点均已核对）

---

### [High] Resize/Migrate 丢弃容量守卫的 0 行结果，且变配完全不动租户配额账本

- 位置：`internal/coreapi/lifecycle.go:133-150`（Resize 的节点守卫 `UPDATE`，`if _, err = changed(result, err); err != nil` 只判错误不判 `bool`；纯缩容时整段被跳过）、`lifecycle.go:152-186`（VM 规格无条件写新值并建任务）、`internal/coreapi/lifecycle.go:315-319`（Migrate 目标节点预留，同样丢弃 0 行结果）、`lifecycle.go:320-338`（随后释放源节点）；配额侧：`internal/coreapi/vm.go:573-586`（只有 CreateVM 扣 `tenant_quotas`）、`lifecycle.go` 全文无 `tenant_quotas` 更新
- 根因：
  1. `changed()` 返回 `(ok bool, err error)`；两处都写成 `if _, err = changed(...); err != nil`，当守卫因超开/心跳/离线导致 `WHERE` 不满足、`RowsAffected=0` 时 `err == nil`，代码继续提交。于是“校验与写入同语句”的保护被绕过。
  2. Resize 只在 `dVCPUs > 0 || dMem > 0 || dDisk > 0` 时更新节点账本；纯缩容（三维都 ≤0）完全不更新，节点 `used_*` 永不释放。即便更新，`changed` 失败也被吞。
  3. Resize 从不修改 `tenant_quotas.used_*`；`Migrate` 允许显式 `target_node_id` 跳过 `candidateNode` 的容量预过滤，直接走上述被吞掉的 `reserveNode`。
- 攻击场景/PoC（需 `vms:write`，owner/operator）：
  1) 以极小规格创建一台 VM（如 1 vCPU/128 MiB/1 GiB），配额只扣这一点。
  2) `POST /api/v1/vms/<id>/resize`（`Authorization: Bearer <token>`、`Idempotency-Key: 0123456789abcdef`、`Content-Type: application/json`）
     ```json
     {"vcpus":4096,"memory_mib":16777216,"root_disk_gib":1048576}
     ```
     返回 202；`vms` 行被写成 4096 vCPU/16 TiB/1 PiB，任务与 outbox 已入队。节点 `used_*` 若因守卫失败为 0 行则完全不变（即使 Agent 后续热插拔失败，`agent_commands.go:470-475` 也只把 state 改回 running，不回滚规格与账本）。因此可以按 `max_vms`（默认 1000）反复建小机→变巨机，租户配额与节点四维账本都不再增长。
  3) 迁移：把 `target_node_id` 指向一台已满节点，`POST /vms/<id>/migrate`，目标预留 0 行被忽略，源节点资源被释放，VM `node_id` 直接指向目标节点 → 每次迁移净减少一份节点账本，`capacity_unavailable` 不再触发。
  - 影响：租户配额（vcpus/memory/disk）与节点四维超开账本可被任意绕过，配合 Agent 热插拔可造成宿主资源耗尽/DoS；账本损坏后调度结果不可信；`GET /tenants/<id>/quotas` 与 `/nodes/<id>/metrics` 会长期显示与实际不符。
- 修复建议：`changed` 的 bool 必须判定，0 行一律返回 409（`quota_exceeded`/`capacity_unavailable`）；Resize 在同一事务内对 `tenant_quotas` 做差量原子更新（正负都要，带 `>=0` 与 `<=max` 守卫），纯缩容也要释放节点；Migrate 显式目标节点必须走与 `candidateNode` 相同的 `nodeGuards` 并检查 0 行；失败任务回退时同时回滚规格与两份账本。
- 置信度：高（代码静态可证，且不依赖并发即可触发）

---

### [High] 带宽变更只改策略，不同步节点/租户的 `used_min_kbps` 账本

- 位置：`internal/coreapi/bandwidth.go:110-134`（仅改 `bandwidth_policies`，无 `nodes`/`tenant_quotas` 更新）、`bandwidth.go:186-251`（`reconcilePool`/`guardedPoolDelta` 只维护共享池 `guaranteed_kbps`）；账本扣减点只有 `internal/coreapi/vm.go:609-616`（CreateVM 的 `reserveNode`）与 `vm.go:573-586`（配额）
- 根因：`SetVMBandwidth` 对既有策略的 `min_kbps/max_kbps` 变更，既不调整 `kvmcloud_core.nodes.used_min_kbps`（节点 NIC 保障总量，`nodeGuards` 的 BW 维度），也不调整 `tenant_quotas.used_min_kbps`（配额 BW 维度）。只有“共享池”的 `guaranteed_kbps` 被对账。因此创建时按 `min_kbps` 预占的容量，在后续任意变更时都不会改变。
- 攻击场景/PoC（需 `vms:write`）：
  - 创建 N 台 VM（`bandwidth.min_kbps` 很小），然后逐台：
    `PUT /api/v1/vms/<id>/bandwidth`，`Idempotency-Key: <fresh>`，body
    ```json
    {"min_kbps":50000000,"max_kbps":50000000,"priority":90}
    ```
    （`priority` ≤100；>50 需要 `bandwidth:priority:high`，owner 有）→ 202。
  - 结果：`bandwidth_policies.min_kbps` 变为 50 Gbps，任务下发给 Agent 配置 `tc`；`GET /api/v1/nodes/<node>/metrics` 的 `allocated.min_kbps`、`GET /api/v1/tenants/<id>/quotas` 的 `min_kbps.used` 都保持原值。反复对全部 VM 操作即可把单节点保障带宽叠加到远超物理 NIC 上限。
  - 影响：节点带宽超开（`bw_overcommit_ratio` 与 `physical_nic_kbps` 守卫被绕过），可造成同节点其他租户的网络保障被挤占/抖动；租户 BW 配额形同虚设；共享池与裸端口混用路径还会掩盖差额。
- 修复建议：在 `SetVMBandwidth` 事务内按 `newMin-oldMin` 对节点 `used_min_kbps` 做带守卫的原子增减（源/旧池迁移同理），并对 `tenant_quotas.used_min_kbps` 做同样差量；0 行必须 fail-closed；把“策略变更”与“账本变更”放在同一事务并共享 `changed` 检查；补一条对账任务校验 SUM(policy.min_kbps) 与节点/租户账本。
- 置信度：高

---

### [High] 钱包充值无任何支付校验，租户 `billing:write` 可无限自增余额

- 位置：`internal/coreapi/billing.go:476-575`（`TopupWallet`；scope 断言在第 477 行，金额上限在 496 行，钱包 `FOR UPDATE` 在 531-534，入账在 545-548，账本在 552-556）、`internal/coreapi/auth.go:96-112`（owner 与 billing 角色都含 `billing:write`）、`internal/coredb/001_schema.sql:425-438`（`billing_ledger` 无 external_ref 列）
- 根因：接口把 `amount_minor` 直接当已收款入账：既不校验支付渠道/回调签名，也不验证 `external_ref`（该字段只做长度校验，不落库、不进审计；账本只有 `kind='topup'` 和正数金额），且没有单日/累计限额。它同时面向“外部财务系统”和普通租户用户——任何 owner 或 billing 角色成员都能调用，审计 `safe_metadata` 为 `{}`，事后无法与真实支付流水对账。
- 攻击场景/PoC：
  - 前置条件：钱包行已存在（`tenant_wallets` 无创建 API，需运维初始化；计费启用即满足）；攻击者为该租户 owner 或 billing 用户（或持有 `billing:write` 的 API Key）。
  - 操作（可无限重复，每次换一个 16+ 字符的 `Idempotency-Key`）：
    ```
    POST /api/v1/billing/wallets/USD/topups
    Authorization: Bearer <tenant-token>
    Content-Type: application/json
    Idempotency-Key: topup-0000000001
    {"amount_minor":10000000000,"external_ref":"fake-payment","note":"x"}
    ```
    返回 201 `{ledger_id…, balance_after…}`；单次上限 100 亿最小货币单位（若 USD 分为 1 亿美元），重复即可把余额刷到任意大。
  - 影响：租户凭空增发余额 → 用 `POST /api/v1/tenants/<id>/traffic-packages` 低价/免费买空流量包，账本出现无支付对应的 `topup`；对财务系统是对账黑洞与直接资金损失；若平台允许提现/退款（`refund` 类型已存在）可进一步套现。
- 修复建议：把充值改成独立信任域：仅平台财务主体或支付网关回调（HMAC 签名 + 时间戳 + 唯一支付单号）可调用，scope 不得出现在任何租户角色里；`external_ref` 必须落库并加唯一约束（同一支付单只允许入账一次）；加累计限额、风控与人工复核；审计写入 `external_ref`、支付渠道与操作者，禁止 `{}`。
- 置信度：高（逻辑确定；需要有已初始化的钱包/商品，前置条件已在“审计前提”说明）

---

### [High] `platform:read` 被授予普通租户 owner，可跨租户读取账务/租户/VM/卷

- 位置：`internal/coreapi/auth.go:94-101`（owner 的 scope 集合包含 `platform:read`；operator/viewer/billing 不含）、`internal/coreapi/billing.go:34-49`（`beginPlatformRead`：持该 scope 即 `set_config('app.platform_read','true')`）、`billing.go:230-464`（账单/订单/钱包/用量/抵扣全部平台可读）、`internal/coreapi/platform_data.go:21-64`（`ListTenants` 平台视角）、`internal/coreapi/usage.go:230-273`（按租户汇总用量）、`internal/coreapi/apikeys.go:41-53`（`platform:read` 可签发给对接密钥，签发者只需 `settings:write`→owner）
- 根因：`platform:read` 的语义是“跨租户财务对账”，但实现上只把它当作一个普通 scope，放进了每个租户 owner 的角色集合；同时 `010_platform_read.sql` 的 `platform_read` 策略对所有被列入的只读表放行 `app.platform_read='true'` 时的全部行。租户 owner 因此天然拥有平台财务视角；owner 还能把它签进长期（最长 730 天）API Key，权限生命周期与租户绑定完全脱节。
- 攻击场景/PoC：
  - 前置条件：存在两个及以上租户；应用按 `002_roles.sql` 的设计以 `kvmcloud_core_api` 连接（此时 `TO kvmcloud_core_api` 的 `platform_read` 策略生效），或部署使用 BYPASSRLS/superuser（此时 RLS 整体失效）。
  - 操作（以租户 B 的 owner 会话）：
    ```
    GET /api/v1/billing/wallets
    GET /api/v1/billing/ledger?from=2026-01-01T00:00:00Z&to=2026-12-31T00:00:00Z
    GET /api/v1/billing/orders
    GET /api/v1/billing/usage-reports
    GET /api/v1/billing/usage-summary?group_by=tenant
    GET /api/v1/tenants
    ```
    响应含 `tenant_id/currency/balance_minor/amount_minor/…`，即全平台（含租户 A）的余额、流水、订单、用量与租户清单；`platform_data.go:107-108` 还向前端暴露平台租户固定 UUID。
  - 影响：跨租户财务与业务数据泄露（客户清单、消费能力、流量使用、VM/卷规模），可用于精准钓鱼、商业间谍、针对性资源攻击；owner 可再签发 `platform:read` 长期密钥，事后仍可反复读取。
- 修复建议：从所有租户角色（含 owner）移除 `platform:read`；把平台读做成独立主体（平台租户成员或专用财务 principal），仅安装器/运维可授予；`platform_read` 策略限定到专用 DB 角色而非 `kvmcloud_core_api`；禁止租户侧 `CreateAPIKey` 签发 `platform:read`；对平台读加审计与按租户过滤的强制参数。
- 置信度：高（代码确定；可利用性依赖多租户 + 文档化角色/部署，见“审计前提”1/2）

---

### [High] owner 持有 `settings:*` / `nodes:enroll`，任意租户 owner 可改全局 TLS、节点 NAT、公网 IP、签发节点接入令牌

- 位置：`internal/coreapi/auth.go:96-100`（owner scope 含 `nodes:enroll`、`settings:read`、`settings:write`）、`internal/coreapi/settings.go:67-118`（`PutTLSSettings` 只要求 `settings:write`，`a.tls.Upload` 直接热加载全局证书）、`internal/coreapi/nodesettings.go:128-223`（`PutNodeNetwork`：155 行把会话租户强制绑成 `PlatformTenantID`，176 行写全局 `kvmcloud_core.nodes`，186-201 行把公网 IP 登记为平台租户所有）、`nodesettings.go:234-290`（`CreatePublicIP`）、`internal/coreapi/enrollment.go:47-141`（`GenerateInstallToken` 只要求 `nodes:enroll`，可为任意 cluster 签发节点接入令牌并返回可执行安装命令；此文件不在我的主审清单，跨模块列入）
- 根因：这些 handler 面向“平台管理员”，但授权仍按租户角色集合判断：owner 是租户内角色，`settings:write`/`nodes:enroll` 却是平台级能力。`PutNodeNetwork` 甚至把租户上下文改成 `PlatformTenantID`，使 RLS 对平台租户行“放行”，但调用者仍可为任意租户 owner；`PutTLSSettings` 完全无租户/平台归属校验；`GenerateInstallToken` 亦然。`CreatePublicIP` 允许任意公网 IPv4（含 169.254/100.64/组播，未做 IsMulticast/IsLinkLocal 检查）与任意已存在网关节点。
- 攻击场景/PoC：
  - 前置条件：多租户部署（见“审计前提”2）；攻击者为任一租户 owner（`settings:write`/`nodes:enroll` 为该角色固定 scope；静态 console token 也含这两个 scope）。
  - 操作：
    ```
    # 改全局节点网络（把任一节点 NAT 出口改成攻击者希望的地址/网卡）
    PUT /api/v1/nodes/<node>/network
    {"mode":"nat","public_ip":"203.0.113.10","wan_iface":"eth0","description":"x"}

    # 替换控制台 TLS 证书/域名（全局）
    PUT /api/v1/settings/tls
    {"domain":"attacker.example","cert_pem":"-----BEGIN CERTIFICATE-----…","key_pem":"-----BEGIN PRIVATE KEY-----…"}

    # 为平台集群签发节点接入令牌（installer 已配置时返回完整安装命令）
    POST /api/v1/nodes/install-token
    {"cluster_id":"00000000-0000-0000-0000-000000000002"}
    ```
  - 影响：①任一租户 owner 可改所有节点（含其他租户 VM 所在节点）的 NAT 模式/公网出口/WAN 网卡，造成租户间 NAT 中断或流量重定向；②可替换控制台证书为攻击者域名证书（钓鱼/中间人）或用非匹配证书造成全平台 TLS DoS；③可获得合法节点接入令牌，把攻击者主机注册进平台集群，参与调度（跨租户 VM 落到攻击者主机，或污染容量/触发大规模迁移）；④`CreatePublicIP` 注册任意地址（细节见 #11）。
- 修复建议：引入“平台管理员”主体/租户判定（如 `principal.TenantID == PlatformTenantID` 且显式 `platform:admin` scope），并将 `settings:write`、`nodes:enroll`、`platform:read` 从所有租户角色移除；`PutNodeNetwork`/`PutTLSSettings`/`GenerateInstallToken` 增加平台归属强制校验与审计；节点接入令牌绑定 cluster + 目标节点 + 短 TTL/一次性；公网 IP 必须对照运维 IP 库存与网关节点归属。
- 置信度：高（代码确定；多租户前提见“审计前提”2）

---

### [Medium] 回收站/恢复状态机断裂：`restoring` 不是合法状态、`deleted_at/purge_after` 永不清理

- 位置：`internal/coreapi/lifecycle.go:544-547`（计算恢复目标态）、`lifecycle.go:559-570`（直接把 `state` 写成 target 并清空 `pre_delete_state`，**不清理 `deleted_at/purge_after`**）；`internal/coreapi/agent_commands.go:524-550`（`vm.recycle` 成功把 `recycling→deleted`；`vm.restore` 成功/失败都要求 `state='restoring'`）；`internal/coredb/001_schema.sql:155-167`（state CHECK 不含 `restoring`；`vms_recycle` 索引只覆盖 `recycling/recycled`）
- 根因：API 与 Agent 回报对恢复状态机的约定不一致。`RestoreVM` 受理后立刻把 VM 置为 `pre_delete_state`（如 running）并清空 `pre_delete_state`，但 `deleted_at`、`purge_after` 保留；Agent 回报侧却假设存在一个 `restoring` 中间态，且该值不在 CHECK 约束里，任何 `WHERE state='restoring'` 永远 0 行，成功/失败回调都不会生效。另一方面 `vm.recycle` 成功后 VM 变为 `deleted`，而 `RestoreVM` 只接受 `recycling`，因此 7 天回收站窗口在删除任务完成（通常数秒）后就永久关闭。
- 攻击场景/PoC（需 `vms:write`）：
  - 删除后立即恢复：`DELETE /vms/<id>` → 202（recycling）；若在 Agent 回报前 `POST /vms/<id>/restore` → 202，返回 `state: running`，但随后 `GET /vms/<id>` 仍带 `deleted_at` 与 `purge_after`；Agent 侧成功回调因 `state='restoring'` 不匹配而不清理，失败回调同样无效（VM 在 API 视角已是 running）。
  - 等回收任务完成后再恢复：VM 变 `deleted`，`POST /restore` 恒 409，与“7 天保留期内可恢复”的产品承诺相反；由于本仓库没有 purge worker，数据会一直保留但用户无法恢复，且运行/reserved 账本与配额在软删除期间从未释放。
  - 影响：恢复失败不可见（用户以为已恢复，实际数据/状态可能不一致）；回收站软删除不可逆，删除任务后配额/节点账本永久占用；后续若实现 purge worker，运行中但保留 `purge_after` 的 VM 可能被误清理（数据丢失）。
- 修复建议：在 `vms.state` CHECK 中加入 `restoring`；`RestoreVM` 受理时置 `restoring`，由 Agent 成功回调清 `deleted_at/purge_after` 并落 target，失败回 `recycling`；`DeleteVM` 与 `vm.recycle` 成功后不要直接置 `deleted`，在保留期内保持可恢复态；软删除/恢复时同步释放/重占配额与节点账本，或明确说明账本在 purge 时释放并补齐 purge worker。
- 置信度：高

---

### [Medium] `/agent/usage` 无认证，仅凭 hostname 即可为任意 VM 上报伪造用量（当前被 RLS 意外挡住）

- 位置：`internal/coreapi/usage.go:45-87`（`AgentUsageReport` 不做 principal/凭据校验，仅取 `?hostname=`）、`usage.go:90-151`（`recordUsage` 先用未绑定租户的连接查 VM，再 `set_config`）、`usage.go:158-225`（按报告值 FIFO 扣流量包并记 overage）、`internal/coreapi/api.go:129-134`（`agentAuth` 组不在 `identity()` 下）
- 根因：
  1. 计量上报端点匿名，仅以 `hostname` 查询参数把请求映射到 `kvmcloud_core.nodes`，没有 Agent 凭据/mTLS；hostname 可通过匿名 `GET /api/v1/nodes`（见 infra #4）或正常只读接口获得。
  2. `recordUsage` 在绑定 `app.tenant_id` 之前执行 `SELECT tenant_id FROM vms WHERE id=$1 AND node_id=$2`；在默认 `kvmcloud`（FORCE RLS）连接下该查询恒 0 行，返回 `rejected/vm_not_on_node`——这使伪造当前不可用，但也说明计量功能本身是坏的。一旦部署使用 worker/BYPASSRLS 连接，或有人按“修复”把绑定顺序改掉，伪造立即生效。
  3. `INSERT … ON CONFLICT DO NOTHING` 后不检查是否真的插入，重复报告会继续走 FIFO 抵扣，用新 `report_id` 插入 `traffic_debits` 触发外键错误而不是返回 `duplicate`（功能缺陷，Agent 会无限重试）。
- 攻击场景/PoC（一旦通道可用）：
  ```
  POST /api/v1/agent/usage?hostname=<node-hostname>
  Content-Type: application/json
  {"entries":[{"vm_id":"<victim-vm-uuid>","attachment_epoch":"<uuid>",
    "sequence":9001,"egress_delta_bytes":9223372036854775807,
    "period_start":"2026-01-01T00:00:00Z","period_end":"2026-01-01T01:00:00Z"}]}
  ```
  - 无需任何 Bearer；`vm_id` 需为运行在该节点上的 VM UUID（可从受害租户的泄露面/日志/共享链接获得；不要求是攻击者自己的 VM，代码只校验 VM 属于该 node）。一次巨量 `egress_delta_bytes` 会按 FIFO 把受害租户的流量包扣空并生成巨额 `overage`，后续再换 `sequence` 可继续；也可反向通过 `period_start/end` 把用量记到任意账期。
  - 影响：计费/计量数据可被第三方伪造，受害租户流量包被清空、账单异常；攻击者亦可伪造自己租户的“用量”以消耗对手资源或制造对账纠纷。
- 修复建议：Agent 通道改为每节点 mTLS/短期令牌（与 #1 同一改造）；在认证后取节点身份并校验 `vm` 归属；先按节点授权再绑定租户；对 batch 中 deltas 设单条/累计上限与时间窗合理性校验；用 `INSERT … RETURNING xmax=0` 判断重复并返回 `duplicate`；为 usage 上报加审计与速率限制。
- 置信度：高（无认证与伪造路径确定）；可利用性：中（默认 RLS 角色下被 fail-closed，需 worker/BYPASSRLS/绑定修复）

---

### [Medium] 审计覆盖缺失：镜像管理全链路无审计；登录/TLS 审计因未绑定 `app.tenant_id` 恒失败

- 位置：
  - `internal/coreapi/image.go:138-168`（CreateImageSource）、`image.go:229-273`（Update）、`image.go:277-302`（Delete）、`image.go:306-346`（Sync）、`image.go:410-477`（Pull）——全部没有 `audit()` 调用；
  - `internal/coreapi/auth.go:398-405`（`auditNoTx` 直接 INSERT `audit_logs`，没有 `set_config('app.tenant_id')`），`auth.go:178-182`（登录路径吞掉审计错误）；
  - `internal/coreapi/settings.go:154-180`（`settingPutAudited` 同样不绑定租户；`PutTLSSettings` 在 99-108 已先让证书热生效，110-114 再因审计失败返回 503）；
  - `internal/coredb/001_schema.sql:501-513`（audit_logs 策略按 `app.tenant_id` 强制 `WITH CHECK`）、`001_schema.sql:515-525`（append-only 触发器）
- 根因：`audit_logs` 是 FORCE RLS 表，策略要求 `tenant_id = current_setting('app.tenant_id')`。走 `beginTenant` 的业务审计正常；但登录（`auditNoTx`）与 TLS 设置（`settingPutAudited`）使用独立连接且从不设置该变量，`current_setting(..., true)` 返回 NULL，`WITH CHECK` 不成立，INSERT 被 RLS 拒绝：登录审计错误被 `_ = err` 吞掉，实际从未落库；TLS 设置则出现“证书已经生效、请求却返回 503、审计没有写入”的分裂结果。镜像模块则完全未接入审计。
- 攻击场景/PoC：
  - 任意用户 `POST /api/v1/auth/login` 成功后查询 `GET /api/v1/audit-logs`（owner/operator/viewer 均可），看不到任何 `logins` 记录（登录审计缺失是确定行为）。
  - 上传证书 `PUT /api/v1/settings/tls`：证书热加载成功（`GET /settings/tls` 可见新域名），但响应 503 `transaction_retry`，审计表中无 `settings.tls`；管理员可能反复重试。
  - 创建/修改/禁用镜像源、触发同步/拉取均无审计，无法追溯谁引入了哪个源/镜像。
  - 影响：安全事件（登录爆破、证书替换、镜像源篡改）无审计证据，违反平台自身“append-only 审计”的设计目标；对合规/取证影响大。
- 修复建议：提供两个审计入口——`auditTenant(tx, …)`（事务已绑租户）与 `auditPlatform(tx, …)`（显式 `set_config('app.tenant_id', PlatformTenantID)` 或使用专用 enrollment 角色/策略），任何路径不得吞掉审计错误；登录成功/失败、TLS 变更、镜像源 CRUD/同步/拉取全部接入；补 `outcome=denied/failed` 的失败审计；为审计表增加“平台动作”策略而不是依赖单一路径。
- 置信度：高（RLS 语义 + 代码路径均确认；默认非 BYPASSRLS 部署确定触发）

---

### [Medium] 公网 IP 登记不校验地址归属/网关节点，配合端口转发可抢占未登记 IP；禁用后仍可继续建转发

- 位置：`internal/coreapi/nodesettings.go:234-290`（`CreatePublicIP`：只做 `ParseAddr`/Is4/IsLoopback/IsPrivate/IsUnspecified，未校验 IsLinkLocal/IsMulticast/CGNAT，未对照节点或 IP 库存，`gateway_node_id` 任意）、`nodesettings.go:292-334`（`DeletePublicIP` 只置 disabled，不清理/拒绝关联转发）、`internal/coreapi/portforward.go:113-160`（只校验公网 IP 属于本租户，不校验 `public_ips.state='active'`，也不校验 `gateway_node_id` 与 VM 节点一致；NAT payload 发到 **VM 所在节点**）
- 根因：公网 IP 被视为租户可自行登记的元数据，而不是受控的提供商资源；地址唯一约束只能防重复，不能防“先占”。端口转发把任意已登记地址的 DNAT 规则推到 VM 节点，形成“租户声明地址 + 自己 VM”的转发链；禁用 IP 只是状态位，转发创建路径不检查状态。
- 攻击场景/PoC：
  - 前置条件：租户 owner（`settings:write`）；目标地址尚未在 `public_ips` 中登记（默认安装 `nodes.public_ip` 为空，管理员常未登记）；VM 位于该地址实际路由到的节点或攻击者可控节点。
  - 操作：
    1) `POST /api/v1/public-ips`
       ```json
       {"address":"203.0.113.10","gateway_node_id":"<任意真实节点 uuid>","description":"x"}
       ```
       返回 201；若该地址是节点自身/提供商尚未登记的公网 IP，则被租户“先占”（`address UNIQUE` 也阻止管理员之后登记）。
    2) `POST /api/v1/vms/<attacker-vm>/port-forwardings`
       ```json
       {"public_ip_id":"<上一步 id>","protocol":"tcp","external_port":22,"internal_port":22}
       ```
       返回 202；Agent 在 VM 节点安装 DNAT，把 `<public ip>:22` 转发到攻击者 VM。
  - 影响：抢占/劫持提供商或其他租户尚未登记的公网地址与端口（入站连接被转到攻击者 VM）；`169.254.0.0/16`、`100.64.0.0/10`、组播地址也可登记，可能被 Agent 渲染进 nft 规则；`DeletePublicIP` 后旧转发仍可新建/继续存在，禁用语义失效。
- 修复建议：公网 IP 只能由平台管理员从受控库存登记，校验 `address` 属于对应节点且该节点确实承载该地址；拒绝 link-local/CGNAT/multicast/保留地址；端口转发创建时要求 `public_ips.state='active'` 且网关节点与 VM 节点一致；禁用 IP 时同事务删除/停用其所有转发并下发 Agent 收敛。
- 置信度：中（代码逻辑确定；是否需要“地址实际路由到该节点”取决于部署网络，但地址抢占与禁用绕过本身可确定复现）

---

### [Medium] 快照无数量/容量配额与计费，可无限占用后端存储

- 位置：`internal/coreapi/snapshots.go:84-87`（只校验卷状态 available/attached）、`snapshots.go:25-137`（无配额/数量/计费校验）、`internal/coredb/001_schema.sql:265-277`（`volume_snapshots` 无 per-tenant 数量或空间约束）、`001_schema.sql:345-353`（计费商品只有流量包，无快照计费）
- 根因：快照的 `retained_bytes` 只由 Agent/worker 回填，受理时不预估、不限额；租户配额五维（vm/vcpu/mem/disk/min_kbps）不含快照空间；`volumes:write` 用户可按不同 `Idempotency-Key` 无限创建快照。`tasks_volume_mutation` 唯一索引只保证同一卷同时一个活跃任务，不限制历史总数。
- 攻击场景/PoC（需 `volumes:write`）：
  - 先创建/持有任意 available 卷（建机自带根卷），然后循环：
    ```
    POST /api/v1/volumes/<volume-id>/snapshots
    Idempotency-Key: snap-000000000001
    {"name":"s1"}
    ```
    每次返回 202，按 volume UUID 生成后端快照；重复 N 次即可在 Agent 存储池堆积 N 份保留数据，而配额/账本/账单均无记录。
  - 影响：单租户可耗尽节点存储，导致同节点其他租户建机/快照失败（跨租户 DoS）；存储成本无计费，属于“资源超开 + 计费逃逸”。
- 修复建议：为快照增加租户/卷维度的数量与 `retained_bytes` 配额（受理时预占、删除/失败时释放），纳入账单（按 GiB·天或快照大小计费）；对同卷快照设上限并限制创建速率；Agent 回报 `retained_bytes` 后校验并回写配额。
- 置信度：中（滥用路径确定；实际存储占用取决于 Agent 实现，但受理侧无任何限制是确定的）

---

### [Low] 镜像源任意 https base_url 与 `PullLocalImage.platform` 缺少平台级授权（当前无 worker/被 RLS 兜底）

- 位置：`internal/coreapi/image.go:30-39`（`baseURL` 正则允许任意 https 主机/IP，不限制内网/元数据地址）、`image.go:138-168`（`images:write` 即可创建自定义源）、`image.go:306-346`（同步任务入队）、`image.go:410-477`（`PullLocalImage`：`request.Platform=true` 时把 `local_images.tenant_id` 置 NULL，注释称“仅平台管理员 scope 可达”，实际只校验 `images:write`）
- 根因：设计上由“源同步 worker”抓取 `base_url` 目录、由镜像 worker 写 `storage_ref`，但本仓库中 `image.source.sync` 没有消费者（全仓库仅 `image.pull` 有 Agent 实现），因此租户可控的 `base_url` 目前不会触发服务端请求；`local_images_write` 的 RLS `WITH CHECK (tenant_id = app.tenant_id)` 也会拒绝 `tenant_id=NULL` 的插入（非 BYPASSRLS 部署返回 503）。一旦按注释补齐同步 worker，或部署使用 BYPASSRLS/超级用户，`base_url` 就成为控制面 SSRF（可打内网 https/169.254.169.254 等），`Platform=true` 则允许任意租户 operator 发布全局公共镜像（跨租户镜像投毒）。
- 攻击场景/PoC（未来/特定部署）：`POST /api/v1/image-sources` body `{"name":"evil","kind":"custom","base_url":"https://169.254.169.254/latest/","domain_allowlist":["169.254.169.254"],"egress_bytes_limit":1048576,"priority":100}` → 201；调用 `/image-sources/<id>/sync` 后，若 worker 实现即由控制面发起内网请求。`POST /local-images/pull` `{"remote_image_id":"…","os_type":"linux","platform":true}` 在 RLS 失效时会把镜像登记为平台公共镜像，其他租户建机可命中。
- 影响：潜在 SSRF/元数据窃取与跨租户镜像投毒；当前不可利用，但代码与注释的安全假设不成立，修复时容易误开。
- 修复建议：镜像源创建/同步/平台镜像发布只允许平台管理员；`base_url`/`download_url` 增加 IP 与域名允许列表（拒绝私网、link-local、CGNAT、元数据地址，解析后二次校验）；禁止租户请求携带 `platform:true`；`local_images` 的 INSERT 显式带 `tenant_id` 并保持 RLS 策略；实现同步 worker 前先做 SSRF 评审。
- 置信度：高（代码与缺失 worker 已确认；利用条件为未来实现或 RLS 失效）

---

### [Low] `/control-plane/status` 向任意 `dashboard:read`（含 billing）暴露进程/主机路径/DB 池信息

- 位置：`internal/coreapi/controlplane.go:19-109`（`principal(c, "dashboard:read", true)`；返回 `dataDir()` 绝对路径、Go 版本、CPU/内存/线程/fd、DB 连接池 wait 统计、磁盘容量）、`internal/coreapi/auth.go:105-109`（viewer/billing 也含 `dashboard:read`）
- 根因：内控/自监控端点与业务只读使用同一 scope，未区分平台运维角色；返回值包含主机文件系统路径与进程级指纹。
- 攻击场景/PoC：任意 viewer/billing 会话 `GET /api/v1/control-plane/status` → 获得数据目录路径（如 `/var/lib/kvmcloud`）、Go 版本（可匹配已知漏洞）、DB 池 `wait_count/wait_duration`（可用于判断负载并选择 DoS 窗口）、磁盘剩余空间。配合其他信息可提高对宿主的定向攻击成功率；单独不构成直接入侵。
- 影响：低危信息泄露（部署路径/版本/负载指纹）。
- 修复建议：改为平台管理员专属 scope；或仅返回脱敏后的聚合指标（去掉路径、Go 版本、fd/线程、池细节）；对 `/healthz` 的同类泄漏（infra #11）一并收敛。
- 置信度：高

---

### [Low] RLS 绑定不完整/角色策略不一致：隔离效果依赖连接角色，且多处以 RLS 为唯一租户条件

- 位置：`internal/coreapi/billing.go:255,309,343-345,387-390,438-441`（平台报表查询无显式 `tenant_id`，完全依赖 RLS）、`internal/coreapi/usage.go:116-118`（绑定前读 vms）、`internal/coreapi/nodesettings.go:103-106`（原始 SQL 读 `public_ips`，未 `beginTenant`）、`internal/coredb/010_platform_read.sql:21-35`（`platform_read` 仅 `TO kvmcloud_core_api`）、`internal/coredb/007_api_keys.sql`（`api_key_auth_lookup` 同样带 `TO`）、`install.sh:261-278`（应用实际以 `kvmcloud` 属主连接，不是 `kvmcloud_core_api`）
- 根因：项目同时存在“handler 显式 tenant_id”和“只靠 RLS”两种隔离方式，而 RLS 策略又按角色 `TO kvmcloud_core_api` 分化。默认安装用 `kvmcloud`（策略不匹配 → 平台读/API Key 策略不生效，RLS 反而把部分功能挡住），文档化加固部署用 `kvmcloud_core_api`（策略生效，但 owner 的 `platform:read` 打开跨租户读）。这使“RLS 兜底”在不同部署下行为相反，也让代码审查难以判断真实隔离效果。
- 攻击场景/PoC：不是单点漏洞，而是可被部署选择放大的系统性风险：
  - 若运维为“修复”agent 通道/API Key 而把 DATABASE_URL 换成 superuser/BYPASSRLS，所有仅靠 RLS 的查询（账单列表、usage 查询等）立即变成跨租户可读；#6/#7 也全部变为无条件可利用。
  - 若使用 `kvmcloud_core_api`，`platform:read` 生效（见 #6），而普通租户连接不设置 `app.platform_read` 时仅本租户——需要保证该变量绝不被普通请求设置（目前由代码控制，可接受，但缺少测试）。
  - 默认 `kvmcloud` 下，agent 命令/usage/平台读等功能 fail-closed，运维很容易选择“放宽角色”而不是修代码。
- 影响：安全边界随部署漂移；错误的“修复”会直接摧毁租户隔离（横向越权/跨租户数据泄露）；排障与合规验证困难。
- 修复建议：所有租户表查询一律显式带 `tenant_id`（RLS 做第二层）；平台读使用专用 DB 角色 + 专用 principal，不要复用租户连接角色；为 RLS 建立集成测试矩阵（属主/`kvmcloud_core_api`/BYPASSRLS 三种角色 × 有/无 platform_read × 跨租户）；禁止 superuser/BYPASSRLS 作为应用连接；把 `install.sh` 的应用角色切换到 `kvmcloud_core_api` 的 LOGIN 成员并补齐迁移角色分离。
- 置信度：高（部署角色与策略 TO 子句均已核对；实际影响取决于部署选择）

---

## 跨模块与“已覆盖/不重复”说明

1. **未认证 legacy `/api/v1` + store.go 无租户概念（已由 `infra.md #4` 覆盖，不重复计数）**：`internal/api/api.go:97-132` 的 nodes/pools/policies/agent 路由没有 identity 中间件；`internal/store/store.go` 的全部方法（`CreatePolicy:736-830`、`RequestBorrow:873-970`、`ListPolicies:855-865` 等）既无 `tenant_id` 参数，也直接操作无 RLS 的 `public.*` 表（`deploy/sql/001_schema.sql`、`internal/store/migration.sql`）。因此该匿名暴露面可读写任意租户的 legacy 池/策略账本。本报告确认了 store.go 侧的租户盲区，具体利用与修复见 infra #4。
2. **`internal/service/vm.go` 当前不可达**：`NewVMService`/`NewLifecycleAPI` 只在 `internal/api/vm_lifecycle.go` 定义，`cmd/` 下无任何实例化或 `Register` 调用（grep 确认）。其 `ResizeVM:496-543` 采用“先释放旧规格→再 PlaceVM 新规格→失败补偿”的非事务流程，若未来挂载，在进程崩溃/并发下会留下账本悬空；建议挂载前改为单事务原子换容。`internal/store.Store.PlaceVM`/`ReleaseVM` 的 `GREATEST(...,0)` 会掩盖账本下溢，也不适合多租户 HTTP 层直接使用。
3. **`agent_commands.go`（不在本人主审清单）**：其 `AgentCommandReport:396-493`、`convergeKindStates:496-595` 与 `convergeCreateState:603-660` 存在状态机/RLS 问题（如 `restoring` 永不匹配、`vm.resize` 失败只回状态不回滚规格/账本），已在 #1/#8/#15 中以依赖方式指出；其 hostname-only 鉴权由 infra #4 定级。`auth.go` 的登录失败计数行为（每次尝试都 INCR）由 infra #9 覆盖。
4. **scope 定义在 `auth.go:94-112`**（本应排除），但 #6/#7 的根因就在该函数，无法在不引用它的情况下说明授权链，故按跨模块引用列出。

## 已核查且未发现可利用问题的方向（避免误报）

- **SQL 注入**：租户面所有用户输入均走 squirrel 参数绑定；`ORDER BY`/`GROUP BY`/表名/列名全部为静态字符串；唯一的字符串拼接是 `usage.go:239-260` 的 `group_by`（`switch` 白名单）与 `image.go:332,340,471`（写入 `safe_result` 的**参数值**，不是 SQL 文本）；`image.go:556-560` 的 `LIKE` 使用参数绑定，仅 `%/_` 通配符影响结果集，且外层有 500 条上限。未发现 SQLi。
- **IDOR/租户隔离（租户面）**：逐 handler 核对后，VM/volume/snapshot/nic/public_ip/task/port-forwarding/security-group/network 的最终 SQL 均带 `tenant_id` 或通过带租户条件的子查询/连接限定；`GetTrafficPackages`/`GetTenantQuotas`/`PurchaseTrafficPackage` 还会显式比较路径租户与 `p.TenantID`。未发现“A 租户 id 操作 B 租户资源”的直接路径；跨租户风险集中在 #6/#7 的全局 scope 与 #11/#15 的部署/RLS 条件。
- **分页/DoS**：`ListVMs` limit ≤500、`ids` ≤100；billing keyset limit ≤200；audit ≤500；image 列表硬上限 200/500；时间窗 ≤366 天；`ListTasks`/`ListVolumes` 固定 200。未发现无上限分页；`GetUsageSummary` 固定 `LIMIT 200`。
- **路径穿越/RCE**：`local_images.storage_ref` 由 `images/<uuid>.qcow2` 正则约束且仅 image worker 列可写；快照 `backend_ref` 由 Agent 按快照 UUID 生成，不接受请求路径；VM 动作全部是枚举指令 + outbox，无命令拼接。`ResetVMPassword` 的随机口令字符集安全（`vm_actions.go:151-164`）。
- **SSRF**：真正会发起 HTTP 抓取的镜像同步 worker 在本仓库不存在（`image.source.sync` 无消费者），租户可控 `base_url` 当前不可利用；潜在的 `remote_images.download_url` 由 003/平台预置写入，租户无 INSERT 授权。故仅列 #13 为潜在项。
- **错误信息泄漏**：`databaseError` 固定返回 `transaction_retry`/`resource_conflict`，不回传 SQL/驱动文本；`failWithDetails` 仅用于 422 字段级校验。未在 coreapi 发现数据库错误文本外泄（`/healthz` 的泄漏已由 infra #11 覆盖）。
- **敏感字段回显**：ResetVMPassword 按设计只回显一次（但存在 #1 的落库问题）；CreateVM 不接受 password/私钥；`strictJSON` 拒绝未知字段；审计 metadata 固定 `{}`。

## 结论

- 本次审计最需要优先处理的是 **#1（明文口令 + 匿名 Agent 通道，和 infra #4 合并处理）**、**#3/#4（账本校验被吞/不同步造成的配额与超开绕过）**、**#5（钱包可自增余额）**。
- 对租户面“经典 IDOR”检查结果是正向的：资源级 SQL 基本都带租户条件，RLS 也能在默认角色下兜底（但会 fail-closed，见 #15）；真正的跨租户风险来自**全局 role scope 与平台级端点**（#6/#7），建议从角色模型上拆分平台管理员与租户 owner，而不是继续在 handler 里补校验。
- 所有结论基于当前工作区源码静态分析（未启动服务、未连接数据库）；`internal/api`、`auth.go`、`apikeys.go`、`agent_commands.go` 仅作跨模块引用，未在此重复计分。
