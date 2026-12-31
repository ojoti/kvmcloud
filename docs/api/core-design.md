# KVMCloud 核心 API 与安全基线

## 交付边界

- API 契约：`docs/api/core-openapi.yaml`，覆盖本文 12 个模块。
- 完整基线 DDL：`internal/coredb/001_schema.sql`；最小 HTTP/接入角色：`002_roles.sql`。由 `coredb.MigrateCore` 在主控启动时幂等执行（`KVMCLOUD_CORE_MIGRATE`，迁移账号需 CREATEROLE）。
- 可编译核心骨架：`internal/coreapi/`，实现 `CreateVM`、`GenerateInstallToken`、`GetVMBandwidthMetrics` 及 12 模块全部写路径 + 控制台只读端点。
- 这是独立的 `kvmcloud_core` schema，不是现有 `public.*` 的增量迁移。
- 挂载方式：与 legacy 引擎共享 :8080（`coreapi.API.Register` 注入 legacy Server）；legacy 的 VM 写路径（POST /vms 等）已让位，旧数据经 `GET /api/v1/legacy/vms` 只读可见。
- 其余模块交付 API、表结构、事务/状态机约束，不假称已有完整 Agent 实现。
- 旧 `internal/api`、`internal/service` 及旧 OpenAPI 中的密码、SSH、公网免鉴权等行为不属于此安全基线；正式切换前必须关停旧入口。

## 契约要点（对接模块）

- **凭据通道**：创建请求禁止携带 password/私钥（`DisallowUnknownFields` 直接 400）；
  初始凭据由客户在来宾系统或 ssh_public_keys（公钥非机密，Cloud-Init 注入）交付；
  重置密码为独立端点，新口令一次性返回（幂等重放同值），审计不含凭据。
- **电源控制**：`POST /vms/{id}/actions/{start|stop|reboot}?hard=` 类型化枚举指令；
  202 时 VM 状态不变，完成条件 = Agent 侧 qemu 状态回报收敛（回报通道落地前由
  `desired_version` 标记意图）。
- **capabilities**：`GET /vms` 列表项与 `GET /vms/{id}` 详情返回状态驱动能力位
  （power/reset_password/reinstall/resize/migrate/bandwidth/delete/restore），
  客户区据此自动隐藏按钮。
- **状态同步**：`GET /vms?ids=a,b,c`（≤100）按已知 ID 精确批查，绕开最近 200 条
  列表窗口；列表外实例标记 unknown，不误判删除。
- **回收站**：`DELETE /vms/{id}` 进入 `recycling`，节点确认后进入 `deleted`。
  默认列表排除 `deleted` 和 `recycled`，用 `GET /vms?state=deleted` 单独查询回收站。
  列表和详情均返回 `purge_after`，仅 `deleted` 且未到期时 `capabilities.restore=true`。
  `POST /vms/{id}/restore` 受理后进入 `restoring`，节点成功后才转 `running` 或 `stopped`。
  同名新实例存在时恢复冲突，旧实例到期清理不受影响。
- **IPv4 分配**：网络设置 `ipv4_cidr` 时，建机事务在各 `/24` 中取 `.10` 至 `.249`。
  小于 `/24` 的地址池从子网偏移 10 开始，`/29`、`/30` 从偏移 2 开始，跳过网络、网关和广播地址。
  地址耗尽返回 `409 ipv4_pool_exhausted` 并回滚预留；未配置 CIDR 才使用 DHCP。
  Agent 收到 `private_ipv4` 和 `private_ipv4_cidr`，以首个主机地址作为网关和 DNS；旧命令缺少前缀时使用 `/24`。
- **带宽生效确认**：`GET /vms/{id}/bandwidth` 返回主网卡出站期望值 `desired`。
  `applied` 仍为 null，`applied_at` 是最近成功的调整任务时间；最新调整任务未成功或没有任务时 `stale=true`。
- **422 details**：声明式入参校验错误带字段级 `error.details`
  （如 `{field:"bandwidth.min_kbps",reason:"must_be_lte_max_kbps"}`）；
  5xx/数据库错误不携带。
- **任务保留期**：任务表建议保留 ≥30 天（TASK_RETENTION_DAYS，清理 worker
  后续版本）；幂等响应缓存 24h，过期后无法重放。

## 1. REST API 契约

统一前缀 `/api/v1`；HTTPS；UUID 标识符。OIDC 验签或高熵 API Key 鉴权后注入 `Principal`，禁止信任请求体/请求头传入的租户身份。
OIDC 必须校验签名算法白名单、issuer、audience、exp、nbf；API Key 只保存 SHA-256，校验到期、撤销、成员关系和作用域。
`nodes:enroll` 必须来自平台管理员身份，不允许租户自行声明。平台接口与租户接口使用独立数据库角色。

