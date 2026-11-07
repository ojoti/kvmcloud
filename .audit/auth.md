# kvmcloud 控制面鉴权 / 会话 / API Key / 租户隔离 安全审计

- 审计对象：`F:\my\idc.mian\kvm` 当前工作区（只读，未修改源码/git 状态）
- 审计范围：`internal/coreapi/{auth,apikeys,api,readonly,list_extra,settings,enrollment,billing}.go`、`internal/coredb/coredb.go`、`deploy`/`internal/coredb` 下 RLS/角色/seed 迁移、`cmd/control/{coreapi,main}.go`；对 `internal/api` legacy 面只做交叉核对（见文末协同说明）
- 方法：逐行读实现与 SQL（不采信注释）、核对角色/策略与实际连接角色、按请求路径追踪 scope/tenant/RLS 绑定；`git log/diff` 仅用于理解近期改动，结论以工作区代码为准
- 结论统计：**Critical 1 / High 1 / Medium 9 / Low 2**（共 13 条；另附“已核对未发现问题”清单）

---

### [Critical] Agent 命令领取/回报/用量通道完全无鉴权，跨租户命令 payload 可被劫持（含 VM 重置口令明文）

- 位置：`internal/coreapi/api.go:118-134`（`/agent/commands/pending`、`/agent/commands/report`、`/agent/usage` 直接注册在无中间件的分组上）；`internal/coreapi/agent_commands.go:872-970`；`internal/coreapi/usage.go:45-151`；身份解析 `agent_commands.go:83-109`（`AgentResolveNodeIDByHostname`）；敏感 payload 产生点 `internal/coreapi/vm_actions.go:224-249`、返回 `agent_commands.go:216-218,914-918`
- 根因：这三个“内部 Agent 通道”不挂 `a.identity()`，也不校验任何共享密钥、节点证书或来源 IP；节点身份完全由可伪造的查询参数 `?hostname=` 决定（`agentCommandsPending`/`agentCommandsReport`/`AgentUsageReport` 均只做 `hostname -> nodes.id` 解析）。代码注释自称“内网信任域”，但控制面 HTTP 监听 `CONTROL_HTTP_ADDR`（安装器默认 `:20000-29000` 全网卡，见 `install.sh:377-387`），并没有网络层强制。另一个独立缺陷：`AgentClaimCommands` 的 `outbox_events` 跨租户领取依赖 `KVMCLOUD_CORE_WORKER_DSN` 的 worker 角色策略（`004_worker_grants.sql:36-51`，`USING (true)`）；未配置时回退主连接，会在 RLS 下返回空（见第 11 条），属于“偶然不可用”而非鉴权。
- 攻击场景/PoC：
  1) 任意租户成员（`dashboard:read` 角色的最小权限 viewer/billing 均可）先 `GET /api/v1/node-overviews` 拿到全部节点 `hostname`（`nodes_readonly.go:49-58,118-121`），或直接猜测 `node1`/`hostname`。
  2) `GET /api/v1/agent/commands/pending?hostname=<节点主机名>` → 作为该节点领取命令，返回 `event_id/task_id/tenant_id/vm_id/kind/payload`；`vm.reset_password` 任务的 payload 含**目标租户 VM 的 root 明文口令**（`vm_actions.go:230-236` 写入 outbox payload，`agent_commands.go:216-218` 原样返回）。真实 Agent 的轮询会被 SKIP LOCKED 竞争，攻击者可持续窃取并拖延投递 30 分钟（lease）。
  3) 用窃得的 `event_id/task_id` 调 `POST /api/v1/agent/commands/report?hostname=` 伪造成功/失败：会推进 `vm.create` 为 running 或 error 并释放租户配额/节点预留，收敛 NAT/电源/快照/重装等状态（`agent_commands.go:396-493`），影响属于其它租户的业务。
  4) `POST /api/v1/agent/usage?hostname=<节点>`，body 里任意 `vm_id`/`egress_delta_bytes`，可给任意租户刷用量、扣穿流量包并制造 overage（`usage.go:90-226`）。该路径内部先做未绑定租户的 `SELECT vms`（`usage.go:114-125`），当前默认 DSN 下会被 RLS 过滤而返回 `vm_not_on_node`；若 DB 角色是 BYPASSRLS/超用户，则直接可利用。
  - 前置条件：命令领取/回报需 `KVMCLOUD_CORE_WORKER_DSN` 指向 `kvmcloud_core_command_worker`（设计文档要求的加固部署）或 DB 角色可绕过 RLS；用量注入需 BYPASSRLS/超用户 DSN。
