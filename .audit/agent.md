# kvmcloud Agent 通道 / 命令执行 / 镜像下载 / 自动更新 安全审计报告

- 审计对象：`F:\my\idc.mian\kvm`（kvmcloud：Go/Gin 控制面 + root 运行的 KVM 计算节点 Agent）
- 审计范围：`cmd/agent/*`、`internal/agentlib/*`、`internal/grpcserver/server.go`、`internal/auth/*`、
  `internal/coreapi/agent_commands.go`、`internal/coreapi/usage.go`、`internal/coreapi/nodesync.go`、
  `internal/task/*`、`internal/updater/*`、`api/proto/cloud/v1/cloud.proto`、legacy `internal/api/agent.go`
- 方法：只读静态审计（read/grep），逐条追踪调用链与数据来源；**未修改任何源码 / git 状态 / 数据库**，
  仅写入本报告。未实际发起扫描或漏洞利用请求。
- 结论：**Critical 2 条、High 4 条、Medium 7 条，共 13 条**。
  最严重的问题是 Agent 命令通道的身份模型（仅 hostname）与明文传输（HTTP + gRPC 均无 TLS），
  二者叠加可导致租户 VM root 口令被窃取、任意 VM 被接管、任务结果被伪造。

| 级别 | 数量 | 主题 |
|---|---|---|
| Critical | 2 | 无认证命令领取/回报；明文命令通道可被中间人伪造 |
| High | 4 | gRPC 心跳无鉴权；全局共享 JOIN_TOKEN/节点身份可劫持；nftables 安全组 CIDR 失效；legacy Agent 端点无鉴权 |
| Medium | 7 | payload 校验缺失、镜像下载校验不完整、更新器信任模型、重装镜像跨租户匹配、用量伪造、口令进 argv/日志、Provisioner 状态污染 |

> 说明：仓库工作区在审计开始前已有他人未提交改动（如 `internal/coreapi/*`、`web/src/*`），
> 本报告未触碰这些文件，所有引用均按当前工作区内容核对行号。

---

### [Critical] Agent 命令通道仅凭 hostname 鉴权：任何人可领取含 root 明文口令的命令并伪造执行结果

- 位置：`internal/coreapi/agent_commands.go:872-971`（`agentCommandsPending` / `agentCommandsReport`）、
  `internal/coreapi/api.go:118-123`（Agent 路由组未挂 `identity` 中间件）、
  `cmd/agent/command_loop.go:63-88` 与 `:588-616`（Agent 侧只发送 `?hostname=`）、
  `internal/coreapi/agent_commands.go:89-109`（hostname → node_id 解析）、
  `internal/coreapi/vm_actions.go:230-249`（`vm.reset_password` outbox payload 含明文口令）、
  前置信息泄露：`internal/api/api.go:97-113`（`GET /api/v1/nodes`、`/legacy/vms` 等 legacy 路由同样无鉴权，返回 hostname / node_id / vm 信息）。
- 根因：
  1. 控制面把 `hostname` 当作节点身份（`AgentResolveNodeIDByHostname`），`GET /api/v1/agent/commands/pending?hostname=` 与
     `POST /api/v1/agent/commands/report?hostname=` 没有任何共享密钥、签名、mTLS、IP 白名单或 nonce；路由注册在
     `/api/v1` 上且未经过 `a.identity()`（`identity` 只挂在后面的 `v1` 组）。
  2. `hostname` 不是秘密：同一进程里的 legacy 路由 `GET /api/v1/nodes` 无鉴权返回全部节点的 `id` 与 `hostname`
     （`internal/api/api.go:366-382` + `internal/model/model.go:22-25`），主机名本身也高度可猜。
  3. 领取接口直接用 `node_id` 做 `UPDATE ... RETURNING` 领取事件，并把事件 `payload` 原样返回；`vm.reset_password`
     的 payload 在事务里写入的是**明文新 root 口令**（`vm_actions.go:230-249`），且该 kind 不经过任何脱敏富化。
  4. 回报接口仅校验 `outbox_events.node_id = 解析出的 node_id`（`agent_commands.go:404-414`），攻击者从 pending 响应里
     同时拿到 `event_id`/`task_id`，因此可以替节点“执行成功/失败”。
  5. `AgentResolveNodeIDByHostname` 查询 `kvmcloud_core.nodes WHERE hostname=? ORDER BY created_at LIMIT 1`，**没有 cluster 过滤**；
     core 表约束是 `UNIQUE(cluster_id, hostname)`（`internal/coredb/001_schema.sql:83`），多集群可存在同名 hostname，
     解析会落到最早创建的任意集群节点，造成跨集群错投 / 同名劫持；legacy `nodes.hostname` 全局唯一
     （`internal/store/migration.sql:16`），先注册者可占住同名节点身份。
- 攻击场景/PoC：
  1. 枚举节点：`curl http://<control>:<port>/api/v1/nodes` → 得到 `[{"id":"<node-id>","hostname":"node-01",...}]`。
  2. 领取命令：`curl 'http://<control>:<port>/api/v1/agent/commands/pending?hostname=node-01'`
     → 返回 `{"commands":[{"event_id":"...","task_id":"...","kind":"vm.reset_password","payload":{"vm_id":"...","username":"root","password":"<16位明文>"}}]}`；
     同时该事件被加 30 分钟 lease，真实 Agent 在租约内取不到（`agent_commands.go:124-134`）。
  3. 伪造回报（结束任务，阻止真实 Agent 执行）：
     `curl -X POST 'http://<control>:<port>/api/v1/agent/commands/report?hostname=node-01' -H 'Content-Type: application/json' -d '{"event_id":"...","task_id":"...","ok":true,"vm_state":"running"}'`
     → 任务被置 succeeded、事件 published；租户在页面上看到“改密成功”，而攻击者已拿到新口令且真实改密未执行。
     同理可伪造 `vm.create` 成功（DB 显示 running 但机器不存在）、`vm.recycle` 成功（VM 被标记 deleted）、`vm.power` 状态、
     或伪造失败使 `convergeCreateState` 释放配额/预留、`convergeNATStates` 改写端口映射状态（`agent_commands.go:429-493`）。
  4. 影响：窃取租户 VM 的 root 口令/镜像 URL/卷路径/迁移目标等敏感 payload；伪造任务终态造成业务账本与真实状态不一致；
     持续轮询可把全部节点待执行命令“抢走”，对节点批量 DoS（攻击者无需任何凭据）。