写请求必须拒绝未知 JSON 字段，并在网关限制正文、速率和连接数。禁止 `password`、`root_password`、SSH 凭据、命令、脚本、任意 XML、文件路径、镜像下载 URL。
这里不提供任何“重置 Root 密码”接口。初始化访问凭据由客户在来宾系统或独立的密钥交付通道处理，不进入本平台控制 API/任务/事件。

除安装凭证签发外，写接口要求 `Idempotency-Key: <16..128 ASCII>`。作用域为租户、主体、HTTP 方法、规范化资源路径；保存规范化请求摘要及原响应至少 24 小时。
同键同体重放原响应，同键异体返回 `409 idempotency_conflict`。权限检查在重放之前；原请求最终状态仍通过任务查询。
凭证签发每次生成新令牌，不缓存可重放的明文凭证，不接受幂等头。

所有底层变更返回 `202 {vm_id?, task_id, state:"pending"}`，附 `Location: /api/v1/tasks/{task_id}`。任务创建与 Outbox 同事务；`202` 不代表 Agent 已经执行。
购买流量包在数据库内完成，返回 `201`，不伪造无意义的 Agent 任务。安装凭证返回 `201`。
错误格式：`{"error":{"code":"quota_exceeded","request_id":"UUID"}}`；不向客户返回 SQL、驱动错误、栈、宿主路径。

| 模块 | 路由 | 输入与结果 |
| --- | --- | --- |
| 1. 端口带宽 | `PUT /vms/{vm_id}/bandwidth` | 仅 `min_kbps,max_kbps,shared_pool_id,priority`，替换主网卡 egress 期望策略，202 |
| 2. 四维调度 | `POST /vms` | `name,image_id,network_id,vcpus,memory_mib,root_disk_gib,bandwidth`，202 |
| 3. 只读监控 | `GET /nodes/{id}/metrics` | 平台 `nodes:read`；缓存的四维物理用量、分配量、采样时间、stale |
| 3. 租户配额 | `GET /tenants/{id}/quotas` | 必须与当前租户一致；读取已聚合配额快照，非修改配额接口 |
| 3. 带宽监控 | `GET /vms/{id}/bandwidth-metrics` | 鉴权后 Redis GET，入/出 kbps、egress 字节、时间序列、stale |
| 3. 总览 | `GET /dashboard/summary` | 当前租户聚合；管理员聚合使用另一个受控读模型，不接受任意 tenant_id |
| 4. 安全接入 | `POST /nodes/install-token` | 当前固定 503；短期令牌尚未接入 gRPC 注册与 Agent 凭据签发 |
| 5. 流量包 | `POST /tenants/{id}/traffic-packages` | `product_id,quantity`；服务端定价、锁钱包、扣余额、订单/包/账本同事务，201 |
| 5. 余额查询 | `GET /tenants/{id}/traffic-packages` | 有效包、余量、购买/到期时间；字节和金额用十进制字符串 |
| 6. NAT | `POST /vms/{vm_id}/port-forwardings` | `public_ip_id,protocol,external_port,internal_port`；目标 IP 从主网卡取，202 |
| 6. NAT 查询/删除 | `GET /vms/{vm_id}/port-forwardings`、`DELETE /vms/{vm_id}/port-forwardings/{id}` | 删除也经任务确认后释放公网端口唯一占用 |
| 7. 变配 | `POST /vms/{id}/resize` | 新 CPU/内存/磁盘期望值、`allow_shutdown`；未授权关机绝不自动关机，202 |
| 8. 扫描 | `POST /nodes/{id}/adoption-scans` | 平台权限；空对象；Agent 只读枚举，202；扫描结果从任务安全结果读取 |
| 8. 纳管 | `POST /vms/adopt` | 平台权限且有目标租户上下文；`node_id,scan_task_id,domain_uuid,network_id,name,bandwidth`，202 |
| 9. 安全组 | `PUT /vms/{vm_id}/security-groups` | `groups:[{id?,name,rules:[...]}]`；规则仅类型化 allow 规则；原子替换绑定和策略，202 |
| 10. 快照 | `POST /volumes/{id}/snapshots`、`DELETE /snapshots/{id}` | 创建仅传 `name`，一致性为 `crash`；托管 qcow2 系统盘须关机，202 后查询任务结果 |
| 11. 热迁移 | `POST /vms/{id}/migrate` | `target_node_id,mode:"live"`；目标二次预留和两端 fencing，202 |
| 11. 回收站 | `DELETE /vms/{id}` | 无正文；标记 recycling/deleted_at/purge_after，不立刻释放容量，202 |
| 11. 恢复 | `POST /vms/{id}/restore` | 保留期内恢复；状态检查，202 |
| 12. 审计 | `GET /audit-logs` | 当前租户；时间范围、动作、资源、游标；响应不含请求正文或凭证 |
| 13. 镜像源列表 | `GET /image-sources` | 平台预置（`platform=true`）与本租户源；含目录总数、有校验值数与本租户最近同步状态，不含 URL、allowlist |
| 13. 镜像源管理 | `POST /image-sources` | HTTPS 目录地址，允许 `24.04/` 版本路径；白名单必须包含源主机名，201 |
| 13. 镜像源配置 | `GET /image-sources/{id}` | 仅本租户且需 `images:write`；返回编辑配置，含目录地址和白名单 |
| 13. 镜像源状态 | `PUT /image-sources/{id}`、`DELETE /image-sources/{id}` | 仅本租户源；可改优先级、启停、白名单、单文件上限与备注。DELETE 为软停用，保留已下载镜像，204 |
| 13. 同步目录 | `POST /image-sources/{id}/sync` | 仅已启用的可见源；同一租户、同一源复用未结束任务，202。结果含 `image_source_id`、`image_count`、`checksum_count`、`summary` |
| 13. 远程目录 | `GET /remote-images` | `q` 匹配名称、版本、来源；按 `source_id/arch/format` 过滤、`limit/offset` 分页，返回来源、校验值及总数 |
| 13. 发起镜像拉取 | `POST /local-images/pull` | `remote_image_id,os_type,node_id?`；无 SHA-256 不入队。同节点同名不同镜像返回 409；迁移 022 允许同一远程镜像在不同节点独立拉取和重试，202 |
| 13. 本地镜像列表 | `GET /local-images` | 当前租户本地镜像（含平台）；含来源、远程镜像 ID、节点、状态、错误码和更新时间；不含 storage_ref |
| 通用任务 | `GET /tasks/{id}` | 当前租户；state/progress/error_code/safe_result；绝不返回原始命令负载 |

