# kvmcloud 基础设施 / 安装器 / TLS / 前端 安全审计报告

- 审计对象：`F:\my\idc.mian\kvm`（只读审计，未修改任何源码或 git 状态）
- 审计范围：`install.sh`、`install-overseas.sh`、`frontend-install.sh`、`kc-*.sh`、`uninstall.sh`、`deploy/**`、`config/*.env.example`、`internal/tlsmgr`、`internal/api/api.go`、`internal/coreapi`（TLS/登录/agent 通道）、`web/src/**`、`web/package.json`、`web/dist`、根目录 `agent.exe` / `web-dist.tar.gz`
- 方法：逐行精读 + 交叉验证 Go/前端实现；对每条给触发条件与影响。未采信注释中的“安全约束”声明。
- 结论：**4 Critical / 3 High / 2 Medium / 5 Low，共 14 条**。

## 汇总

| # | 级别 | 标题 | 主要位置 |
|---|------|------|----------|
| 1 | Critical | 清单不可用/异常时跳过 sha256 校验，root 安装未校验二进制 | install.sh:306-350 |
| 2 | Critical | `/tmp` 固定名“离线包”不校验即 root 解包（本地提权） | install.sh:352-374 |
| 3 | Critical | 分发站清单自证循环 + 每小时从可变 main 覆盖安装器 | deploy/cdn-setup.sh, deploy/cdn-sync.sh |
| 4 | Critical | 控制面绑 0.0.0.0 且 legacy `/api/v1` 无鉴权（跨模块） | install.sh:412, internal/api/api.go:74-131 |
| 5 | High | 默认无 TLS，HTTP/HTTPS 并存不跳转无 HSTS，证书坏则静默降级 | install.sh:404-434, cmd/control/main.go:245-280 |
| 6 | High | gRPC 明文 + 永久共享 join token（argv/环境/网络可窃） | install.sh:407-409,522-526; grpcserver/server.go:69-83 |
| 7 | High | 凭据文件先写后 chmod（0644 窗口），`/etc/cloud` 0755 | install.sh:404-435,440-462,525-526 |
| 8 | Medium | 以 root 执行未校验的第三方脚本（acme.sh 引导） | frontend-install.sh:207-208 |
| 9 | Medium | 登录限速按用户名，匿名可锁死 admin 15 分钟（DoS） | internal/coreapi/auth.go:144-151 |
| 10 | Low | “隐身入口”可被 `/index.html` 绕过（仅混淆） | internal/api/api.go:190-259 |
| 11 | Low | `/healthz` 未鉴权泄露版本/内部错误 | internal/api/api.go:78-95 |
| 12 | Low | 会话令牌存 localStorage，全局无 CSP/安全头 | web/src/api.js:5-8, internal/api/api.go:271-289 |
| 13 | Low | 应用 DB 角色 CREATEDB/CREATEROLE + Redis 无口令 | install.sh:262-265,431 |
| 14 | Low | 静默替换发行版软件源为第三方镜像，无可靠回滚 | install.sh:145-190 |

---

### [Critical] 校验清单不可用/内容异常时直接跳过 sha256，root 安装未校验二进制

- 位置：`install.sh:306-350`（关键分支 `333`、`336-339`）；下载函数 `install.sh:111-117`
- 根因：
  `verify_checksum()` 把“清单取不到”（`$got || { warn "checksums.txt 不可用，跳过校验"; return 0; }`，第 333 行）和“清单内容不像清单”（第 336-339 行）都当成可继续。调用方 `fetch_binary()` 在 `verify_checksum` 返回 0 后照样执行 `tar -xzf "$tmp" -C /usr/local/bin/` 并 `chmod 0755`，随后 systemd 以 **root** 启动该二进制。另外 wget 回退分支（第 115 行）没有 `--https-only` / 限制重定向，允许被 30x 降级到明文 HTTP。