- 修复建议：Agent 通道必须有独立鉴权：每节点客户端证书/mTLS（或至少每节点高熵 token + `node_id` 绑定）并在服务端校验 `node_id` 与证书 SAN/主机名一致；把 `hostname` 从身份凭据降为被签名的声明。禁止 HTTP 拉取接口匿名可达（独立监听口 + 网络 ACL + 应用层鉴权双重）。命令 payload 不落明文长期机密（重置口令走一次性领取+确认令牌），限制单节点同一时刻只有一个有效领取者并做异常审计。
- 置信度：高（无鉴权与 payload 含明文口令均为确凿代码事实；默认单机 DSN 下“能否领到行”受 RLS 偶然影响，但这是实现缺陷而非安全控制，换成设计要求的 worker DSN 即完全可利用）

### [High] 静态 break-glass 令牌 `KVMCLOUD_CONSOLE_TOKEN` 是永久不可撤销的全权凭据，且可能同时充当 admin 初始密码

- 位置：`cmd/control/coreapi.go:90-117`（`authenticate` 回退常数时间比较静态 token）、`27-32`（`consoleScopes`）、`124-143`（初始密码优先级）；`internal/coreapi/auth.go:356-357,409-430`（epoch 只由 `SetPassword` bump）；`install.sh:393,396,416-417,429`；`web/src/App.vue:53-55`、`docs/deploy.md:168,282`
- 根因：会话令牌（Redis + epoch）与静态令牌是两套体系：静态令牌命中后直接返回固定 `ConsolePrincipalID` 主体（`consoleScopes`，含 `settings:write`、`billing:write`、`nodes:enroll`、`bandwidth:priority:high`），完全不查 `principals.disabled_at`、不参与 epoch、不受 `passwd` 影响；唯一失效方式是修改 `/etc/cloud/control.env` 并重启。`BootstrapAdmin` 在 `ADMIN_PASSWORD` 为空时把 `consoleToken` 当 admin 初始密码写入 bcrypt（`coreapi.go:131-139`），使同一 secret 同时是“永久 Bearer”和“可登录口令”，而 `cmd/control passwd` 只改 DB 哈希 + bump 会话 epoch，**不会撤销静态令牌**，也不撤销该主体签发的 API Key。文档/安装摘要又引导用户 `grep KVMCLOUD_CONSOLE_TOKEN /etc/cloud/control.env` 并粘贴到浏览器（`App.vue:53-55`），该 token 会进入浏览器 localStorage / 代理日志 / 运维聊天记录。
- 攻击场景/PoC：任意途径获得该 token（control.env 备份、安装日志、浏览器 localStorage XSS、运维复制粘贴）后，`Authorization: Bearer <token>` 即获得控制面全权，且管理员在“发现泄露 → passwd admin 改密”之后仍然有效（因为该主体不是 admin，也没有 epoch 检查）。若部署未设置 `ADMIN_PASSWORD`（`config/control.env.example:40-46` 默认留空），admin 的用户名密码就是该 token，改密后旧 token 仍可 break-glass 登录。可配合第 6 条铸造带 `platform:read` 的 API Key 做持久化。
- 修复建议：默认关闭静态令牌 fallback（需显式 `KVMCLOUD_CONSOLE_BREAK_GLASS=1` 才加载），并给它独立可撤销 secret/过期时间；禁止同一个 secret 同时作为 admin 初始密码（`BootstrapAdmin` 在 `ADMIN_PASSWORD` 为空时跳过创建并告警）；启用密码登录后把静态令牌主体降权或改用一次性恢复流程；`passwd`/禁用主体时同步轮换静态令牌主体；为静态令牌使用单独审计 action（当前登录审计本身也失败，见第 8 条）。
- 置信度：高（代码路径确凿；`ADMIN_PASSWORD` 为空的触发条件在安装器默认部署中不满足，但 `config/control.env.example` 默认空、手工/老部署容易满足）

### [Medium] owner 角色绑定平台级作用域：多租户场景下租户 owner 即平台管理员（跨租户财务读取 / 替换 TLS / 改节点网络）