请求示例：

```json
{
  "name": "web-01",
  "image_id": "11111111-1111-4111-8111-111111111111",
  "network_id": "22222222-2222-4222-8222-222222222222",
  "vcpus": 4,
  "memory_mib": 8192,
  "root_disk_gib": 80,
  "bandwidth": {
    "min_kbps": 10000,
    "max_kbps": 100000,
    "shared_pool_id": null,
    "priority": 50
  }
}
```

单位固定：CPU 为 vCPU，内存 MiB，存储 GiB，带宽十进制 kbps，计费流量为整数 bytes；`kbps = bytes/second * 8 / 1000`，不要误用 1024。
`priority` 越大越优先，范围 0..100；实际可使用的优先级还必须受套餐/租户权限限制，不能靠自行填 100 获得跨租户抢占权。
所有列表使用稳定游标 `(created_at,id)`，默认 50、上限 200。跨租户资源一律 404；权限不足 403；未登录 401；参数非法 422；状态/容量/唯一端口冲突 409；依赖不可用 503。

## 2. 数据库与四维原子事务

DDL 涵盖身份、成员、API Key、接入记录、集群/节点、租户配额、镜像/网络、VM/网卡、带宽池/策略/租约、
资源预留、卷/快照、公网 IP/NAT、安全组、流量商品/钱包/订单/流量包/计量/扣减/账本、任务/Outbox、幂等与审计。
所有租户子资源用 `(tenant_id,id)` 外键阻止跨租户引用，并启用 FORCE RLS。
`nodes` 等平台资源不使用租户 RLS；仅向 HTTP 角色开放调度所需容量列的 UPDATE。

执行顺序：迁移拥有者执行 `001_schema.sql`，角色管理员执行 `002_roles.sql`（随后立即 `003_images.sql`——它创建镜像模块表、`kvmcloud_core_image_worker` 角色并完成列级授权）。
另外创建独立的 LOGIN 身份并授予相应 NOLOGIN 组角色；凭据来自 Secret Manager，不写入迁移。
不要让 HTTP 身份拥有 schema/table、SUPERUSER、BYPASSRLS、CREATEROLE 或任一特权 worker 角色。
DDL 不是幂等脚本：版本管理器执行一次，并记录 checksum；已有 public schema 需另写数据回填迁移。

每个租户事务使用参数化 `set_config('app.tenant_id', tenantUUID, true)`；只能从已认证主体取值；连接池严禁使用非 LOCAL 的 SET。
RLS 只提供纵深防护，不把“允许任意 SQL 的不可信客户”变成安全客户，因为相同 DB 角色本身可设置自定义 GUC。

`CreateVM` 实际代码路径：