- 修复建议：
  - 取消 hostname 身份：节点接入时签发每节点唯一凭据（mTLS 客户端证书或 node secret），命令通道用该凭据双向认证；
    至少对请求做 HMAC(body+ts+nonce)，服务端按 node_id 验签并校验租约持有者，回报必须携带领取时下发的 lease token。
  - 命令通道放到独立监听/独立网络，禁止与面向租户的 `/api/v1` 共用无鉴权路由器；对 `/agent/*` 做源 IP/防火墙限制。
  - 敏感 payload 不落 outbox 明文：`vm.reset_password` 改为 Agent 侧生成或服务端用节点公钥加密，回报只回指纹；至少对
    pending 响应中的 payload 做字段级加密/脱敏。
  - `AgentResolveNodeIDByHostname` 增加 cluster/租户维度并以不可猜测的 node_id 为键，去掉 `ORDER BY created_at LIMIT 1` 的隐式选择。
  - 为 legacy `/api/v1/nodes` 等管理面端点补鉴权（属 auth 模块范围，本报告作为前置条件标注）。
- 置信度：高（代码路径完整、无需猜测；无鉴权 + 明文口令 + 可伪造回报均为直接可见事实）。

---

### [Critical] Agent 命令拉取使用明文 HTTP 且不校验来源/签名：中间人可注入命令接管任意 VM，甚至注入 libvirt 域 XML

- 位置：`cmd/agent/main.go:140-166`（`CONTROL_HTTP_ADDR` → `http.Client`，`commandClient.baseURL`）、
  `cmd/agent/provision_loop.go:21-30`（`deriveHTTPAddr` 固定拼 `http://`）、
  `cmd/agent/command_loop.go:63-88`（无 TLS/证书校验地拉取并解析命令）、`:250-585`（按 kind 直接执行）、
  `cmd/agent/main.go:89`（gRPC 同样 `insecure.NewCredentials()`）、
  `internal/agentlib/provision.go:229-286`（`buildDomainXML` 直接拼接 `spec.Name`/`spec.MAC`/`bridge`）。
- 根因：
  1. 控制面 HTTP 监听为明文（`install.sh:404-434` 只配置 `CONTROL_HTTP_ADDR`，`main.go:140` 派生 `http://`），
     Agent 通过 `http.Client` 拉取命令，没有任何 TLS、证书固定或响应签名。
  2. Agent 完全信任响应的 JSON：`fetchPending` 只检查 HTTP 200 与 JSON 可解析（`command_loop.go:74-87`），
     随后按 `kind` 执行 `vm.reset_password`（可指定任意 `vm_id` + 任意新口令）、`vm.reinstall`（可指定任意镜像 URL 与
     `allow_domains`，见 `command_loop.go:289-325`）、`vm.power`/`vm.recycle`（可关停/删除任意域）等。
  3. 该通道对“控制面→Agent”方向也没有任何来源认证：同网段攻击者通过 ARP/DNS/路由劫持或伪造 200 响应即可注入命令；
     Agent 回报失败（event_id 未知）也不影响命令已在本机执行。
  4. `vm.create` 的 payload 字段在 Agent 侧几乎不做校验：`vm_id` 是字符串、`spec.name` 未做 XML 转义、
     `bridge`/`mac` 未做格式校验，全部进入 `buildDomainXML` 的字符串拼接（详见下一条 Medium）。
- 攻击场景/PoC（中间人）：
  - 在 Agent 与控制面之间（明文 HTTP，默认跨主机 TCP）伪造 pending 响应：
    `{"commands":[{"event_id":"1111...","task_id":"2222...","kind":"vm.reset_password","payload":{"vm_id":"<任意已知或暴力枚举的 VM UUID>","username":"root","password":"Attacker123"}}]}`
    → Agent 执行 `virsh qemu-agent-command` 把该 VM root 口令改为攻击者值（需 VM 运行且 qemu-ga 存在），随后攻击者 SSH 登录接管租户 VM。
  - 或注入 `vm.create`：`bridge` 字段填 `x'/><filesystem type='mount' accessmode='passthrough'><source dir='/'/><target dir='host'/></filesystem><source bridge='x`，
    `ssh_public_keys` 填攻击者公钥，`private_ipv4` 填可达地址。生成的域 XML 包含把宿主 `/` 作为 9p 文件系统挂给 guest 的设备，
    攻击者 SSH 进新建 VM 后可读写宿主机根文件系统（Agent/控制面均以 root 运行，等同宿主机沦陷）。
    `spec.name`/`mac` 同样是未转义拼接点。
  - gRPC 侧（`main.go:89` + `grpcserver/server.go:69-83`）也为明文，攻击者可冒充控制面返回伪造 `RegisterResponse`
    （任意 node_id）或心跳水位；但命令通道经 HTTP，与 gRPC 同属无认证链路。
- 修复建议：
  - Agent→控制面命令通道强制 HTTPS（校验证书/固定 SPKI），或对每个响应做 HMAC/数字签名（密钥来自节点接入），并校验时间戳/nonce。
  - 控制面与 Agent 之间使用 mTLS（节点证书），禁止 `insecure.NewCredentials()` 和 `http://`。
  - Agent 侧对 payload 做白名单重校验（UUID、名字正则、MAC、bridge 接口名、URL/允许域），域 XML 用 `encoding/xml` 结构化生成并转义，
    禁止任何字段直接字符串拼接。
  - 对命令响应加消息序号/事件 ID 去重与重放保护，回报与领取使用同一会话。
- 置信度：高（协议与代码事实明确）；实际可利用性取决于攻击者是否处于 Agent 到控制面的网络路径上（同 VPC/同机房常见）。

---

### [High] gRPC Heartbeat 完全不校验身份：任意人可伪造心跳、篡改调度容量、让死节点保持 online

- 位置：`internal/grpcserver/server.go:158-195`（`Heartbeat` 全程未调用 `joinAuth.Validate`，也未与请求中的 node 做任何凭据绑定）、
  `internal/grpcserver/server.go:69-83`（`grpc.NewServer()` 未配置 TLS/拦截器）、
  `internal/grpcserver/server.go:170-187`（快照容量直接覆盖节点字段并 `syncCore`）、
  `internal/coreapi/nodesync.go:62-74`（按 hostname `UPDATE kvmcloud_core.nodes` 物理容量/水位/online）、
  `api/proto/cloud/v1/cloud.proto:53-57`（协议注释声称心跳带注册成功后下发的凭据，但实现忽略该字段）、
  `cmd/agent/main.go:216-230`（Agent 每个心跳都发送 JOIN_TOKEN，却被服务端丢弃）。