- 攻击场景/PoC：
  - 前置条件：能影响下载链路之一。`cdn.kvm.mianyun.cloud` 由项目方自建（见 #3）；Gitee 附件传播延迟/错误页被脚本注释自己承认“常见”；目标机只有 wget 且被 DNS/ARP 劫持。
  - 操作：让 `checksums.txt` 返回 200 的 HTML 错误页/空文件（`grep -qE '^[0-9a-f]{64}[[:space:]]'` 不匹配）→ 第 336-339 行打印“内容异常，跳过校验”；或直接令清单请求失败 → 第 333 行跳过。随后返回攻击者的 tarball，解包为 `kvmcloud-control`/`kvmcloud-agent`，安装器继续 `systemctl enable --now`。
  - 影响：安装即 root 代码执行；安全性完全依赖“清单恰好可用且恰好正确”，而这恰恰是供应链攻击时可以控制的部分。校验失败（哈希不匹配）虽会 `die`，但“拿不到清单”比“改清单”容易得多。
- 修复建议：改为 fail-closed（清单缺失/格式异常=拒绝安装并给离线安装指引）；清单用 minisign/GPG 离线签名，安装器内置公钥；`curl` 加 `--proto-redir '=https'`，`wget` 加 `--https-only`；先把归档校验通过再解包/chmod，不要复用“已存在即信任”的路径。
- 置信度：高（代码路径确定；利用需影响分发链路，与 #3 构成完整链条）

---

### [Critical] `/tmp` 固定文件名“离线包”不校验即被 root 解包（本地提权 / /tmp 竞态）

- 位置：`install.sh:352-374`（`355` 拼 `/tmp` 路径、`357-361` 预置包分支、`359` tar 解包）；同类问题：`kc-agent-setup.sh:11-12`（无校验 tar）
- 根因：
  `tmp="/tmp/kvmcloud-${name}-${VERSION}.tar.gz"`；只要文件存在且非空就打印“使用已存在的本地包”并直接 `tar -xzf "$tmp" -C /usr/local/bin/`，**完全不经过 `verify_checksum`**。`/tmp` 是 1777，任何本地用户可预创建同名文件；解包对归档成员路径/符号链接零校验（对比 `internal/updater/updater.go:652-708` 有 zip-slip 防护，这里没有）。另外 `/tmp/kvmcloud-checksums-${VERSION}.txt`（第 311 行）也是可预测路径，`curl -o` 会跟随符号链接，可被用来让 root 截断/覆写任意文件。
- 攻击场景/PoC：
  - 前置条件：在目标主机（KVM 宿主常见多用户/运维账号）拥有任意本地非 root 账号。
  - 操作：`tar -czf /tmp/kvmcloud-control-v0.9.5.tar.gz ./kvmcloud-control`（内含反弹 shell 或后门）→ 等待管理员按文档重装/升级（脚本甚至会把“使用已存在的本地包”当作正常行为打印）→ root systemd 服务执行攻击者二进制。也可对 `/tmp/kvmcloud-agent-<ver>.tar.gz` 下手。
  - 影响：本地低权用户 → root 提权并持久化；重装/升级路径反复触发。
- 修复建议：删除 `/tmp` 预置包分支（确有离线需求则改为显式 `--local-pkg PATH --sha256 HASH`）；统一下载到 `mktemp -d` 的 0700 私有目录并先校验后解包；tar 加 `--no-same-owner` 并校验成员路径；脚本开头 `umask 077`。
- 置信度：高

---

### [Critical] 分发站把不可信输入现算成“官方 sha256”：清单自证循环 + 每小时可变 main 覆盖安装器