```text
BEGIN READ COMMITTED
  SET LOCAL tenant / lock_timeout / statement_timeout
  校验 active 租户、镜像权限/大小、网络归属及集群
  插入 (tenant,principal,operation,key)；冲突则锁定并比较摘要/重放
  UPDATE quota ... WHERE 五项 used+requested <= max
  UPDATE shared_pool ... WHERE guaranteed+leased+new_min <= capacity
  SELECT 满足四维和心跳约束的节点 FOR UPDATE SKIP LOCKED
  UPDATE node ... WHERE 四维 used+requested <= floor(physical*ratio)
  INSERT VM、NIC、QoS、根盘元数据、resource_reservation(held)
  INSERT task(pending)、outbox、accepted audit
  保存幂等响应
COMMIT
返回 202，不在 Handler 发布 NATS 或访问 Agent
```

`image_source_name`（可选）：`POST /vms` 传入镜像源规范名时，CreateVM 校验该源对当前租户可见（平台源或本租户源）且 `state='active'`，并把规范名落库；Agent 端镜像流水线据此选择本地镜像或发起 `image.pull` 任务。

镜像拉取路径（Agent 侧，`image.pull` 任务）：

```text
校验下载 URL 域名 ∈ 源 allowlist（非白名单域一律拒绝）
HTTPS 下载到临时目录 → 限制并发/大小 → qemu-img info 校验格式
qemu-img convert → 目标盘存储路径（storage_ref 只能由镜像 worker 角色回报）
cloud-init 镜像注入 meta-data/user-data（不落命令行）
回报 size_bytes/observed_sha256/observed_version → local_images → done
```

所有资源写路径锁顺序统一为：租户 quota -> pool UUID 升序 -> node UUID 升序 -> VM/卷元数据；
预读版本不可代替锁定后的复核。同 VM 的部分唯一任务索引包括 `unknown`，避免未决任务与新指令重叠。
SQL 参数绑定，容量乘法转 numeric 后 floor，避免 Go float64 舍入；不是“先 SELECT 校验，再用另一个连接扣减”。

HTTP/连接在 COMMIT 回执前断开时结果可能已提交，返回 503 后客户端必须使用原幂等键重试；不能无条件补偿预留。
节点忙导致 SKIP LOCKED 暂无可用行返回 409，可短暂退避；不可把它当成容量永久耗尽。
资源比率调低也必须受 DDL CHECK 约束，不能降到当前已分配量以下。

带宽 ratio > 1 是统计超售准入，不是真实 SLA 保障。销售硬保障时必须强制 `bandwidth_ratio=1`，并按物理上联/共享池瓶颈准入。
内存超售不能替代宿主内存压力保护；实际 RAM、磁盘水位来自监控，临界时将 schedulable 关闭，不以虚拟已分配量代替物理余量。

## 3. Outbox、命令投递与幂等 Agent

HTTP 服务只写数据库。命令投递采用「Agent HTTP 拉取 + 租约」的进程内实现
（`internal/coreapi/agent_commands.go`，无需 NATS；JetStream 为生产规模演进方向）：

1. Agent 周期 `GET /api/v1/agent/commands/pending?hostname=`：短事务以
   `FOR UPDATE SKIP LOCKED` 领取未发布且租约到期的事件（legacy node_id →
   hostname → `kvmcloud_core.nodes.id` 解析，两表无双写桥），写
   `lease_owner/lease_until`（30 分钟）并递增 `attempts` 后提交；同一事务把
   对应 tasks 推进 `running`。
2. `vm.reinstall` 先锁定已停机的实例。有未删除的托管系统盘快照时返回
   `409 root_snapshots_exist`。本地镜像按实例节点和租户可见性选定，事件保存
   `local_image_id`，领取时再次核对后只下发 `pool_ref`，不会换成同名镜像。
   目录镜像走 `images.id` 且需要满足最小磁盘容量。旧事件兼容按名称解析。
   重装成功且 Agent 确认停机后才更新实例镜像记录；失败保留原记录。
3. Agent 串行执行（与建机循环共享 virsh 互斥锁）后 `POST /api/v1/agent/commands/report`
   回报：事件置 `published_at` + tasks 推进 `succeeded|failed`（error_code 白名单化
   ≤64 字符）；`vm.power` 成功回报附 libvirt domstate 收敛 `vms.state`。
   未支持的 kind（如 reset_password 在其执行器落地前）确定性 `failed`，不留悬挂。
4. 已发布事件重复回报与已终态任务重复回报均幂等 200（ack 丢失后的重试路径）。
   租约过期未回报的事件可被重新领取——执行器自身幂等（重装 = 重建盘）是重跑
   安全的基础；失败任务有终态，不自动重跑破坏性操作。

数据库授权（`004_worker_grants.sql`）：投递 worker 用独立角色
`kvmcloud_core_command_worker`（NOBYPASSRLS），仅授予 outbox_events/tasks 的
状态列 UPDATE 与 SELECT，并配 `TO <role>` 的跨租户 RLS 策略；租户 HTTP 角色
（kvmcloud_core_api）对这两张表仍只有 INSERT/SELECT，且永不授予 worker 角色
成员身份。控制面经 `KVMCLOUD_CORE_WORKER_DSN` 注入该连接，缺省回退主 DSN
（迁移属主，开发/单机部署）。