- 位置：`internal/coreapi/auth.go:94-112`（`roleScopes("owner")` 含 `platform:read`、`settings:write`、`nodes:enroll`、`bandwidth:priority:high`）；`internal/coreapi/billing.go:34-50`（`beginPlatformRead` 只看 `p.Scopes["platform:read"]`）；`internal/coredb/010_platform_read.sql:21-38`；`internal/coreapi/settings.go:67-118`；`internal/coreapi/nodesettings.go:128-180`；`internal/coreapi/enrollment.go:47-58`
- 根因：scope 模型不区分“平台管理员”与“租户管理员”：`owner` 同时持有平台作用域，而 handler 只校验 scope、不校验 `p.TenantID == coredb.PlatformTenantID`。`platform:read` 会让 `beginPlatformRead` 绑定 `app.platform_read='true'`，010 的 `platform_read` 策略对 `billing_ledger/traffic_orders/traffic_packages/tenant_wallets/usage_reports/traffic_debits/tenants/...` 放行全平台行；`settings:write` 可上传控制台 TLS 证书/私钥；`nodes:enroll` 可签发节点接入令牌。当前代码只种了平台租户（`coredb.go:587-607`），没有租户/成员 CRUD 接口，租户 owner 只能由运维 SQL 写入——一旦按多租户模型开通租户 owner，这些能力立即成为越权。
- 攻击场景/PoC：运维 SQL 开通租户 A + `tenant_memberships(tenantA, userA, 'owner')` 后，userA 登录（会话 tenant=tenantA；`platform:read` 来自角色而非租户）：
  - `GET /api/v1/billing/wallets`、`/billing/ledger`、`/billing/usage-summary` → 读到**所有租户**的钱包余额、账单流水与用量（010 策略 AND 会话变量，返回全量行）；
  - `GET /api/v1/tenants` → 全平台租户清单；
  - `PUT /api/v1/settings/tls` 上传攻击者证书 → 之后所有管理员访问内置 HTTPS 时被 MITM（前提是 `a.tls != nil`）；
  - `PUT /api/v1/nodes/<任意节点>/network` → 改全局节点 NAT/桥接、登记/覆盖公网 IP；`POST /api/v1/nodes/install-token`（修复 AdminDB 接线后）可向平台集群注入节点。
  注意：在“最小权限 DSN”（`kvmcloud_core_api`）部署下这些全部生效；默认安装用迁移属主时 `platform_read` 策略因 `TO` 角色不匹配而静默退化为租户视图（见第 11 条），只是把越权变成功能缺失，并非安全设计。
- 修复建议：拆分为 `platform_admin`（或仅平台租户 owner）+ 租户角色；`platform:read`、`settings:*`、`nodes:enroll` 在 handler 里要求 `p.TenantID == PlatformTenantID`（或独立中间件）；010 的 `platform_read` 绑定前强制校验主体属于平台租户；租户 owner 只保留本租户资源管理权。
- 置信度：中（越权代码路径确凿；需要存在非平台租户的 owner 账号，当前无 API 开通入口，故置信度扣减，但这是产品声明的多租户模型下的直接后果）

### [Medium] 登录用户名枚举：不存在的用户跳过 bcrypt，存在且有密码的用户耗时约 200-400ms（明显时序差）

- 位置：`internal/coreapi/auth.go:145-168`（统一 401 响应）、`219-268`（`verifyPassword`）、`237`（`bcrypt.CompareHashAndPassword`，cost 12）
- 根因：用户不存在（`sql.ErrNoRows`）、被禁用（`errPrincipalDisabled`）、无密码（`errNoPasswordSet`）都在 bcrypt 之前快速返回；只有“存在+启用+有密码”才执行 bcrypt cost 12。虽然状态码/错误码统一为 401 `invalid_credentials`，但响应时间差达数量级。限速是“按用户名”的（见下一条），每个候选用户名第一次尝试不会触发 429，因此枚举不受限。
- 攻击场景/PoC：未认证攻击者对任意候选用户名各发一次 `POST /api/v1/auth/login {"username":"...","password":"x"}`，测量 RTT/服务端处理时间（多次取中位数）：返回约 1-5ms 为不存在/禁用，约 200-400ms 为存在且有密码。由此得到有效管理员/租户用户名清单，再配合密码喷洒（每个账号 5 次/15 分钟窗口）或社会工程。`admin` 默认名 + 时序确认可快速定位唯一管理员。
- 修复建议：用户不存在/无密码/禁用时也执行一次固定 dummy bcrypt（`bcrypt.CompareHashAndPassword(dummyHash, password)`）以对齐耗时；对禁用/无密码路径做同样处理；增加按 IP/全局的低阈值限速与延迟抖动；考虑统一改为 Argon2id 并对所有路径恒时比较。
- 置信度：高（代码路径与时序特征明确；实际可利用性取决于网络抖动，但 bcrypt cost 12 的差值足够大）

### [Medium] 登录锁定时长按用户名全局计数：未认证攻击者 6 次请求即可锁死 admin 15 分钟，且正确密码也被拒

- 位置：`internal/coreapi/auth.go:47-50`（Lua INCR+EXPIRE）、`144-151`（`count > loginFailMax` 直接 429）、`164-166`（失败计数）、`177`（成功清零）
- 根因：限速键 `loginFailKey(username)` 只按用户名、无 IP/无全局维度；计数器在验证密码之前 INCR，第 6 次请求即 429，早于密码校验，因此账号被锁期间**正确密码也登不进来**；`EXPIRE` 只在第一次 INCR 时设置，攻击者只需每 15 分钟重复 6 次请求即可维持永久锁定。计数器跨部署全局共享，正常用户的 5 次输错同样会锁自己。
- 攻击场景/PoC：`for i in 1..6; do curl -X POST https://<control>/api/v1/auth/login -d '{"username":"admin","password":"x"}'; done` → 第 6 次 429 `login_locked`；之后每 15 分钟重复一次，管理员无法用用户名密码登录（只能用静态令牌 break-glass，而静态令牌本身可能是同一 secret，见第 2 条）。可对所有已知用户名批量锁定，制造运维不可用。
- 修复建议：改为“先验证密码、仅对失败计数”，或校验通过时允许登录并清零；限速维度加入客户端 IP/网段与全局阈值，配合指数退避/CAPTCHA；锁定状态不应对正确凭据生效；返回与普通失败相同的响应以不产生额外差异。
- 置信度：高（逻辑与原子脚本行为确定；与 `infra.md` 中“登录限速只按用户名计数”为同一根因，跨报告去重时保留一条即可）