- 根因：
  1. Register 校验 JOIN_TOKEN，但 Heartbeat 只凭 `node_id` 查节点（`GetNode`）后就直接接受快照、刷新 `last_seen`、
     必要时把节点置 online（`server.go:159-168`），没有任何 token/签名校验；node_id 不是秘密（无鉴权 `GET /api/v1/nodes` 可直接枚举）。
  2. 心跳中的 `physical_vcpus/physical_mem_mb/physical_disk_gb/physical_nic_bandwidth_kbps` 被无条件写入节点对象并同步进
     `kvmcloud_core.nodes`；调度器 `CreateVM`/`MigrateVM` 依据这些容量与 `last_seen_at` 选择目标节点。
  3. 心跳同时写内存 `seen` map（`server.go:235-239`），Watchdog 依赖它判离线；伪造心跳即可让已死节点永久 online。
- 攻击场景/PoC：
  - 用 `grpcurl -plaintext <control>:9443 cloud.v1.NodeService/Heartbeat -d '{"node_id":"<从 /api/v1/nodes 拿到的 id>","snapshot":{"physical_vcpus":1,"physical_mem_mb":1,"physical_disk_gb":1,"physical_nic_bandwidth_kbps":1}}'`
    将该节点容量改成 1 → 调度器不再向其放置 VM（针对特定节点的定向 DoS），并污染水位告警。
  - 反向：填入巨大容量（如 `physical_vcpus=100000, physical_memory_mib=10^9`）→ `candidateNode` 按水位排序时该节点成为“最优”候选，
    把租户 VM 调度到一个不存在/不可控的节点（若同时配合恶意注册，则形成完整接管链，见下一条）。
  - 对已宕机节点持续发送空快照心跳 → `SetNodeStatus(online)` + `touchSeen` 刷新，Watchdog 不会置 offline，调度器继续向死节点发建机任务。
  - Heartbeat 未鉴权也意味着任意人能读取响应里的水位并探测节点 ID 是否有效（区分 NotFound）。
- 修复建议：
  - Heartbeat 必须验证与 node_id 绑定的凭据：注册时签发每节点 token / 客户端证书，心跳校验 token 或 mTLS 身份与 node_id 一致；
    拒绝来自不同源 IP/证书的 node_id。
  - 服务端不要信任节点上报的“物理容量”用于调度：容量应由控制面初始配置/验收值封顶，心跳只允许更新使用量，
    并对变更做审计和合理区间校验。
  - Watchdog 以 DB `last_seen_at` 为权威（而非进程内 map），并对心跳来源 IP/证书做绑定。
- 置信度：高（无任何身份校验，node_id 可从无鉴权接口获取）。

---

### [High] JOIN_TOKEN 全局共享、明文传输、注册即身份：节点可被冒充/接管，恶意节点可吸引租户 VM

- 位置：`install.sh:522-527`（控制面只生成一个 `/etc/cloud/join-token`）、`:404-409`（`CONTROL_JOIN_TOKEN_TTL_HOURS=` 为空、`SINGLE_USE=false`）、
  `:538-557`（本机/远程 Agent 复用**同一个** JOIN_TOKEN）、
  `cmd/agent/main.go:78-84,113-133`（注册请求带 JOIN_TOKEN）、`:216-230`（心跳中重复携带 JOIN_TOKEN）、`:89`（明文 gRPC）、
  `internal/auth/join_token.go:30-44,57-74`（TTL 在 `LoadFromEnv` 时按进程启动时间计算、single-use 只是内存 `used` 布尔）、
  `internal/grpcserver/server.go:86-151`（校验后直接用请求里的 `NodeName` 作为节点身份）、`:129-142`（同名节点幂等返回已有 ID 并覆盖容量）、
  `internal/coreapi/nodesync.go:45-50,62-86`（把 `sha256(hostname)` 冒充 `agent_spki_sha256`，并把注册数据写入可调度节点表）。
- 根因：
  1. JOIN_TOKEN 是平台级单一共享口令：任一节点 env、安装脚本参数、控制面 env 泄露即等于全部节点注册权；默认配置无 TTL、非一次性。
  2. 令牌保护仅存在于明文 gRPC 的 Register 消息中；Agent 每 15s 在 Heartbeat 里再发一次同一令牌（`main.go:218`），
     控制面 `grpc.NewServer()` 未启用 TLS → 同网段抓包即可获得令牌。
  3. 校验通过后服务端不绑定任何身份：`NodeName` 由请求任意指定，且 `Register` 对同名节点走 `GetNodeByName` 幂等分支
     （`server.go:129-142`），只更新容量并返回**已有 node_id**。任何持令牌者都可以用受害节点的 hostname 注册，拿到其 node_id；
     反过来也可用任意新名字注册一个容量很大的“幽灵节点”，它会被 `SyncCoreNode` 写成 `state=online, schedulable=true`
     （`nodesync.go:62-74`），随后进入调度候选。
  4. TTL/一次性语义不可靠：`CONTROL_JOIN_TOKEN_TTL_HOURS` 计算的是“进程启动时间 + N 小时”，控制面重启即续期；
     `SingleUse` 的 `used` 在内存中，重启清零；且一次性语义实际上是“第一个节点注册后全体失效”，与多节点集群场景冲突，
     安装脚本因此默认关闭。
  5. 安全接入方案已写好但未接线：`internal/coreapi/enrollment.go:144-184` 的一次性 join token + SPKI 校验无任何生产调用方（仅测试引用），
     当前生产走的仍是旧注册链路。
  6. `NodeName` 无格式/长度校验，且会作为 hostname 进入 `"qemu+ssh://"+hostname+"/system"` 迁移目标 URI（`internal/coreapi/agent_commands.go:698-710`）
     与命令通道身份；恶意节点名可污染迁移目标解析，也便于同名身份占用。
- 攻击场景/PoC：
  - 抓包：在控制面/节点同网段 `tcpdump -i any -A 'tcp port 9443'`，Heartbeat/Register 中可见 `JOIN_TOKEN` 明文（gRPC 无 TLS），
    或从任一被入侵节点 `/etc/cloud/agent.env` 读取（安装脚本复制同一 token）。
  - 注册幽灵节点：`grpcurl -plaintext <control>:9443 cloud.v1.NodeService/Register -d '{"token":"<token>","node_name":"ghost-01","physical_vcpus":100000,"physical_mem_mb":1000000000,"physical_disk_gb":1000000000,"physical_nic_bandwidth_kbps":1000000000}'`
    → 返回新 node_id；`SyncCoreNode` 把 ghost-01 写入 `kvmcloud_core.nodes`（online、schedulable、超大容量）。
    控制面调度器随后可能把租户 VM 放到 ghost-01；攻击者作为一个“假 Agent”轮询 `GET /api/v1/agent/commands/pending?hostname=ghost-01`
    即可接收该节点全部 `vm.create`（含 SSH 公钥、MAC、IP、镜像 URL）与后续 `vm.reset_password`（含明文 root 口令）命令，
    且可伪造回报，使租户认为机器已创建/改密成功。
  - 冒充既有节点：`Register` 用受害节点 hostname + 任意容量 → 幂等返回受害 node_id 并覆盖其容量（`UpdateNodeCapacity`），
    同时可用同一 hostname 轮询该节点的待执行命令。
  - 影响：租户 VM 被调度到攻击者控制/不存在的节点、凭据被窃取、资源账本被污染；令牌一旦泄露无法单独吊销（需重启/换 token 全员重装）。