JetStream 演进路径（多控制面副本 + 事件量级增长后）：worker 经 JetStream 发布到
`kvmcloud.commands.{node_uuid}`，`Nats-Msg-Id = event_id` 去重；HTTP 拉取降级为
兜底通道。两通道共享同一租约/幂等语义。

Bootstrap RPC 仅服务端 TLS + Join Token；注册成功后所有心跳、计量、状态回报都使用节点证书。
校验证书 SAN 中 node_id 与消息 node_id 一致；控制面复核 VM 当前节点/迁移 fencing token，Agent 不可声明其他节点或租户的资源。
NATS 使用 TLS 和逐主体 ACL；节点只能消费自己的 subject，不得使用全局 `>`；浏览器没有 NATS 权限。

protobuf/内部命令必须使用 `oneof {QoS,NAT,SecurityRules,Create,Resize,Snapshot,Migrate,...}`，
字段只有 ID、枚举、整数、CIDR、协议化资源配置，不得出现 `shell`、`command`、`root_password`、SSH 凭据或未验证 XML。
Agent 检查 node_id、任务 ID、deadline、generation、资源归属；过期或旧 generation 拒绝；幂等结果写本地持久化日志后回复。
租约过期/失联时将借用 ceil 收回 min；执行成功但回报丢失由相同期望状态重调谐，不重复创建实体。

只有 Agent 确认实体不存在或 fenced 后，控制面才能把预留从 held/committed 原子转 released 并返还账本。
任务超时改 unknown 并主动调谐，不能因网络超时直接将“可能已建成功”的资源额度释放。
不存在通用“失败全部回滚 Shell”；每种资源有补偿状态机，失败补偿也是有版本的任务。

## 4. Agent 内部安全执行

### QoS

- 优先通过 rtnetlink 编程；调用 TC 时使用固定绝对二进制与 `exec.CommandContext(path,args...)`，绝不调用 `sh -c`、`bash -c`。
- NIC UUID -> ifindex/tap 名由 Agent 根据本地 libvirt 元数据解析，不接收客户指定的 Linux 接口或 bridge。
- 校验 rate/ceil 整数范围、`0 <= min <= max`、priority 范围，classid/handle 由内部整数分配；禁止携带原始 TC token。
- 来宾出站是宿主 tap ingress，使用受控 IFB/redirect 或经过验证的 tc ingress 方案；来宾入站对应 tap egress，不能把方向写反。
- HTB rate 不能直接使用 0。`min=0` 的 best-effort 端口仅在生成 HTB 命令时使用 `rate=1kbit`，`ceil=max_kbps`；租户、节点、共享池的保障账本均按 0 计算。
- 同池借用/抢占锁定 pool；低优先级借用先降速并收到 ACK，或等待其租约过期，再授予高优先级；永不减少任何端口的 min。
- 跨节点共享池必须使用短时、有 generation 的额度租约；仅广播“池有余量”不能保证全局不超卖。

### NAT 与安全组

- 优先 netlink/nftables 类型化库和单批原子 transaction；规则 AST 内的 IP 用 `net/netip` 解析，协议 enum，端口 1..65535。
- 仅修改平台拥有的 `inet kvmcloud_*`/`bridge kvmcloud_*` 表和链；不 `flush ruleset`，不改宿主 INPUT/SSH/管理网规则。
- DNAT 仅使用数据库授权公网 IP 与客户 VM 主网卡地址，不接受任意目标地址，从而避免访问宿主管理网。
- 外部 `(public_ip,protocol,port)` 唯一索引防冲突；旧映射确认删除前保留唯一占用。
- NAT 只负责地址转换，不修改 tap 上的 TC qdisc/class；过滤在转发 hook/DNAT 后按 VM 身份与内部目标匹配，不把 NAT ACCEPT 当成安全组放行。
- 安全组默认拒绝、规则为 allow 并集；受控放行 ESTABLISHED/RELATED、必要 DHCP/ND，进行 MAC/IP 反欺骗，覆盖同宿主 east-west 流量。
- 明确管理 conntrack zone 与策略收紧后的既有连接失效策略；防止共享公网 IP 的不同 VM 因连接跟踪串流绕过隔离。
- 自定义规则名称、注释、CIDR 等从不进入 shell；即使使用 `nft -j -f -`，也从类型化 AST 生成 JSON，经 stdin 输入固定程序，不拼接规则文本。