- 位置：`deploy/cdn-setup.sh:49-71,101-103`；`deploy/cdn-sync.sh:31-45,69-76,162-175`；`install-overseas.sh:42-54`；`install.sh:291-317`
- 根因：
  1) 分发站从 `https://gitee.com/<owner>/<repo>/raw/main`（**可变分支**）直接 `curl` `install.sh` / `install-overseas.sh` / `deploy/cdn-sync.sh`，没有任何校验（cdn-setup.sh:51-52,102-103；cdn-sync.sh:32-45 仅检查首行 `#!`）。
  2) 发行包支持“离线优先”从 `/tmp/kc-pkg-*.tar.gz` 取用（cdn-setup.sh:56-60），随后 `find . -type f | xargs sha256sum` 在本地现算清单（cdn-setup.sh:69-71、cdn-sync.sh:162-175）。
  3) `install-overseas.sh:42-54` 的“fail-closed 校验”因此只验证“文件与本站清单一致”；而清单与安装器由同一台站、同一分支生成，**没有任何独立信任锚**。cdn-sync.timer 每小时运行一次（cdn-setup.sh:112-125），main 分支一改，全网 install.sh 最多 1 小时后自动替换。
- 攻击场景/PoC：
  - 前置条件：获得 Gitee 仓库 main 写权限/维护者令牌、控制 CDN 主机、或仅在 CDN 主机上有任意本地用户。
  - 操作 A（仓库/CDN 被控）：推入带后门的 `install.sh` → 下一小时 cdn-sync 拉取并覆盖，同时重算 checksums → 新用户 `curl -fsSL https://cdn.kvm.mianyun.cloud/install-overseas.sh -o /tmp/kc-os.sh && sudo bash /tmp/kc-os.sh` 时摘要校验“通过” → root 代码执行。
  - 操作 B（CDN 主机本地用户）：`cp evil.tar.gz /tmp/kc-pkg-kvmcloud-control_linux_amd64.tar.gz` → 下次同步被 `mv` 进 `dist/<ver>/` 并写入官方 `checksums.txt` → 所有新装主控运行恶意二进制，校验永远通过。
  - 影响：全量用户 root 级供应链接管，且现有校验机制无法发现（这正是“sha256 由谁生成”的答案：由被信任的分发端在拉取后现算）。
- 修复建议：发布物必须用离线私钥签名（minisign/GPG），安装器/更新器内置公钥验证签名而非同源清单；CDN 只做镜像、只同步**已签名**的 tag 产物，禁止 `main` 分支直接进分发；禁止从 `/tmp` 采集发布物；同步脚本自身也要钉版本+校验。
- 置信度：高（机制确定；利用属供应链威胁模型，需写权限/主机控制）

---

### [Critical] 控制面监听 0.0.0.0 且 legacy `/api/v1` 完全无鉴权（跨模块）

- 位置：`install.sh:412`（`CONTROL_HTTP_ADDR=:随机端口`）；`cmd/control/main.go:165,277`；`internal/api/api.go:74-77,97-131`（路由组只挂 Recovery/日志，无 identity 中间件）；同类：`internal/api/api.go:111-113`（`/agent/tasks/*`）、`internal/coreapi/api.go:118-134` + `internal/coreapi/agent_commands.go:873-919`（仅以 query 里的 hostname 认节点）、`internal/api/agent.go:35-63`
- 根因：
  安装器把控制面 HTTP 绑到所有网卡（Go 的 `:PORT` = 0.0.0.0），README 与安装摘要都鼓励用 `http://<公网IP>:<随机端口>/<随机前缀>/` 远程访问，且全程不配置任何防火墙（`install.sh` 中无 ufw/firewalld/nft 规则）。与此同时 legacy `/api/v1` 路由组没有任何鉴权中间件：节点清单/建节点/改超开比/池/策略/告警全部匿名可读写；coreapi 的 agent 命令通道只凭 `hostname` 参数识别节点。所谓“随机端口 + 隐藏前缀”只是混淆（扫描 20000-29000 共 9001 个端口即可）。