- 修复建议：
  - 废弃全局共享 JOIN_TOKEN 作为长期身份：接入只使用一次性、短 TTL、绑定期望 SPKI/节点名的 enrollment token
    （仓库已有 `enrollment.go`，应接线到 gRPC Bootstrap 并强制 mTLS）；接入后仅用每节点证书/私钥认证心跳与命令。
  - 注册必须绑定并校验节点身份（证书公钥指纹、一次性 token 的 node_id/cluster_id/SPKI claims），禁止同名幂等返回已有节点；
    同名冲突返回 409，改名必须走显式运维流程。
  - gRPC 全链路启用 TLS/mTLS；Heartbeat 不再传输 JOIN_TOKEN；令牌 TTL 用绝对签发时间并持久化，single-use 用 DB/Redis 原子消费。
  - `NodeName` 加长度/字符集校验；`agent_spki_sha256` 用真实证书指纹，不再用 `sha256(hostname)` 占位。
  - 控制面调度对“新注册节点”设隔离/待验收状态，验收前不 `schedulable`。
- 置信度：高（默认配置、明文协议、幂等覆盖逻辑均为代码事实；实际利用需令牌泄露或同网段抓包）。

---

### [High] nftables 安全组规则丢弃 remote_cidr：租户配置的源网段白名单实际失效

- 位置：`internal/agentlib/nftables.go:181-215`（`secRule`：`tcp/udp/icmp/icmpv6` 分支只输出 family + 协议 + 端口，**没有拼接 `saddr <prefix>`**）、
  `internal/agentlib/nftables.go:135-177`（`ApplySecurityGroups` 直接用该条件生成 accept 规则）、
  `internal/coreapi/securitygroups.go:143-148`（规则来自 `security_group_rules.remote_cidr`，租户可配置）。
- 根因：`secRule` 在 `case "tcp","udp"` 与 `case "icmp","icmpv6"` 中只格式化 L4 条件，把解析出的 `prefix` 丢掉；
  只有 `case "any"` 才会写入 `saddr`。因此租户设置“仅允许 1.2.3.4/32 访问 22 端口”时，Agent 实际下发：
  `oifname "vnetX" ip tcp dport 22 accept`（任意源），而不是 `... ip saddr 1.2.3.4/32 tcp dport 22 accept`。
  有规则时末尾的 `counter drop` 也会被前面的 accept 规则旁路（nft 规则按序匹配），等于白名单形同虚设。
- 攻击场景/PoC：
  - 租户在安全组中配置 ingress：协议 tcp、端口 22、remote_cidr `203.0.113.5/32`，绑定到 VM。
  - 在节点上 `nft list table inet kvmcloud_sec` 可见 `oifname "vnetX" ip tcp dport 22 accept`（无 saddr）。
  - 从任意公网地址连接该 VM 的 22 端口均被 accept；若该 VM 有公网端口映射（DNAT）或直接桥接公网，安全组隔离完全绕过。
    egress 规则同理：限制“只允许访问 10.0.0.0/8”的规则会变成允许访问任意地址（数据外泄面扩大）。
  - 影响：租户依赖安全组实现的网络 ACL 失效，攻击面扩大；对“只允许管理网段”的合规场景构成配置欺骗。Agent 侧不会报错，租户界面显示规则已下发，难以察觉。
- 修复建议：
  - 在所有协议分支前统一拼接源/目的地址条件，例如 `ip saddr <prefix> ip tcp dport 22`；对 `any` 与 `tcp` 走同一前缀渲染函数。
  - 为 `ApplySecurityGroups` 增加单测：断言 tcp/udp/icmp 规则文本必须包含 `saddr <remote_cidr>`，并覆盖 IPv4/IPv6。
  - 失败关闭：若解析/渲染异常，宁可拒绝应用安全组而不是放行。
- 置信度：高（纯函数直接可见，且现有单测未覆盖该分支）。

---

### [High] legacy Agent 端点 `/api/v1/agent/tasks/pending|report` 无任何鉴权：泄露建机任务并可篡改 VM 状态/容量账本

- 位置：`internal/api/agent.go:34-63`（pending 只按 `node_id` 查询，无凭据）、`:73-119`（report 只校验 `vm.NodeID == q.NodeID`）、
  `internal/api/api.go:97-113`（两条路由挂在无中间件的 `/api/v1` 组）、
  `internal/store/store.go:505-525`（pending 返回创建中 VM 的 id/name/规格）、`:301-317`（`ReleaseVM` 无状态/幂等保护）、
  `internal/api/api.go:100`（`GET /api/v1/nodes` 无鉴权，泄露 node_id）。
- 根因：
  1. 端点没有任何 token/IP/签名校验，`node_id` 不是秘密（`GET /api/v1/nodes` 无鉴权返回）。
  2. `agentPendingTasks` 不做领取/租约，任何知道 node_id 的人可反复读取该节点的建机任务（VM ID、名称、vCPU/内存/磁盘、带宽策略）。
  3. `agentReportTask` 只要 `body.node_id` 与 VM 的 node_id 相等就接受：`ok:true` → `UpdateVMStatus(running)`；`ok:false` →
     `SetVMError` + `ReleaseVM`。后者没有“VM 必须仍处于 creating”或“仅一次”的保护，重复调用会反复从节点扣减已分配容量
     （`ReleaseVM` 使用 `GREATEST(x-?,0)`，可把 allocated 压到 0），导致节点账本虚高、后续超卖 → 资源耗尽 DoS。
  4. 当前代码中 legacy 建机入口 `internal/api/vm_lifecycle.go` 的 `NewLifecycleAPI` 没有任何装配调用（死代码），
     新安装环境 legacy `vms` 表通常为空；但**升级环境/存量 legacy VM 仍会受影响**，且路由始终注册。