libvirt 使用本地受限 socket/API；纳管 XML 从 Agent 只读取得，限制大小和深度、拒绝 DTD/外部实体，校验设备/存储/网络类型。
XML 构造使用 encoding/xml，不能把请求字段直接插入 XML；不允许客户注入 hostdev、qemu commandline 或任意宿主磁盘路径。
qemu-img 仅 Agent 固定二进制+参数列表，卷 UUID 在专用存储目录解析；使用符号链接/路径穿越防护与格式白名单。
迁移通过 libvirt 受控 TLS URI，不接收客户指定的 URI；数据面权限通过独立特权 helper 最小化，不给整个控制服务 root。

## 5. 一次性 Pull 接入（未启用）

当前 `POST /nodes/install-token` 固定返回 503。虽然数据库表和消费校验原语已存在，
当前 gRPC `Register` 对新节点使用共享 `CONTROL_JOIN_TOKEN`；同名节点更新必须提供
per-node secret。HTTP `/agent/enroll` 仍使用共享令牌为尚未签发 secret 的已登记节点首次签发，
存在首次认领竞态。尚未调用 `ConsumeJoinToken`，也未把签发的 node/cluster/SPKI 绑定贯穿注册过程。
不得因配置安装器地址而启用签发；只有下述注册、持久化消费和证书身份流程完整落地并有端到端测试后才能重新开放。

设计目标：签发只允许 nodes:enroll；256 位随机 token，Redis 只保存 token SHA-256 派生键及非秘密 claims，`SET NX PX`，10 分钟失效。
安装命令固定部署 HTTPS URL，先校验由控制配置固定的 SHA-256 再执行；API 只返回字符串，不执行命令。
客户端自行执行安装；Agent 在本机产生私钥/CSR；私钥永不上传。安装包与二进制还需签名验证和固定发布版本。
可预先绑定 expected_spki_sha256；未绑定时 token 是 first-claim bearer，持有者即有接入权，必须在安全通道交付。

`ConsumeJoinToken` 用 Lua 原子校验 node/cluster/SPKI 绑定后删除；不能用 GET + DEL。
消费前验证 TLS 服务端身份、CSR 签名与私钥持有证明；验证失败不浪费令牌。消费后失败采用 fail-closed，管理员重新签发。

Redis 的 DEL 在故障切换时可能回退，因此只靠 Redis 不足以保证注册永久单次：

```sql
-- gRPC 注册 worker 的事务；独立角色，不是 HTTP/enrollment 签发角色。
BEGIN;
UPDATE kvmcloud_core.node_join_issuances
SET consumed_at = now()
WHERE id = $1 AND node_id = $2 AND cluster_id = $3
  AND token_sha256 = $4 AND consumed_at IS NULL AND expires_at > now();
-- 必须 RowsAffected=1，且 expected_spki_sha256 与已验证 CSR 一致。
-- 同事务 INSERT nodes(node_id,agent_spki_sha256,...)；唯一约束防重复身份。
-- 同事务写审计和证书签发任务；提交后由 CA signer 签发固定 SAN 的短期证书。
COMMIT;
```

CA signer 重试只为已持久化的相同节点/SPKI 签名，不因注册响应丢失给另一个密钥签证书；更新 consumed_at 后的未知结果先查注册状态。
令牌原文仅出现在首次 HTTPS 响应中；禁用此路由的 body capture、APM 正文和缓存，禁止在 URL、日志、审计、浏览器 localStorage 中保存。
安装器拒绝明文 `--token` 参数，使用 `--token-stdin` 从隐藏终端提示或 stdin 读取；重新开放向导时仍需避免浏览器历史、日志和遥测捕获令牌，并在到期时清除展示。
不使用 HTTP 安装 URL，不使用 curl `-k`，不返回主机 SSH/Root 凭据。

## 6. 流量包与 FIFO 计费

购买事务：校验 URL 租户与主体 -> 幂等 -> 锁 tenant quota 行（租户写入串行点） -> 读取服务端商品和币种 ->
守卫 `wallet.balance_minor >= 服务端价格*数量` 扣款 -> 插入 paid 订单、流量包、负向账本、审计 -> 提交。
金额始终最小货币单位整数；乘法先检查溢出；不接受客户端价格、总流量、余额或已付款标记。

Agent 按网卡 attachment_epoch 和单调 sequence 上报 egress 增量，先持久化本地未确认区间再发送，重传使用同一去重键。
节点证书身份、当前 VM 归属、epoch fencing 和序号连续性均需复核；乱序可暂存但不越过缺口计费；重启不能把累计计数器当成新增用量。
迁移/重启创建新的受控 epoch，旧 epoch 完结后关闭，禁止两个节点同时对一个有效 epoch 记费。
`usage_reports(vm_id,attachment_epoch,sequence)` 唯一约束防重复；原始 report 不更新字节，仅设置 billed_at。

FIFO worker 在一个事务内：