- 攻击场景/PoC：
  - 前置条件：能访问该端口（公网或同网段；端口随机但可扫）。
  - 操作：
    `curl -s http://IP:PORT/api/v1/nodes` → 读节点与水位；
    `curl -s -X POST http://IP:PORT/api/v1/nodes -H 'Content-Type: application/json' -d '{"hostname":"x","physical_vcpus":64,"physical_mem_mb":65536,"physical_disk_gb":1000,"physical_nic_bandwidth_kbps":1000000}'` → 建假节点；
    `curl -s -X PUT http://IP:PORT/api/v1/nodes/<id>/ratios -d '{"cpu_overcommit_ratio":100,...}'` → 改超开比；
    `curl -s http://IP:PORT/api/v1/vms` → 读虚机；
    `curl -s "http://IP:PORT/api/v1/agent/commands/pending?hostname=<节点名>"` → 领取该节点待执行命令（含镜像/建机载荷），再 `POST /api/v1/agent/commands/report` 伪造结果。
    另：gRPC `:9443` 的 `Heartbeat` 没有 token 校验（`internal/grpcserver/server.go:158-195`），知道 node UUID 即可伪造心跳/容量。
  - 影响：未授权读取基础设施信息、篡改调度与超开参数、干扰建机流程；与 #6 的明文令牌组合可进一步伪造节点身份。
  - 说明：该条与 API 鉴权审计模块重叠，此处按“安装器造成的公网暴露面”记录，建议合并定级。
- 修复建议：给 `/api/v1` 全部管理路由（含 legacy 与 agent 通道）统一加鉴权中间件；节点通道改用 mTLS/每节点凭据而非 hostname；安装器默认绑 `127.0.0.1` 或 `--bind` 显式开放，并自动下发 nftables 仅放行管理网段；文档不要再把“随机端口/隐藏路径”当访问控制。
- 置信度：高（路由无中间件、绑定 0.0.0.0 均已核对）

---

### [High] 默认无 TLS：口令/会话令牌/TLS 私钥明文过网；HTTPS 与 HTTP 并存且不跳转、无 HSTS；证书配置坏静默降级

- 位置：`install.sh:404-434`（默认只写 `CONTROL_HTTP_ADDR`，TLS 相关行全部注释）；`cmd/control/main.go:245-280`（HTTP 无条件启动）；`internal/api/api.go:298-333`（HTTPS 只是“额外监听”）；`internal/api/api.go:271-289`（无 HSTS/CSP/XFO/nosniff）；`internal/tlsmgr/tlsmgr.go:95-121` + `cmd/control/main.go:245-248`（env 证书解析失败→仅告警→不注入 tlsMgr→HTTPS 完全不存在）；`web/src/views/Settings.vue:77-80`（页面自己警告私钥会明文过网）；`web/src/api.js:47-55`（Bearer）
- 根因：安全传输被设计成“可选增强”：HTTP 监听永远存在，HTTPS 是另一个监听，二者不互相跳转，无 HSTS；证书配置错误时 fail-open 到纯 HTTP，只有一条日志。把“随机高位端口”当作安全措施。
- 攻击场景/PoC：
  - 前置条件：管理员从受控网络之外通过 `http://IP:PORT/kc-xxxx/` 访问（安装摘要正是这么给出的），或攻击者在同网段/同 Wi-Fi。
  - 操作：ARP/DNS/热点劫持后抓 `POST /api/v1/auth/login` 得到 admin 口令；或抓任一请求的 `Authorization: Bearer <token>`（24h 滑动会话）直接接管；在「系统设置 → 上传证书」时抓 `PUT /api/v1/settings/tls`，`key_pem` 私钥明文可见。已启用 HTTPS 的用户仍可被 SSL-strip（无 301/无 HSTS）。
  - 影响：平台管理员/租户接管；面板 TLS 私钥泄露（可被用于中间人）。
- 修复建议：默认只监听 127.0.0.1；无证书时生成自签并强制 HTTPS，HTTP 一律 301 + `Strict-Transport-Security`；证书加载失败应拒绝启动或返回 503 而非静默降级；前端在 `location.protocol !== 'https:'` 时禁止上传私钥（提示 SSH 隧道）；补齐 CSP/XFO/nosniff/Referrer-Policy。
- 置信度：高

---

### [High] 节点注册通道 gRPC 明文 + 永久共享 join token（argv / 环境 / 网络均可窃取）