### [Medium] `CreateAPIKey` 未把请求 scope 限制在调用者自身 scope 内，可铸造超出调用者权限的密钥（静态令牌可提权到 `platform:read`）

- 位置：`internal/coreapi/apikeys.go:146-187`（仅对照 `apiKeyScopesAllowed` 白名单，没有 `p.Scopes` 子集校验）、`45-53`；调用者 scope 来源 `cmd/control/coreapi.go:27-32`（静态控制台令牌**不含** `platform:read`）；`auth.go:94-112`；`010_platform_read.sql:21-38`
- 根因：签发的密钥 scopes 只受全局白名单约束，不受签发者当前 scopes 约束。静态 console 令牌的 `consoleScopes` 明确没有 `platform:read`（这是有意的隔离：break-glass 不读全平台财务数据），但它拥有 `settings:write`，可以 `POST /api/v1/api-keys` 请求 `scopes:["platform:read","billing:read",...]`，拿到明文 `kc_` 密钥后通过 `beginPlatformRead` 读取全平台账单/钱包。任何未来“受限管理员”角色都可同样扩权；这也违背最小权限。
- 攻击场景/PoC：用 break-glass 令牌调用
  `POST /api/v1/api-keys`，Header `Idempotency-Key: <16+ chars>`，body `{"name":"x","scopes":["platform:read","billing:read","tenants:read"]}` → 响应含 `key`；随后 `Authorization: Bearer kc_...` 调 `GET /api/v1/billing/ledger`，若部署为 `kvmcloud_core_api` 角色（010 策略生效）则返回所有租户流水。
- 修复建议：`for each s in req.Scopes { if !p.Scopes[s] { 422/403 } }`；对 `platform:read` 额外要求平台租户主体；只允许 owner/平台管理员创建含平台作用域的密钥；审计记录密钥 scope 时标明签发者。
- 置信度：高（代码事实；`platform:read` 是否真正跨租户取决于第 11 条所述角色/策略生效条件，默认安装下会退化为本租户视图）

### [Medium] 撤销生命周期不完整：禁用/删成员/改角色不失效既有会话；改密不撤销 API Key；会话无绝对上限；`tenants.state='suspended'` 未在鉴权路径执行

- 位置：`internal/coreapi/auth.go:296-344`（`ResolveSession` 只读 Redis 快照与 epoch，不查 DB/`disabled_at`/membership）、`356-357,409-430`（只有 `SetPassword` bump epoch）、`apikeys.go:86-135`（API Key 每次查 `principals.disabled_at`，但不看租户 suspended）；`api.go` 路由表中没有禁用/改密/改角色端点；`vm.go:187-189`（仅 CreateVM 检查 `tenants.state='active'`）
- 根因：会话快照携带 `tenant_id/role/scopes/epoch`，服务端仅比较 Redis epoch。仓库里唯一 bump epoch 的代码是 CLI `passwd`（`SetPassword`）。没有“禁用主体”“改角色”“移除成员”“停用租户”的实现或 API：运维若用 SQL 修 `principals.disabled_at`/删 `tenant_memberships`/改 role，被影响用户的已登录会话仍然有效，且每次请求 `luaSessionTouch` 滑动续期 24h、无绝对过期——只要每天使用就永不过期；`passwd` 改密也不会撤销该主体已签发的 API Key（expires 最长 730 天）与第 2 条的静态令牌；`tenants.state='suspended'` 只在 CreateVM 里检查，读接口/API Key/登录都照常。
- 攻击场景/PoC：员工 A 被辞退，DBA 执行 `DELETE FROM tenant_memberships ...` 或 `UPDATE principals SET disabled_at=now()`；A 的浏览器仍持有旧会话 token，继续 `GET /vms`、`GET /audit-logs`、API Key 可用（若禁用 principals 则 key 拒绝，但删 membership 会被 api_keys 外键挡住，运维往往选择改 role 或删 membership 失败）；改密后 A 事先签发并持有的 API Key 仍可调用。租户被 suspend 后其用户仍可登录并读取/修改（除建机外）资源。
- 修复建议：会话记录加绝对过期（如 12h/7d）；每次请求或短周期内回查 `principals.disabled_at` 与 membership（或引入 `principal_version`，任何状态变更都 bump 并在会话中比对）；提供管理员禁用/改角色/撤销 API Key 端点并在变更时 bump epoch；`SetPassword` 支持撤销该 principal 全部 API Key；登录/鉴权入口检查 `tenants.state='active'`（API Key 同理）。
- 置信度：高（代码中不存在相关实现；运维 SQL 是唯一变更途径）