```sql
BEGIN;
SELECT tenant_id FROM kvmcloud_core.tenant_quotas WHERE tenant_id=$1 FOR UPDATE;
SELECT * FROM kvmcloud_core.usage_reports WHERE id=$2 AND tenant_id=$1 FOR UPDATE;
-- billed_at 非空直接成功，不重复扣减。
SELECT id, remaining_bytes FROM kvmcloud_core.traffic_packages
WHERE tenant_id=$1 AND purchased_at <= $3 AND expires_at > $3 AND remaining_bytes>0
ORDER BY purchased_at, id FOR UPDATE;
-- $3 为 report.received_at（入库时数据库生成的结算时刻）。
-- 按序 take=min(remaining_bytes, uncharged_bytes)：
-- UPDATE ... SET remaining_bytes=remaining_bytes-$take WHERE remaining_bytes >= $take;
-- INSERT traffic_debits(kind='package', bytes=$take, report_id,package_id)。
-- 剩余流量写 kind='overage'，按锁定的计费版本扣钱包或形成欠费处理事件。
UPDATE kvmcloud_core.usage_reports SET billed_at=now() WHERE id=$2 AND billed_at IS NULL;
COMMIT;
```

不要对包使用 SKIP LOCKED，否则会跳过更早购买的包、破坏 FIFO。筛选到期包后才 FIFO，不是按 expires_at 排序的 FEFO。
本基线以接收入库时刻结算有效期，购买前收到的报表不能用后来购买的包抵扣；实际流量时刻结算需要将区间按购买/到期边界拆分，并另定义迟报政策。
不要从 Redis rate 图表进行计费。无流量包时仍必须记 overage，不能把未抵扣部分丢掉。精确 bytes 用 NUMERIC(20,0) 与 Go 整数/decimal，不能用 float64。

## 7. 生命周期与故障边界

| 操作 | 同步事务 | Agent 与完成条件 |
| --- | --- | --- |
| 带宽更新 | quota 差量、按 UUID 排序锁新旧池、节点 BW 差量、策略 version、任务/Outbox | 先安全降借用，再应用 QoS；未 ACK 保留旧/新占用中较大者，成功后才释放差额 |
| Resize | 锁 quota/pool/node 后复核 VM 版本；只预留正差量，保存旧规格与目标任务 | 不先释放旧资源；磁盘只扩容。热插拔不支持且 allow_shutdown=false 则失败，不偷偷关机；部分扩容成功必须重新观测，不声称可将磁盘缩回 |
| Adoption | 只用指定节点最近扫描任务结果，唯一 domain_uuid，验证目标租户授权、网络/卷所有权 | 不执行用户 XML；预留四维并补 QoS。扫描节点保持 draining，先重建已有域占用再开放调度，避免账本重复或漏记 |
| Snapshot | 创建时锁租户，限制每卷 16 个、每租户 128 个未删除快照；托管系统盘按已停机实例、卷、快照的顺序加锁，与电源、回收等任务互斥 | 执行前再次确认关机；以快照 UUID 幂等创建或删除，按租户、卷、快照及前态收敛。系统盘物理清理后释放内置快照名额，同节点独立数据盘解除挂载并保留快照。当前不冻结文件系统、不保存内存 |
| Live migrate | 锁两节点升序，目标预留完整规格，源占用保留；租户规格不重复计费 | TLS 迁移、存储/CPU 兼容性、目标 QoS/NAT/安全组预装；fencing 确认唯一活动实例后更新归属、释放源预留 |
| Recycle | 记录删除前状态、`deleted_at` 和 7 天后的 `purge_after`，保留资源 | 停机并取消定义后转 `deleted`；到期转 `purging`，清理确认后才转 `recycled` 并释放资源和 IP。失败时保留过期时间，至少 5 分钟后重试 |
| Restore | 锁定 `deleted` VM，检查 `purge_after > now()`，写入 `restoring` 与目标电源状态 | 仅删除前为 `running` 时自动开机，其他情况保持关机；失败返回 `deleted`，不延长原保留期。升级时先更新 Agent，旧 Agent 恢复时总会开机 |

磁盘计费目标：快照占用、数据盘和根盘都计入 tenant.max_disk_gib；根盘已由 VM 预留覆盖，不再重复计一次。当前快照只校验数量，尚未按实际占用字节预留。
生产快照和薄置备还需物理水位保护，不得仅依赖虚拟 size_gib。
迁移必须暂停该 VM 的冲突策略任务；共享公网 IP 的 NAT 网关可独立于计算节点，迁移时更新其路由/目标身份并保持 TC 仍在新 tap 上。

## 8. 只读指标与审计

采集器使用 gRPC mTLS 接收节点指标，写 Redis/Prometheus；浏览器读接口不向 Agent 发起“实时采集”。
Redis key 包含 `tenant_id:vm_id`；先数据库验证资源归属再读取 key，不能通过猜 key 绕过隔离。
节点指标仅平台可读；租户配额与 dashboard 使用当前租户聚合快照，定期与 PostgreSQL 权威账本核对，附 collected_at/stale。
缓存 miss/故障返回 `503 metrics_unavailable`；过期但尚存在的样本显式 `stale:true`，前端画断点，不画虚假的零值。