- 攻击场景/PoC：
  1. `curl http://<control>:<port>/api/v1/nodes` → 获取 `id`。
  2. `curl 'http://<control>:<port>/api/v1/agent/tasks/pending?node_id=<id>'` → 读到 `{"tasks":[{"vm_id":"...","name":"...","vcpus":8,...}]}`。
  3. 对同一 VM 重复发起：`curl -X POST http://<control>:<port>/api/v1/agent/tasks/report -H 'Content-Type: application/json' -d '{"node_id":"<id>","vm_id":"<vm>","ok":false,"error":"pwn"}'`
     → VM 被置 error，且节点 allocated_vcpus/mem/disk/min_kbps 被反复扣减直至 0，之后控制面调度会按虚高可用容量继续分配，造成节点超卖/宕机；
     或 `ok:true` 把实际未创建的 VM 置 running，掩盖失败。
- 修复建议：
  - 删除或加固 legacy 端点：至少要求节点级 token/mTLS；把 pending 改为带租约的领取；report 校验租约与 VM 状态。
  - `ReleaseVM` 放入状态机：仅当 VM 从 creating → error 的首次迁移时扣减，重复回报幂等；以预留记录 `resource_reservations` 为唯一扣减依据。
  - 若 legacy 通道已废弃，直接从 Router 移除并返回 410；升级迁移完成后清理 legacy 表数据。
  - 对 `GET /api/v1/nodes` 等管理面接口补鉴权（跨模块，见 auth 审计）。
- 置信度：高（鉴权缺失与重复扣减均直接可见）；影响面取决于是否存在 legacy VM 数据（存量/升级部署）。

---

### [Medium] Agent 对命令 payload 缺乏防御性校验：vm_id 路径穿越、域名/名称未转义进 libvirt XML、target_uri 未做结构校验

- 位置：`cmd/agent/command_loop.go:257-277`（`vm.create` 的 `p.VMID` 是任意字符串，只判空）、
  `internal/agentlib/provision.go:138-157`（`filepath.Join(DataDir,"vms",spec.VMID)` 会 Clean `..`，可逃出 DataDir）、
  `internal/agentlib/provision.go:229-286`（`spec.Name` 直接进 `<title>`，`bridge`/`mac` 直接进 XML 属性）、
  `internal/agentlib/vmops.go:138-149`（`Migrate` 仅校验 `qemu+ssh://` 等前缀，之后整串交给 `virsh migrate`）、
  `internal/coreapi/agent_commands.go:698-710`（`target_uri = "qemu+ssh://"+hostname+"/system"`，hostname 来自可伪造的节点注册）。
- 根因：Agent 把控制面 payload 视为已校验的绝对可信数据：VMID 不按 UUID 解析，VM 名/MAC/bridge 不重跑正则与 XML 转义，
  迁移 URI 只做前缀匹配。正常链路中控制面确实先做了 `vmName` 校验（`internal/coreapi/vm.go:36,96`），
  但 C2 已证明命令来源可被伪造，因此这些字段在攻击链中成为注入原语。
- 攻击场景/PoC（前提：C2 的中间人或控制面失陷）：
  - 路径穿越：`vm_id = "../vms/<victim-uuid>"` → `filepath.Join(DataDir,"vms","../vms/<victim>")` 清理为
    `DataDir/vms/<victim>`，随后 `writeDomainXML` 覆盖受害 VM 的 `domain.xml`、`writeCloudInit` 可覆盖其 `seed.iso`（若提供 SSH key），
    破坏其他租户 VM 的恢复/重建；`MkdirAll` + `qemu-img create` 也允许在 root 可写路径创建固定文件名。
  - XML 注入：`bridge = "x'/><filesystem type='mount' accessmode='passthrough'><source dir='/'/><target dir='host'/></filesystem><source bridge='x"`
    → 生成的域 XML 把宿主机 `/` 以 9p 共享给 guest；配合 `ssh_public_keys` 注入攻击者公钥，可进一步拿到宿主机 root 文件访问。
  - `target_uri`：恶意注册的节点名可让 `qemu+ssh://<hostname>/system` 指向任意主机/带参数的 libvirt URI；`Migrate` 仅检查前缀，
    不校验 host/path/参数白名单，可能被用作对内部主机的 SSH/连接跳板或触发 libvirt 远程一侧行为。
- 修复建议：
  - Agent 侧以 `uuid.Parse` 强制 VMID/UUID；所有名字/接口/MAC 重新应用与 API 相同的正则；URI 用 `url.Parse` 校验 scheme/host/path 并禁止 query。
  - 域 XML 使用 `encoding/xml` 结构体生成/转义，绝不 `fmt.Sprintf` 拼接外部字段；`<qemu:*>`/`filesystem`/`hostdev` 等危险元素在 Agent 侧硬编码拒绝。
  - 路径统一 `filepath.Join(DataDir, "vms", uuid)` 后再 `filepath.Rel` 校验仍在根内（或直接以 UUID 作为唯一目录名）。
  - `writeCloudInit` 对 YAML 使用 `gopkg.in/yaml.v3` 序列化，而不是字符串拼接。
- 置信度：高（所有拼接点直接可见）；实际利用依赖 C2/控制面失陷这一前提。

---

### [Medium] 镜像下载校验不完备：allowlist 可被 DNS 解析绕过、SHA256 可缺省、幂等命中跳过校验

- 位置：`internal/agentlib/imagepipeline.go:168-187`（`checkURL` 只拒绝 IP 字面量，不解析 DNS，也不防私网解析）、
  `:105-113`（curl 参数无 `-L`，也未设置 `--proto-redir`；`--max-filesize` 对 chunked 响应不可靠）、
  `:118-133`（`VerifyImage` 在 `expect==""` 时直接返回 nil）、
  `:71-100`（`Prepare` 在最终文件已存在时**先返回、不校验 SHA**）、
  `:190-195`（大小上限封顶 16GiB）、`cmd/agent/command_loop.go:559-578` 与 `internal/agentlib/reinstall.go:92-107`（调用点）。