### [Medium] 登录审计与 TLS 变更审计的 INSERT 必然被 RLS 拒绝：登录事件静默丢失，证书已热加载后才返回 503

- 位置：`internal/coreapi/auth.go:397-405`（`auditNoTx` 直接 `a.DB.ExecContext` 插入 `audit_logs`，事务未绑定 `app.tenant_id`）、`179-182`（错误被忽略）；`internal/coreapi/settings.go:152-181`（`settingPutAudited` 同样未 `set_config('app.tenant_id')`）、`99-118`（先 `tls.Upload` 落盘热加载，再写设置/审计，失败返回 503）；`internal/coredb/001_schema.sql:501-552`（`audit_logs` ENABLE/FORCE RLS，`tenant_isolation` 的 `WITH CHECK` 依赖 `current_setting('app.tenant_id')`）
- 根因：`audit_logs` 是 FORCE RLS 表，`tenant_isolation` 策略的 `WITH CHECK` 是 `tenant_id = nullif(current_setting('app.tenant_id',true),'')::uuid`。`auditNoTx`/`settingPutAudited` 在普通连接上直接 INSERT（未调用 `beginTenant`，GUC 为空），任何非 BYPASSRLS 角色都会得到 `SQLSTATE 42501 new row violates row-level security policy`。登录路径把该错误吞掉（`_ = err`），所以**登录成功/失败都没有审计记录**；TLS 路径返回 `transaction_retry` 503，但 `tlsmgr.Upload` 已经把私钥写盘并在内存生效，控制台实际已换证书而管理员以为失败，审计表没有记录。
- 攻击场景/PoC（影响/利用）：对安全运营而言，认证事件与 TLS 私钥替换没有任何 append-only 记录，攻击者获得静态令牌/会话后无需担心留下登录审计；TLS 替换之后即使运维以为回滚失败，实际证书已生效（可持续 MITM）。复核方式：在默认安装上登录成功后 `GET /api/v1/audit-logs` 看不到 `logins` 记录；`PUT /settings/tls` 返回 503 但 `curl --cacert` 已能用新证书。
- 修复建议：所有审计写入必须走绑定 `app.tenant_id` 的事务（平台级审计绑定 `coredb.PlatformTenantID`），或为运行角色增加仅 INSERT 的 `TO <runtime_role>` 策略；不要吞掉审计错误（登录审计失败应记录到独立日志/本地审计）；把 `tls.Upload` 移入“审计成功后再生效”的顺序（或补偿回滚）。
- 置信度：高（RLS 语义与代码路径确定；若部署用超级用户 DSN 则 RLS 被绕过，审计会意外成功，属另一种配置风险）

### [Medium] 密码重置明文写入 `idempotency_keys.response_body`（并在 outbox payload 中留存），与“明文仅本次响应可见”的实现声明矛盾

- 位置：`internal/coreapi/api.go:374-384`（`cacheIdempotentResponse` 把整个响应体写入 `idempotency_keys.response_body`）；`internal/coreapi/vm_actions.go:262-270`（响应体含 `password`）、`230-249`（同一明文写入 `outbox_events.payload`）；`internal/coredb/001_schema.sql:486-499`（`response_body jsonb`，24h TTL）
- 根因：`ResetVMPassword` 为了幂等重放把包含新 root 口令的响应 JSON 缓存进数据库；`vm_actions.go:262` 注释“明文仅此响应可见”与实际实现不符。口令同时存在于 `outbox_events.payload` 直到 Agent 领取/发布。数据库备份、只读副本、SQL 注入、运维查询都能拿到 24h 内的明文 root 口令；虽然重放只对同 principal 生效，但“仅一次展示”的承诺不成立。
- 攻击场景/PoC：管理员调 `POST /api/v1/vms/{id}/reset-password` 后，任何能 SQL 读取 `kvmcloud_core.idempotency_keys`（或 `outbox_events`）的角色/备份可 `SELECT response_body->>'password'` 得到该 VM root 口令；若 DB 角色是迁移属主，租户表 RLS 仍限制租户，但平台侧任何 DBA/备份泄露即全量。
- 修复建议：对含机密的响应不要走通用幂等缓存（只缓存 `task_id/vm_id/state`，或用一次性 nonce 单独交付口令）；`outbox_events` 发布后清除/脱敏 payload 中的口令；数据库列级加密或改为短 TTL 加密暂存；更新注释与接口文档。
- 置信度：高（写库路径确定）