HTTP 中间件生成 request_id、验证主体/作用域、记录不含正文的结果；真正的成功写审计必须随业务事务提交，不能只在 c.Next 后“尽力写一条”。
拒绝/失败请求由独立审计通道 append，异步任务完成也 append；日志脱敏采用允许字段列表，而不是事后正则删除所有可能秘密。
DDL 对 audit_logs、billing_ledger、traffic_debits 禁止 UPDATE/DELETE/TRUNCATE，HTTP 角色不具备这些权限或 DDL 权限。
这保证应用身份不可改写，不保证数据库超级用户不可篡改。审计 worker 还需将事件 ID/摘要签名并送往独立账户的对象存储 WORM/Object Lock；签名密钥不在数据库。
审计查询按租户 RLS 与稳定游标分页；管理员全局审计通过独立只读服务和独立授权，不给普通 HTTP 角色 BYPASSRLS。

## 9. Vue 3 组件结构

```text
views/NodesView.vue
  NodeJoinDialog.vue          平台权限；cluster 选择、可选 SPKI 绑定、请求生成
  InstallCommandPanel.vue     只读 pre/code、复制图标及 tooltip、到期倒计时
  NodeRegistrationStatus.vue  轮询安全节点读模型；成功/到期/关闭即清空敏感状态
views/VMDetail.vue
  BandwidthPolicyForm.vue     min/max 数字输入、pool 下拉、priority stepper、异步任务状态
  BandwidthMetricsChart.vue   ECharts 时序；ingress/egress/min/max，标记 kbps 和采样时间
views/BillingView.vue
  TrafficBalanceSummary.vue   有效总余额、近期到期余量、overage/欠费
  TrafficPackageTable.vue     购买时间 FIFO 排序、到期时间、剩余/总量 progress
  PurchaseTrafficDialog.vue   商品与数量，服务端订单金额确认；禁用重复支付
composables/
  useTaskPolling.ts           task_id、AbortController、退避、unknown/failed/succeeded
  useBandwidthMetrics.ts     单请求在途、可见页面轮询、取消卸载、stale 与 gap
  useIdempotentMutation.ts    每次用户操作一个键；网络重试保留原键
```

命令用 Vue 文本插值或 readonly textarea，不用 v-html；`navigator.clipboard.writeText` 仅在用户点击时触发，在 HTTPS 下处理复制失败。
令牌只保存在对话框短生命周期内存，不进 Pinia 持久化、URL、日志、sessionStorage/localStorage；到期后禁止复制并清空。
带宽图表区分“期望策略”与“已应用策略”，任务失败展示 error_code，不能点击保存就假定生效；隐藏页面暂停轮询、断流用 null。
流量包 bytes 以字符串传输，用 BigInt/decimal 计算总量和剩余，最后格式化为 GiB；不可先转 Number 后计算财务/流量余额。
购买成功后重新拉取包与钱包；显示币种和到期时间；后端强制 tenant match，前端隐藏按钮不是授权。

## 10. 接线与验证

`coreapi.New(tenantDB,enrollmentDB,redisAdapter,authenticate,installerHTTPSURL,pinnedSHA256)` 构造独立 Router，
放在独立安全端口或替换旧 HTTP 服务；认证实现与 Redis 客户端必须显式注入，缺失时构造失败。
不要复用 `cmd/control` 现有免鉴权 Router，也不要在旧路由下面无保护地转发新接口。

Redis 适配器可以使用 go-redis/v9；不在此骨架引入第二套客户端/消息库版本：

```go
type RedisAdapter struct { Client *redis.Client }
func (r RedisAdapter) Get(ctx context.Context, key string) (string, error) {
    value, err := r.Client.Get(ctx, key).Result()
    if errors.Is(err, redis.Nil) { return "", coreapi.ErrCacheMiss }
    return value, err
}
func (r RedisAdapter) SetNX(ctx context.Context, key, value string, ttl time.Duration) (bool, error) {
    return r.Client.SetNX(ctx, key, value, ttl).Result()
}
func (r RedisAdapter) Eval(ctx context.Context, script string, keys []string, args ...any) (any, error) {
    value, err := r.Client.Eval(ctx, script, keys, args...).Result()
    if errors.Is(err, redis.Nil) { return nil, coreapi.ErrCacheMiss }
    return value, err
}
```

Redis 配置 TLS、独立 ACL/前缀，命令日志关闭秘密正文。监控写角色不能读 join 前缀。
gRPC bootstrap、CA signer、Outbox publisher、计费 worker 的生产适配和对应细粒度角色仍需实现；
SQL/Handler 骨架不是可直接替换的完整生产控制面。