- 位置：`install.sh:407-409`（`CONTROL_JOIN_TOKEN_TTL_HOURS=` 留空、`SINGLE_USE=false`）、`install.sh:522-527`（生成并写 `/etc/cloud/join-token`）、`install.sh:585-586`（摘要建议 `--token $(cat /etc/cloud/join-token)` 放命令行）；`internal/grpcserver/server.go:69-83`（`grpc.NewServer()` 无 TLS 凭据）；`internal/auth/join_token.go:30-43`（无 TTL 即永不过期）、`57-74`
- 根因：agent↔control 的 gRPC 没有 TLS，注册令牌是全网共享、默认永不过期、可无限重复使用的长期口令；安装摘要/文档让用户把令牌放在 `bash ... --token xxx` 的 argv 里（进入 shell history 与 `/proc/<pid>/cmdline`，同机任意用户可读）。
- 攻击场景/PoC：
  - 前置条件：能访问 9443（安装器同样绑所有网卡，README 支持跨公网接节点）或能在安装机读到 argv/history。
  - 操作：抓一次 `Register` 明文包即得 JOIN_TOKEN（或读 `/proc/*/cmdline`）；随后用自己的主机以该 token 调 `Register` 注册假节点，上报虚高容量参与调度、制造脏数据；若节点命令通道按 hostname 认身份（#4），还可冒领该节点建机命令。
  - 影响：节点身份伪造、调度污染、容量欺骗、拒绝服务；令牌泄露后无法通过重装以外的方式吊销。
- 修复建议：gRPC 强制 TLS（自签 + pin 或控制面 CA）；令牌默认 TTL + single-use；启用代码里已设计的一次性引导 + 每节点证书（`node_join_issuances`/SPKI）；禁止 argv 传令牌（`--token-file`/stdin）；摘要只打印文件路径。
- 置信度：高

---

### [High] 凭据文件“先写后 chmod”：存在 0644 可读窗口，`/etc/cloud` 目录 0755

- 位置：`install.sh:390`（`mkdir -p /etc/cloud`）、`install.sh:404-435`（`cat > /etc/cloud/control.env` … 到 435 才 `chmod 0600`）、`install.sh:440-462`（agent.env 同）、`install.sh:525-526`（join-token 同）
- 根因：脚本没有 `umask 077`，也没有用 `install -m 0600`/`mkstemp`。`cat > file` 以默认 umask(022) 创建 **0644** 文件，把 `DATABASE_URL` 口令、`ADMIN_PASSWORD`、`KVMCLOUD_CONSOLE_TOKEN`、`JOIN_TOKEN` 全部写完才 chmod；若安装中断（Ctrl-C、磁盘满、后续 `systemctl` 失败走 `die`），文件会永久保持 0644。
- 攻击场景/PoC：
  - 前置条件：同机有任意本地非 root 账号（KVM 宿主常见）。
  - 操作：`inotifywait -m /etc/cloud`（或轮询）→ 安装/重装瞬间 `cat control.env` 拿到 admin 口令与 break-glass 静态令牌 → 登录控制台接管平台（可操作所有租户 VM）；或拿到 `JOIN_TOKEN` 注册恶意节点。若安装异常退出，窗口变为永久。
  - 影响：本地低权用户 → 平台管理员/节点身份。
- 修复建议：脚本开头 `umask 077`；先用 `install -m 0600 /dev/null <path>` 建空文件再写入，或写临时文件后 `mv`；`/etc/cloud` 改 0700；写入后自检权限，失败即 `die`。
- 置信度：高（机制确定；可利用性取决于同机用户与是否命中窗口）

---

### [Medium] 以 root 执行未校验的第三方脚本（acme.sh 引导，固定 `/tmp` 路径）