### [Medium] 钱包充值接口无任何支付校验，`billing:write` 可凭空增加余额并购买流量包（财务完整性）

- 位置：`internal/coreapi/billing.go:476-575`（`TopupWallet`：`amount_minor` 用户任意指定、无外部支付凭据校验、`external_ref` 只校验长度未落库）、`500-510`；`internal/coreapi/create_extra.go:189-215`（购买流量包直接从钱包扣款）；`internal/coreapi/auth.go:94-112`（owner/billing 角色与可签发 `billing:write` 的 API Key 均具备该 scope）
- 根因：面向“财务/业务系统对接”的充值接口把 `billing:write` 当作充分授权，但接口本身不验证支付网关回调/签名/订单状态，也没有平台侧审批；`billing` 角色（被设计为财务/只读账单岗位）和租户 owner 都能调用。任何持有 `billing:write` 的真实租户成员可给自己租户余额加任意金额（上限 100,000,000.00），随后用该余额购买流量包（钱包扣款在同一事务里只校验余额）。
- 攻击场景/PoC：租户内 `billing` 用户（或被授予 `billing:write` 的对接密钥）：
  `POST /api/v1/billing/wallets/CNY/topups`，Header `Idempotency-Key: ...`，body `{"amount_minor":100000000000,"external_ref":"fake","note":"x"}` → 返回 `balance_after` 大幅增加；随后 `POST /api/v1/tenants/{自己}/traffic-packages {"product_id":...,"quantity":1000}` 用凭空余额买包。
- 修复建议：充值只允许平台级/受信角色，且必须校验外部支付凭证（签名回调、订单号幂等、金额与币种匹配），并落库 `external_ref` 以便对账；租户侧只能“发起支付”而非直接入账；对充值做双人复核与审计（当前审计写入本身也可能失败，见第 8 条）。
- 置信度：高（代码行为确定；影响取决于多角色/对外 API Key 的实际部署，当前单平台租户下 owner 即管理员，危害等同自记账）

### [Medium] 运行角色/连接接线错误：用迁移属主跑 HTTP，`AdminDB` 复用同一连接，最小权限角色形同虚设；默认安装下 API Key 鉴权与安装令牌签发必然失败

- 位置：`cmd/control/coreapi.go:45-49,118`（只建一个 `coreDB`，同时作为 `DB` 与 `AdminDB`）；`install.sh:261-278`（`DATABASE_URL` 使用迁移属主 `kvmcloud`）；`internal/coredb/002_roles.sql:4-6`（设计的最小权限角色 `kvmcloud_core_api` / `kvmcloud_core_enrollment` / `kvmcloud_core_command_worker`，均 NOBYPASSRLS）；`internal/coredb/007_api_keys.sql:27-30`（`api_key_auth_lookup` 只 `TO kvmcloud_core_api`）；`internal/coreapi/apikeys.go:86-135`；`internal/coreapi/enrollment.go:109-115`（`tenant=nil` 的 audit）；`internal/coredb/coredb.go:199-224`（只给 `auth_membership_lookup` 补了实际角色，漏了 API Key 策略）
- 根因：
  1) 运行时 HTTP 连接用的是迁移属主 `kvmcloud`（表 owner、数据库 owner、CREATEROLE），不是 002 的 `kvmcloud_core_api`。表 owner 在 FORCE RLS 下受策略约束，但仍持有 DDL/ALTER 权限，可随时 `ALTER TABLE ... NO FORCE ROW LEVEL SECURITY`（`coredb.go:423-424` 自身就这么做）——RLS 只是“显式过滤”的兜底，不是真正边界；一旦有 SQL 注入/依赖注入，攻击者可一次性关闭 RLS 读取全部租户数据。
  2) `AdminDB` 没有使用 `kvmcloud_core_enrollment`：`GenerateInstallToken` 的 `audit(ctx, tx, p, nil, ...)` 以 NULL tenant 写 `audit_logs`，只匹配 `TO kvmcloud_core_enrollment` 的 `enrollment_audit_insert` 策略（`002_roles.sql:28-31`），迁移属主无此策略 → RLS 拒绝 → 整个签发返回 503（且 `node_join_issuances` 插入回滚）。若把 DSN 改成 `kvmcloud_core_api`，它又没有 `node_join_issuances` 的 INSERT 授权。
  3) 默认安装下 `api_key_auth_lookup` 只对 `kvmcloud_core_api` 生效，而运行角色是 `kvmcloud`：`ResolveAPIKey` 没有绑定 `app.tenant_id`，`tenant_isolation` 政策把行过滤掉 → **所有 `kc_` 密钥恒 401**（功能不可用；`last_used_at` 回写同样被拒，静默失败）。`ensureMembershipLookupPolicy` 只为登录成员关系查询补了 `TO` 角色，说明作者意识到角色不匹配，但遗漏了 API Key/worker 策略。
  4) Agent 命令通道因此也默认拿不到 `command_worker_delivery` 策略（见第 1 条）。