- 根因：
  1. 文档声称“IP 字面量/环回/私有地址一律拒绝”（`docs/design/03_security.md:37`），但实现只对 URL 主机做字面量判断，
     `evil.example` 解析到 `127.0.0.1`/`10.x`/`169.254.169.254` 时不会被发现；curl 仍会连接，构成 SSRF（Agent 以 root 运行）。
  2. 主机 allowlist 是精确匹配，看似严格，但攻击者只要让白名单内域名解析到内网地址即可（自建 DNS/wildcard DNS 如 `*.nip.io`）。
  3. SHA-256 期望值来自控制面 DB，空值即跳过校验；`Prepare` 对已存在产物直接成功，**不校验其是否与本次 SHA 一致**，
     且落盘路径仅用 `spec.Name`（`DataDir/images/<name>.qcow2`）而不含 tenant/id —— 同名镜像在租户间共享缓存，
     另一个租户可先投毒同名文件，后续拉取/重装直接复用（`local_images` 唯一索引只在 DB 层按租户区分，见 `003_images.sql:76`）。
  4. 下载参数注释声称有重定向保护，但 curl 未加 `-L`（`--max-redirs` 形同虚设）；`--max-filesize` 在无 Content-Length/chunked 时不能可靠限制落盘，
     `HashFile` 虽有 limit，但发生在下载完成之后，恶意源可先把磁盘写满。
- 攻击场景/PoC（前提：控制面 `remote_images.download_url` 可被写入，或存在租户自定义镜像源同步 worker）：
  - 租户创建 custom image source：`base_url=https://evil.example/`、`domain_allowlist=["evil.example"]`，`evil.example` 的 A 记录指向 `10.0.0.5`
    （或 `127.0.0.1`）→ 同步出的 `download_url=https://evil.example/x.qcow2` 通过 `checkURL`；Agent 以 root 向 10.0.0.5 的 443 发起请求，
    可将内网 HTTPS 服务响应体落盘（blind SSRF；若响应恰好是 qcow2 则进入镜像池，进一步影响租户 VM）。
  - 抢占同名缓存：tenant A 先让 `images/ubuntu-24.04-lts.qcow2` 被写成恶意镜像（其自有源/SHA 为空），tenant B 之后拉取同名平台镜像时
    `Prepare` 命中已存在文件直接返回（不校验 B 的 sha256），B 的 VM 以 A 的镜像为底层 → A 可在 B 的 guest 中预置后门。
  - 说明：当前仓库内没有 `image.source.sync` 消费者（`cmd/` 仅 agent、control），`remote_images.download_url` 主要来自运维种子；
    因此该条在现版本更多是“防御纵深/未来 worker 接入后的高危”，故列 Medium 而非 High。
- 修复建议：
  - 下载前解析域名并拒绝私网/环回/链路本地/云元数据地址，且校验连接实际 IP（防 DNS rebinding：下载前后校验、或用代理做出口策略）。
  - 强制 SHA-256 非空并强校验；幂等命中路径也必须重新校验哈希；产物路径包含 `local_image_id`/tenant 哈希，不能只用显示名。
  - curl 使用 `--proto-redir '=https'`、`--max-filesize`、`--connect-timeout`、`--max-time`，并加 `-L` 或明确拒绝重定向；
    下载后先 `stat`/读取限长再校验。
  - 镜像下载进程降权/隔离（非 root，独立网络命名空间/出口 allowlist）。
- 置信度：中（SSRF 与同名缓存投毒代码事实明确；触发依赖控制面写入 download_url 的路径，当前仓库未闭环）。

---

### [Medium] 自动更新器信任模型：checksums 与二进制同源、默认 auto、以 root 从第三方仓库替换自身，无独立签名

- 位置：`internal/updater/updater.go:107-141`（默认 `KC_AUTO_UPDATE=auto`）、
  `:313-322` 与 `:399-448`（archive 与 `checksums.txt` 均从同一 `gitee.com/yuntianojo/kvmcloud` 或 `github.com/ojoti/kvmcloud` 的同一 tag 下载）、
  `:326-384`（SHA-256 校验 → 解压 → 替换 → systemd 重启）、`:481-504`（root 权限原子替换 `/usr/local/bin/*`）、
  `:573-596`（重定向只校验主机名，不校验 scheme/证书固定）。
- 根因：
  1. “SHA-256 校验”与二进制来自同一发布源/同一账号：只能防传输损坏，不能防上游仓库/发布账号被攻陷或维护者恶意发布。
  2. 发布者身份是第三方账号（`giteeOwner=yuntianojo`、`githubOwner=ojoti`），没有对本项目发布者的签名信任链、没有 key pinning、
     没有双人发布/审批；控制面与所有节点均以 root 自动从这些仓库更新（默认 auto，6 小时间隔），一旦上游账号失守即全集群 root RCE。
  3. 重定向守卫仅检查 host（`allowedHost`），不限制 `https` scheme（Go 会跟随 https→http 降级），也未固定证书/公钥；
     非 systemd 环境下替换后直接返回成功、不做健康验证（`swapAndRestart` 的 `unitIsActive` 分支）。
  4. 版本 tag 是唯一输入，`tagRe` 只保证 `vX.Y.Z`；攻击者控制账号后发布 `v99.0.0` 即会被全部节点采信。
- 攻击场景/PoC：
  - 获取 Gitee `yuntianojo/kvmcloud` 或 GitHub `ojoti/kvmcloud` 账号（钓鱼/凭证泄露/供应链社工），或上游维护者恶意提交：
    发布 `v9.9.9` release，上传植入后门的 `kvmcloud-agent_linux_amd64.tar.gz` 与匹配的 `checksums.txt`。
  - 所有节点/控制面在 ≤6h 内自动下载、校验通过（checksum 就是攻击者提供的）、原子替换二进制并 `systemctl restart` → 以 root 执行后门；
    失败回滚逻辑无法防御“成功启动的恶意版本”。
  - `redirectGuard` 的 host 白名单不能阻止上游账号在 release 资产中返回任意内容；若攻击者能控制任一 allowed 子域，也可降级 http 传输（低概率但代码未设防）。
- 修复建议：
  - 引入独立信任根：release 产物用 minisign/cosign/Sigstore 签名，二进制内固定公钥并验证 `checksums.txt`/归档签名；签名私钥离线保存。
  - checksums 与归档至少不要同源信任：签名清单里固定哈希，或从第二个独立通道获取清单并做一致性校验。
  - 默认关闭自动更新（改为 check/manual），auto 需显式运维开启并限定 channel/版本范围；生产建议由内网镜像/发布服务器分发。
  - 更新前校验目标主机、归档 MIME/大小/签名，更新后做功能健康检查；`redirectGuard` 强制 https 且做证书 pinning。
- 置信度：高（信任模型与默认值均为代码事实；触发需上游发布链失守）。

---

### [Medium] 重装镜像富化按 name 全局匹配 local_images，未按租户/集群过滤 → 跨租户镜像替换