- 位置：`frontend-install.sh:199-221`（`207-208` 下载 `https://get.acme.sh` 到 `/tmp/getacme.sh` 后 `sh /tmp/getacme.sh`）
- 根因：证书签发路径用 `curl -fsSL --proto '=https' https://get.acme.sh -o /tmp/getacme.sh && sh /tmp/getacme.sh`，无摘要/签名校验；/tmp 路径固定可被其他用户预置或替换（TOCTOU/符号链接），也未限制下载体积与内容。
- 攻击场景/PoC：
  - 前置条件：`get.acme.sh` 由第三方控制（单点信任）；或本机有低权用户，在 curl 写完与 sh 执行之间替换文件。
  - 操作：投递后门脚本 → root 执行 → 全机失陷（该步骤本身就以 root 安装 nginx/证书，常见于公网主机）。
  - 影响：root 代码执行。
- 修复建议：用发行版包管理器安装 `acme.sh`（或固定版本 + 官方 sha256/签名）；下载到 `mktemp -d`（0700）并校验后再执行；校验失败即终止。
- 置信度：高（代码确定；利用取决于第三方或本地竞态）

---

### [Medium] 登录限速只按用户名计数：匿名请求即可把 admin 锁死 15 分钟（DoS）

- 位置：`internal/coreapi/auth.go:40-45`（`loginFailMax=5`、`loginLockWindow=15m`）、`144-151`（先 INCR 再校验）、`171-177`（成功才清零）
- 根因：失败计数键是 `sha256(lower(username))`，与 IP 无关，且在任何密码校验之前自增；超过 5 次直接 `429 login_locked`。攻击者无需任何凭据即可把 `admin` 持续保持在锁定态。
- 攻击场景/PoC：
  - 前置条件：能访问 `/api/v1/auth/login`（见 #4/#5 的暴露面）。
  - 操作：
    `for i in $(seq 6); do curl -s -X POST http://IP:PORT/api/v1/auth/login -H 'Content-Type: application/json' -d '{"username":"admin","password":"x"}'; done`；每 15 分钟重复（或对多个已知用户名轮询）。
  - 影响：控制台管理面拒绝服务；故障应急处置被阻断（匿名 legacy API 不受影响）。
- 修复建议：按 IP + 用户名双维度限速并配合指数退避/验证码；锁定期不应阻断已有会话与本机 `passwd` 通道；对同一 IP 的高频 401 做整体限速。
- 置信度：高

---

### [Low] “隐身入口”只是混淆：`GET /index.html` 直接返回控制台

- 位置：`internal/api/api.go:190-229`（`203` 先 `resolveStatic`、`208` 之后才校验前缀）、`234-259`；`web/dist/index.html:7-8`（相对 `./assets/...`）
- 根因：NoRoute 先尝试静态文件命中，`/index.html` 会命中嵌入 FS 并 200；只有“未命中静态文件且不以 `<prefix>` 开头”才 404。index.html 的 assets 是相对路径，在 `/index.html` 下解析为 `/assets/...` 同样命中，前端可完整加载。与文档“`/` 与任意路径 404、防扫描”不符。
- 攻击场景/PoC：`curl -s http://IP:PORT/index.html | head` 返回控制台 HTML，再拉 `/assets/index-*.js`；攻击者无需知道 `/kc-<8hex>` 即可定位面板，配合 #4 的匿名 API 与 #9 的锁定 DoS 使用。影响：隐蔽性失效（信息泄露级），并让“随机前缀=安全措施”的部署假设落空。
- 修复建议：前缀模式下静态资源也只允许来自 `<prefix>/assets/`（或对 index.html 使用随机名），文档明确“前缀不是访问控制”；真正限制访问用鉴权/网络 ACL。
- 置信度：高

---

### [Low] `/healthz` 未鉴权泄露版本与内部错误

- 位置：`internal/api/api.go:78-95`
- 根因：`/healthz` 无鉴权；DB Ping 失败时直接返回 `err.Error()`；coreapi 降级时返回 `core_api_error` 原文（DB/Redis/迁移错误），并暴露 `version` 与 `core_api` 状态。
- 攻击场景/PoC：`curl http://IP:PORT/healthz` → 版本号（便于匹配已知漏洞）、是否降级、连接失败时的驱动错误（可能含 DB 主机/用户名/迁移细节）。影响：信息泄露，辅助后续攻击（本次未能确证错误文本含口令，故定 Low）。
- 修复建议：外部只返回 `{status}` 与统一 200/503；错误细节只进日志；版本仅在鉴权后暴露。
- 置信度：高