- 攻击场景/PoC（影响/验证）：默认安装 `curl -H "Authorization: Bearer kc_..."` 任何合法密钥都 401；`POST /nodes/install-token` 返回 503 `transaction_retry`；`GET /api/v1/audit-logs` 无 `logins`；配置 `KVMCLOUD_CORE_WORKER_DSN` 后第 1 条变成完全可利用。安全影响：文档承诺的“HTTP 角色无 schema/DDL/BYPASSRLS”未落地，RLS 边界可被应用自身关闭；审计/密钥/接入功能大面积静默失效，掩盖真实故障。
- 修复建议：启动时按用途建立三个独立连接（`kvmcloud_core_api` / `kvmcloud_core_enrollment` / `kvmcloud_core_command_worker`），启动自检 `SELECT current_user` 与关键策略 `polroles` 是否匹配并在不匹配时 fail-fast；HTTP 角色严格 NOBYPASSRLS 且无 DDL；`api_key_auth_lookup`、worker 策略的 `TO` 角色改为与连接角色一致或补充运行时角色（与 `ensureMembershipLookupPolicy` 同法）；为每次迁移自动校正所有策略角色。
- 置信度：高（角色、DSN、策略 `TO` 子句与代码路径均可逐条核对；实际是否启用取决于部署是否自定义 `KVMCLOUD_CORE_DSN`/`KVMCLOUD_CORE_WORKER_DSN`）

### [Low] Redis 会话快照未签名且默认无认证：能访问 Redis 者可伪造任意主体会话（包括 `platform:read`）

- 位置：`internal/coreapi/auth.go:71-74,303-344`（session 值是可读 JSON claims，服务端 `json.Unmarshal` 后直接信任 `principal_id/tenant_id/scopes/epoch`）；`cmd/control/coreapi.go:70-83`（`REDIS_URL` 默认 `redis://127.0.0.1:6379`）；`install.sh:211-219,431`（安装器直接启动发行版 Redis，未设置 `requirepass`/ACL）；`internal/coreapi/rediscache.go`
- 根因：会话完整性依赖 Redis 的访问控制，而 Redis 默认无口令（仅 bind 127.0.0.1 + protected-mode）。任何本机低权进程/被攻陷的其他服务/SSRF 到 6379 者可以：
`GET kvmcloud:epoch:v1:<principal_id>` 拿到当前 epoch，然后
`SET kvmcloud:session:v1:<sha256(chosen_token)> '{"principal_id":"<受害者>","tenant_id":"<平台>","username":"admin","role":"owner","scopes":["platform:read","settings:write",...],"epoch":<当前值>,"scopes_version":2}'`，
之后用 `chosen_token` 访问 API 即成为任意主体。会话 JSON 没有 HMAC/加密，`epoch` 本身也在同一 Redis 里可读。
- 攻击场景/PoC：假设攻击者拿到本机 shell（Web 进程/低权用户）→ `redis-cli` 直接读写上述键 → 以平台管理员身份调用 `GET /billing/ledger`、`PUT /settings/tls`。若 Redis 被错误暴露到网络（无 AUTH），可直接远程利用。
- 修复建议：会话 claims 加 HMAC（服务端密钥）或改用不可预测、服务端可撤销的不透明引用；Redis 启用 `requirepass`/ACL + unix socket + `protected-mode`，禁止跨用户读取键空间；epoch 与会话分离密钥或放入 DB。
- 置信度：高（代码事实；利用需要 Redis 访问权限或本机立足点，故定 Low）

### [Low] 敏感口令经进程参数/命令行传递：`passwd` 子命令与节点安装命令

- 位置：`cmd/control/main.go:103-133,143-151`（`kvmcloud-control passwd <username> <new-password>` 直接 `os.Args[2]/[3]`）；`internal/coreapi/enrollment.go:133-141`（`install_command` 里 `--token '<token>'` 明文返回并期望用户粘贴到 shell）
- 根因：新密码/一次性 join token 以 argv 形式出现，会进入 shell history、`ps`/`/proc/<pid>/cmdline`、终端日志、运维工单；`GenerateInstallToken` 的响应虽然是 `Cache-Control: no-store`，但命令本身被用户复制执行，仍会在目标节点 shell 历史留下 token（TTL 10 分钟，风险相对低）。
- 攻击场景/PoC：主机上其他用户 `ps aux | grep 'control passwd'` 可在窗口期读到新密码；或从 `.bash_history`/CI 日志恢复 join token，在 10 分钟有效期内抢先消费（`ConsumeJoinToken` 当前尚未接线，消费方为 gRPC 注册路径）。
- 修复建议：`passwd` 从 stdin/终端无回显或 `--password-file` 读取；安装命令改用 `--token-file <(…)`/stdin 或一次性下载凭证；文档提示清 shell 历史；对命令类接口禁止把长期凭据放 argv。
- 置信度：高（代码事实；影响窗口有限，定 Low）