- 位置：`internal/coreapi/agent_commands.go:250-305`（`enrichReinstallPayload`：
  `FROM local_images li JOIN remote_images r ... WHERE li.name = $1 AND li.pull_state='available' ORDER BY li.updated_at DESC LIMIT 1`，
  **没有 `li.tenant_id` / 可见性条件**；image_id 分支同样只按 id 查询）、
  `internal/coreapi/vm_actions.go:346-375`（受理时按租户可见性校验 image_source_name）、
  `internal/coredb/003_images.sql:76`（`local_images` 唯一索引是 `(name, tenant_id)`，允许跨租户同名）。
- 根因：重装受理阶段校验的是“租户可见的某个 local_images”，但写入 task payload 的只有 `image_source_name` 字符串；
  真正解析下载地址/池路径发生在 Agent 领取时的 `enrichReinstallPayload`，该查询丢掉了租户维度，且按 `updated_at DESC` 取最新一条。
  当两个租户（或平台源与租户源）存在同名镜像时，租户 B 的重装可能解析到租户 A 的私有镜像（ID、storage_ref、download_url、sha256 全来自 A 的行）。
- 攻击场景/PoC：
  - 租户 A 创建/拉取名为 `ubuntu-24.04-lts` 的私有镜像（含自定义后门），其 `local_images.updated_at` 较新；
    租户 B 也使用平台源同名镜像。B 发起 `POST /api/v1/vms/<id>/reinstall {"image_source_name":"ubuntu-24.04-lts"}`（通过 B 的可见性校验）。
  - Agent 领取时富化查询命中 A 的行（最新），B 的 VM 被用 A 的镜像下载地址/池路径重建 → A 获得对 B 的 VM 磁盘内容的控制/读取，
    或 B 的重装因 A 的私有 URL 不可达而失败（跨租户 DoS）。
  - 由于 `storage_ref`/download_url 均来自对方行，B 侧无法从 API 察觉；审计日志只记录 B 的动作与名称。
- 修复建议：
  - 受理阶段把已解析并校验过可见性的 `local_images.id` 写入 task/outbox payload，领取时按 id 查询；如必须用 name，则查询增加
    `li.tenant_id IS NULL OR li.tenant_id = task.tenant_id` 并且按 task.tenant_id 精确定位。
  - 对 `local_images` 的 name 解析加 `FOR SHARE`/状态与可见性断言，确保受理时与执行时是同一行。
  - 增加名称展示区分（平台/租户前缀）与跨租户冲突告警。
- 置信度：高（查询缺租户条件直接可见）；实际触发需要同名镜像（平台默认镜像名固定，概率不低）。

---

### [Medium] 用量上报 `/api/v1/agent/usage` 仅凭 hostname：可伪造 egress 计量、扣减流量包/制造 overage

- 位置：`internal/coreapi/api.go:129-134`（`/agent/usage` 未挂 identity）、
  `internal/coreapi/usage.go:45-87`（仅 `hostname` 归属校验）、`:90-151`（`recordUsage` 校验 VM 在该节点后直接入账 + FIFO 抵扣）、
  `internal/coreapi/usage.go:131-146,153-226`（唯一键 `(vm_id, attachment_epoch, sequence)` 可由请求方任意选择）。
- 根因：端点没有节点凭据，`hostname` 可从无鉴权 `/api/v1/nodes` 获得；只要知道目标 VM 的 UUID 与所在节点，任何人都可以
  用随机 `attachment_epoch` + 递增 `sequence` 构造大量“合法”上报，`recordUsage` 校验 `vms.node_id` 后即插入 `usage_reports` 并从
  租户的 `traffic_packages` 中 FIFO 扣减、超额写 `traffic_debits(kind='overage')`。
- 攻击场景/PoC：
  - `POST /api/v1/agent/usage?hostname=node-01`，body：
    `{"entries":[{"vm_id":"<目标VM UUID>","attachment_epoch":"<随机UUID>","sequence":1,"egress_delta_bytes":1000000000000,"period_start":"2026-01-01T00:00:00Z","period_end":"2026-01-02T00:00:00Z"}]}`
    → 返回 `accepted`，目标租户流量包被扣光并产生巨额 overage 账单（财务面 DoS/账单污染）；对调用者自有 VM 也可刷高/刷低账单
    （伪造重复上报的 `duplicate` 语义也由攻击者控制 epoch/sequence）。
  - 影响：计费数据完整性、租户流量包被恶意消耗；审计链只记录 node_id/hostname，无法证明是真实节点上报。
- 修复建议：
  - 与命令通道一样改为每节点密钥/mTLS + 请求签名（含 ts/nonce），服务端依据节点身份校验 VM 归属；
  - `attachment_epoch` 由服务端在 VM 启动时签发，sequence 服务端单调校验；不接受客户端任意选择；
  - 与节点侧 `virsh domstats` 的可信采集对账（采样指纹/周期签名），异常增量告警/人工复核。
- 置信度：高（无鉴权直连 + 可伪造计量代码事实）；利用需已知目标 VM UUID（租户/日志/接口泄露面可提供）。

---

### [Medium] 重置密码口令进入 virsh argv 与错误日志：进程列表/日志可读取明文

- 位置：`internal/agentlib/vmops.go:112-131`（`ResetPassword` 把 `password` 拼进 `virsh qemu-agent-command` 的 JSON **argv**）、
  `internal/agentlib/qos.go:68-73`（`combined` 的 error 包含 `c.Args[1:]`，即完整命令行含口令）、
  `cmd/agent/command_loop.go:395-403`（失败时 `log.Warn(..., "err", err)` 落日志）、
  `cmd/agent/main.go:70`（slog JSON 输出到 `/var/log/cloud/agent.log`/journald）。
- 根因：口令通过命令行参数传给 virsh；任何本机用户可在进程存活期间读 `/proc/<pid>/cmdline`（或 `ps -ef`）看到明文；
  virsh 失败时错误信息把完整参数（含密码 JSON）写回 error，Agent 日志进一步持久化。日志/进程列表可能被采集、转发、备份，
  扩大泄露面。
- 攻击场景/PoC：
  - 本机低权限用户/被入侵的其他服务循环执行 `ps -eo args | grep guest-set-user-password` 或读 `/proc/*/cmdline`，在租户执行改密期间抓取
    `{"execute":"guest-set-user-password","arguments":{"username":"root","password":"<明文>"...}}`。
  - 改密失败（qemu-ga 不存在/拒绝）时，`guest agent 不可用 ...: virsh qemu-agent-command ... {"password":"..."}` 被写入 Agent 日志，
    有日志读取权的运维/日志系统可获取；错误文本同时被回报给控制面（虽然 `sanitizeErrorCode` 会截断到 64 字符，口令通常被截掉，
    但日志侧是完整明文）。