---

### [Low] 会话令牌存 localStorage，且全局无 CSP/安全响应头（XSS/扩展/点击劫持放大）

- 位置：`web/src/api.js:5-8,47-55`；`web/src/App.vue:151,198`；`internal/api/api.go:271-289`（只设 MIME 与 Cache-Control）
- 根因：Bearer 会话令牌持久化在 `localStorage`（24h 滑动），任何同源脚本/恶意浏览器扩展可读；服务端未下发 CSP、`X-Frame-Options`/`frame-ancestors`、`X-Content-Type-Options`、`Referrer-Policy`（仅 `enrollment.go:50` 的安装令牌响应设了 Referrer-Policy），控制台可被第三方站点 iframe 嵌套。
- 攻击场景/PoC：
  - 本次审计未发现 `v-html`/`innerHTML`/`document.write`/`eval`/`:href`/`javascript:` 等注入点，服务端文本均走 `{{ }}` 转义，暂无可直接利用的 XSS。
  - 一旦未来引入 XSS/被扩展注入，攻击者一行 `localStorage.getItem('kc_console_token')` 即带走管理员会话；点击劫持则可诱导已登录管理员在透明 iframe 中点击“保存证书 / 删除 VM / 签发 API 密钥”。
  - 影响：会话劫持与高危操作诱导（当前无注入点，故 Low）。
- 修复建议：改用 `HttpOnly; Secure; SameSite=Strict` Cookie + CSRF token，或缩短令牌寿命并绑定会话指纹；下发 `Content-Security-Policy`（禁 inline/外部脚本）、`X-Frame-Options: DENY`、`nosniff`、`Referrer-Policy: no-referrer`。
- 置信度：高（机制）；XSS 触发点置信度低（未发现）

---

### [Low] 应用数据库角色权限过大 + Redis 无口令

- 位置：`install.sh:262-265`（`CREATE ROLE kvmcloud LOGIN PASSWORD ... CREATEDB CREATEROLE`）；`install.sh:431`（`REDIS_URL=redis://127.0.0.1:6379`，无密码）
- 根因：控制面应用账号被授予 `CREATEDB`/`CREATEROLE`（应用只需自身 schema 的 DML/DDL）；Redis 默认无 `requirepass`，存会话快照与登录失败计数。
- 攻击场景/PoC：一旦控制面存在 SQL 注入/任意 SQL（本次未发现），该账号可 `CREATE ROLE`/`CREATE DATABASE` 持久化并读取其它库，降低利用门槛；同机低权用户直连 Redis 可读会话 claims（用户名/角色/scopes）、删除会话强制掉线、篡改登录失败计数。影响：权限提升/持久化的前置条件（当前无直接注入点，故 Low）。
- 修复建议：应用角色只授予必要 schema 权限；迁移用独立 owner 连接（代码已有 `KVMCLOUD_CORE_WORKER_DSN` 模式）；Redis 设 `requirepass`/ACL，仅 UNIX socket 或 127.0.0.1 并收紧权限。
- 置信度：高

---

### [Low] 安装器静默把发行版软件源替换为第三方镜像，备份/回滚不可靠

- 位置：`install.sh:145-190`（`swap_mirrors`；marker `148-150`、`cp -n ... || true` 备份 `156/169/174/179`、`sed -i` 改写 `157-184`）
- 根因：默认 `SWAP_MIRRORS=true` 且 gitee 通道生效时，未经确认就把 `/etc/apt/sources.list*`、`/etc/yum.repos.d/*.repo` 指向 `mirrors.aliyun.com`；`cp -n` 失败被 `|| true` 吞掉（无备份也照样 sed）；marker 一旦写入不再重做，卸载脚本也不恢复；`sed` 只覆盖部分域名形态。
- 攻击场景/PoC：安装器默认执行即触发。影响有两层：1) 供应链信任从发行版官方转移到第三方镜像（虽 https，但仍是新的信任方）；2) 备份失败时源文件被不可逆改写且无回滚，排障困难。本身不直接带来代码执行，故 Low。
- 修复建议：默认不替换（改显式 `--swap-mirrors`）；备份失败即中止；记录可回滚清单并在 `uninstall` 恢复；仅允许 https 且保留发行版签名校验。
- 置信度：高