---

## 附一：已核对且未发现问题的点（避免误报/重复劳动）

- 会话 token：32 字节 `crypto/rand` → 64 hex，Redis 键为 `sha256(token)`，不存明文；TTL 24h + 滑动续期；`Logout` 幂等；`X-Session-Expires` 仅含过期时间（`auth.go:271-294`）。
- 密码：bcrypt cost 12，哈希不回显、不写审计/日志；`Login` 响应仅有 token/expires/principal 基本信息（`auth.go:114-118,184-185`）。
- API Key：`kc_` + 43 字符 base64url（32B 随机），库中仅 SHA-256 摘要且 UNIQUE；明文只在创建响应出现一次、不进幂等缓存/审计/日志；每次请求查库使吊销即时生效；`IsAPIKey` 的长度/前缀不会与 64-hex 会话令牌或 48 字符静态令牌混淆（`apikeys.go:61-82,189-243`）。
- SQL 注入：`internal/coreapi` 中未发现拼接用户输入的 SQL；动态标识符仅来自 `identOK` 白名单 + `pgQuoteIdent`（`coredb.go:226-230`），报表 `group_by` 是白名单 switch（`usage.go:239-250`）。
- 租户 IDOR：`/vms/:id`、`/volumes/:id/snapshots`、`/snapshots/:id`、`/public-ips/:id`、`/api-keys/:id`、`/tasks/:id`、`/tenants/:id/*` 等路径均显式带 `tenant_id` 或先做归属查询（RLS 事务内）；列表接口均带 `tenant_id` 条件。少数写路径（`bandwidth.go:120`、`vm_actions.go:118/243/392`、`lifecycle.go:179/355/449/563`）仅靠 RLS 的 `app.tenant_id` 兜底，未发现可直接跨租户利用的入口，但这条前提取决于第 11 条的角色配置。
- `principal(c, scope, tenant)` 覆盖：所有租户面 handler 均调用（`Logout` 依赖 identity 中间件，无需 principal）；缺失的三个 handler 正是第 1 条的 Agent 通道。
- 防越权 scope 模型本身：viewer 无任何 `*:write`；billing 只有 `billing:*`+`dashboard:read`，不能读 VM/卷/节点；operator 无 `settings*/api-keys/nodes:enroll`；`bandwidth:priority:high` 仅 owner/静态主体并单独校验（`auth.go:94-112`、`vm.go:167-171`、`bandwidth.go:52-56`）。
- 错误脱敏：`databaseError` 不回传驱动文本；`failWithDetails` 仅用于 422 字段级校验；`strictJSON` 拒绝未知字段/尾随 JSON/超 64KB body；TLS 上传错误文本不含密钥材料（`api.go:252-297`、`settings.go:95-107`、`tlsmgr.go:157-166`）。
- `beginTenant` 事务同时设置 `lock_timeout=2s`、`statement_timeout=5s`，所有 SQL 均参数绑定；`audit_logs`/`billing_ledger`/`traffic_debits` 有 append-only 触发器（`001_schema.sql:515-525`）。
- RLS 覆盖：租户表清单与 001 的 FORCE 循环基本一致（`api_keys/tenant_memberships/...` 均在列），`images/image_sources/...` 有独立策略；`principals/clusters/nodes/node_join_issuances/console_settings/traffic_products` 为平台级表，未纳入租户 RLS 属预期（但读取这些表的 handler 仍需 scope，见上文）。
- TLS 私钥：不入库，落盘数据目录 `0600`（`tlsmgr.go:200-227`），`GET /settings/tls` 只返回元数据。

## 附二：跨报告协同（不重复计入本报告条数）

- `internal/api` legacy `/api/v1` 管理面（`/nodes`、`/pools`、`/policies`、`/legacy/vms`、`/agent/tasks/*`）完全无鉴权：已由同批 `infra.md` 以 [Critical] 覆盖，本报告不重复展开；仅提醒它与核心面共享同一监听端口，且 `install.sh:603-604,613` 仍提示用户无鉴权 `curl /api/v1/nodes`。
- 默认无 TLS、HTTP 明文传输口令/会话令牌：已由 `infra.md` [High] 覆盖。
- 默认安装 Redis 无口令、DB 角色权限过大：`infra.md` 有 [Low] 条目；本报告第 11、12 条从“策略/角色接线导致鉴权功能失效”和“会话可伪造”的角度补充，未改变其根因定性。
- 设计文档自述边界：`docs/api/core-design.md:11` 声明旧 `internal/api` 的公网免鉴权行为“不属于此安全基线，正式切换前必须关停旧入口”——当前单二进制仍同时挂载新旧两套入口，建议上线前以配置保证 legacy 路由不可达。