- 修复建议：
  - 改用不经 argv 的通道传递口令：libvirt Go 绑定直接调用 `virDomainQemuAgentCommand`（口令仅内存），或通过 stdin（如 `virsh` 的
    可读路径/临时 0600 文件）传递；禁用进程参数携带敏感数据。
  - `combined` 记录参数时对疑似敏感字段（password/secret/token）做脱敏；错误日志只记退出码与首行 stderr。
  - 日志目录 0700、限制 journald 访问，禁止把 Agent 日志接入低权限聚合。
- 置信度：高（代码直接可见；影响前提是攻击者能在节点上读进程/日志）。

---

### [Medium] `Provisioner.BaseImage` 是跨命令可变状态且 storage_ref 未按 DataDir 解析：跨租户镜像污染/建机失败

- 位置：`internal/agentlib/provision.go:93-100`（`if spec.ImagePath != "" { p.BaseImage = spec.ImagePath }`，修改的是共享 `Provisioner` 字段）、
  `:137-157`（`qemu-img create -b p.BaseImage`）、
  `cmd/agent/command_loop.go:270-277`（`ImagePath: p.LocalImage` 来自命令 payload）、
  `internal/coreapi/vm.go:229-238,420-437`（`local_image_storage_ref` 取 DB 的 `images/<uuid>.qcow2` 相对路径）、
  `internal/agentlib/imagepipeline.go:78`（镜像实际落盘为 `DataDir/images/<name>.qcow2`）。
- 根因：
  1. `BaseImage` 本应是配置默认值，却被任何一次带 `ImagePath` 的建机命令覆盖；后续所有不带 `ImagePath` 的 `vm.create`（例如
     `image_id` 走经典 `images` 表回退的请求，`internal/coreapi/vm.go:273-306`）都会继承上一个租户的镜像作为 backing file，
     存在跨租户镜像内容泄露/后门风险。注释声称 `local_image_storage_ref` 是“本地 qcow2 绝对路径”，
     但 DB CHECK 规定 `storage_ref ~ '^images/[0-9a-f-]{36}\.qcow2$'`（`internal/coredb/coredb.go:488`），是相对路径；
     Agent 未与 `DataDir` 拼接，直接交给 `qemu-img -b`，相对路径按 Agent 工作目录（systemd 默认 `/`）解析，通常指向
     `/images/...` 不存在 → 建机失败；而 `p.BaseImage` 仍被污染，影响该 Agent 进程后续所有 VM。
  2. 两个循环（`provision_loop.go` 与 `command_loop.go`）共享同一个 `Provisioner`；`agentMu` 只串行化执行，不能隔离字段状态。
- 攻击场景/PoC：
  - 恶意租户 A 先创建一台使用自定义/私有镜像的 VM（带 `local_image_storage_ref=images/<uuid>.qcow2`），使 Agent 的 `BaseImage` 指向 A 的镜像；
    随后受害租户 B 创建一台走经典 `images` 回退的 VM（payload 无 `local_image_storage_ref`）→ B 的 disk 以 A 的镜像为 backing file，
    B 的 guest 可读取 A 镜像中未 COW 的块（跨租户数据泄露），或反过来 A 在 B 的底层镜像中预置内容/后门。
  - 即使路径解析失败，`BaseImage` 被污染后该节点后续所有无 ImagePath 的建机持续失败（节点级 DoS），直到 Agent 重启或管理员重新配置。
- 修复建议：
  - 移除 `p.BaseImage = spec.ImagePath` 的副作用；把本次镜像路径作为局部变量传入 `prepareDisk`；`BaseImage` 只读。
  - `local_image_storage_ref` 在控制面输出绝对路径（`DataDir` 由节点上报/配置）或 Agent 明确 `filepath.Join(DataDir, ref)` 并做越界校验；
    不要依赖 DB 中的相对路径语义。
  - 每次建机校验 backing 文件存在、属主/权限、哈希（与 `local_images.observed_sha256` 比对），失败回滚配置。
- 置信度：高（字段污染事实）；“跨租户泄露”可达性取决于镜像路径能否被正确解析（当前更像建机失败/节点 DoS，故列 Medium）。

---

## 附：跨模块/已核查说明

- **跨模块（auth 范围）**：legacy 管理面 `/api/v1/nodes`、`/api/v1/legacy/vms`、`/api/v1/events`、`/api/v1/alerts`、`/api/v1/pools`
  等注册在无中间件的组上（`internal/api/api.go:97-132`），是 C1 枚举 hostname/node_id、M4 枚举节点的前置条件；建议 auth 审计合并定级。
- **跨模块（infra 范围）**：控制面 gRPC `:9443` 与 HTTP 端口均监听所有接口（`CONTROL_GRPC_ADDR=:9443`，`install.sh:404-434`），
  无 TLS；安装器把同一 JOIN_TOKEN 复制到每个节点（`install.sh:538-557`），与 H2 的供应链/网络边界结论重叠。
- **已核查、未发现可直接利用问题**：
  - `internal/agentlib/qos.go` 的 `ExecRunner` 全部为 `exec.Command` 参数列表、二进制名字面量白名单，未见 `sh -c`/shell 拼接；
    nft NAT 渲染对协议/端口/IPv4/接口名校验完整（`nftables.go:117-131,59-72`）。
  - `internal/updater/updater.go:652-708` 的 tar 解压具备 zip-slip、符号链接跳过、总量上限；`:481-518` 有备份/回滚。
  - 镜像落盘名 `imageNameRe`、VM 名 `vmName` 在控制面有正则校验；`tar`/`genisoimage`/`systemctl` 调用点参数安全。
  - `internal/coreapi/vm.go:118-123` 对 SSH 公钥做了前缀/换行校验；`internal/agentlib/provision.go:301-307` 还做了二次去换行。
- **未实现/死代码导致的“不可达”备注**：`internal/api/vm_lifecycle.go` 的 `NewLifecycleAPI` 无装配；`image.source.sync`
  无 worker 消费者（仓库 `cmd/` 仅 agent/control）；`internal/coreapi/enrollment.go` 的安全接入（一次性 token+SPKI）未被 gRPC 使用。
  这些不降低 C1/C2/H1/H2 的严重性（它们走的是仍在生产注册路由上的旧链路），但影响 M1/M3 的实际触发概率，已在相应条目中标注。
- **测试缺口**：`internal/agentlib/nftables_test.go` 只覆盖 NAT，未覆盖安全组 CIDR；`internal/coreapi/agent_commands_test.go`
  的用例本身就直接调用未鉴权端点，说明“内网信任域”是既定假设而非遗漏校验——本次审计将该假设本身作为 Critical 风险。