---

## 附：已核查但未单列（避免重复/低价值）

- **凭据生成与输出**：`install.sh:393,396,523` 均用 `/dev/urandom`（CSPRNG）取随机后过滤为字母数字，不可预测；`ADMIN_PASSWORD`/控制台令牌只写入 0600 env，摘要只提示路径、不打印口令；未进入 journal（控制面日志不打印凭据）。`config/*.env.example` 全部为空占位；源码、`web/dist`、`agent.exe` 中未发现硬编码私钥/口令/令牌（`BEGIN PRIVATE KEY`/`ADMIN_PASSWORD=`/`KVMCLOUD_CONSOLE_TOKEN=` 检索为空）。
- **TLS 证书上传端点**（`internal/coreapi/settings.go:66-118`、`internal/tlsmgr/tlsmgr.go:153-227`）：要求 `settings:write`；`tls.X509KeyPair` 校验配对与格式；PEM 大小上限 64KB/16KB；domain 非空时校验 SAN；落盘为固定文件名、目录 0700、文件 0600、临时文件+rename 原子替换；GET 只回元数据，不回显私钥；env 模式上传返回 409（互斥）。未发现私钥回显/路径穿越。不足：`domain` 可留空从而跳过 SAN 校验、不校验证书有效期/链/是否为受信 CA（可由管理员自行上传自签，影响有限，未单列）。
- **脚本注入**：`install.sh:262-265` 把 `--db-password` 直接拼进 `psql -qc "CREATE ROLE ... PASSWORD '${DB_PASSWORD}'"`，存在 SQL 注入，但调用者已是 root（或能控制 root 的安装参数），无提权收益；密码含单引号时 psql 报错可能把语句片段打到终端。`NODE_NAME`/`JOIN_TOKEN`/`DATABASE_URL` 在 env heredoc 中未加引号，可换行注入 env 行，同样要求控制安装参数。建议后续统一改为 psql 变量绑定 + env 值白名单校验。
- **前端 XSS/CSRF**：`web/src/**` 无 `v-html`/`innerHTML`/`document.write`/`eval`/`new Function`/`:href`/`javascript:`；所有服务端文本经 `{{ }}` 转义；鉴权用 `Authorization: Bearer` 自定义头而非 Cookie，无 CORS/`Access-Control-Allow-Origin`，CSRF 风险低。`web/package-lock.json` 实际锁定 `vite 5.4.21` / `vue 3.5.44` / `vue-router 4.6.4`（均已包含 2025 年 vite dev-server 系列 CVE 修复），`package.json` 的 `^5.4.10` 只是范围，未发现可用前端依赖漏洞。
- **静态资源实现**：`internal/api/api.go:234-259` 拒绝含 `..` 的路径且使用 `go:embed` FS（不允许穿越），`serveEmbedded` 显式 MIME + 分级缓存，未发现目录遍历/MIME 嗅探问题（缺安全头见 #12）。
- **systemd 单元**（`deploy/systemd/*` 与 `install.sh:466-503`）：均 `User=root`，无 `ProtectSystem/ProtectHome/NoNewPrivileges/PrivateTmp/RestrictSUIDSGID` 等沙箱；与 #5/#7 叠加会放大 RCE 后果，建议作为纵深加固项补齐。
- **根目录产物**：`agent.exe`（17MB，Windows 构建产物，`.gitignore` 的 `*.exe` 已忽略，未入库）与 `web-dist.tar.gz`（`web/dist` 打包，仅 index.html/assets，无 sourcemap、无 .env）未发现敏感内容。
