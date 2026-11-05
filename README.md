# kvmcloud

四维超开的轻量 KVM 云平台：**CPU / 内存 / 磁盘 / 网络带宽**统一超分调度，带宽支持 **保障（min）— 借用（borrow）— 抢占（preempt）** 语义与租户共享带宽池。

```
┌────────────────────────── 控制面 kvmcloud-control ──────────────────────────┐
│  HTTP API :8080（Gin）      gRPC :9443（节点注册/心跳）    水位监控（≥90% 告警） │
│  ├─ 四维超开放置 PlaceVM    ├─ Register（JOIN_TOKEN，幂等） └─ overcommit_alerts │
│  ├─ 带宽仲裁（保障/借用/抢占）└─ Heartbeat（快照 + 看门狗 offline）              │
│  └─ 共享池管理                                          PostgreSQL（squirrel）  │
└────────────────────────────────────┬────────────────────────────────────────┘
                               gRPC（9443）
┌────────────────────────────────────┴──────────── 计算节点 kvmcloud-agent ─────┐
│  注册/心跳 · TC HTB QoS（rate=min, ceil 动态）· 资源采集 · 内存气球 · KSM        │
└──────────────────────────────────────────────────────────────────────────────┘
```

## 核心语义

**四维超开**（每节点可独立调优）：

| 维度 | 校验公式 | 默认比 |
| --- | --- | --- |
| CPU | `ΣvCPU ≤ physical × ratio` | 4.0 |
| 内存 | `Σmem ≤ physical × ratio` | 1.5 |
| 磁盘（精简置备） | `Σdisk ≤ physical × ratio` | 2.0 |
| 带宽 | `Σmin_kbps ≤ NIC × ratio` | 1.0 |

放置请求任一维超限即拒绝（`409 overcommit_exceeded`，错误含维度名），四维同事务原子更新。

**带宽三场景**（`internal/bandwidth`，纯函数 + advisory lock 串行化同池）：

1. **保障**：创建策略时两级校验——节点侧 `Σmin ≤ NIC×ratio`、池侧 `Σmin ≤ capacity`；
2. **借用**：池余量充足直接授予（`granted`），ceil 从 min 提升到 min+granted；
3. **抢占**：余量不足按优先级压回低优先级借用方（永不低于其 min），凑足授予（`preempted`）；凑不足整体拒绝（`denied`）。全部事件落 `borrow_events` 审计。

**水位告警**：任一维 `allocated/(physical×ratio) ≥ 0.90` 写入告警（阈值可配，10 分钟冷却），心跳回执携带四维水位。

## 快速开始

**极客模式**一行命令（两步式：下载后校验执行；自动识别发行版、换国内源、自动建库）：

```bash
curl -fsSL https://gitee.com/yuntianojo/kvmcloud/raw/main/install.sh -o /tmp/kvmcloud-install.sh \
  && sudo bash /tmp/kvmcloud-install.sh all-in-one      # 或 control / agent --control-addr IP:9443 --token TOKEN
```

**海外用户**走自建德国 CDN 分发（默认 `--mirror cdn`，二进制与安装器均从 CDN 分发并 sha256 校验）：

```bash
curl -fsSL https://cdn.kvm.mianyun.cloud/install-overseas.sh -o /tmp/kc-os.sh && sudo bash /tmp/kc-os.sh all-in-one
```

**控制台（Web 前端）**单独安装/升级（装好 nginx、fail-closed sha256 校验、`/api/` 反代主控 8080；装完页面 http://<IP>/ 即可登录）：

```bash
curl -fsSL https://cdn.kvm.mianyun.cloud/frontend-install.sh -o /tmp/kc-web.sh && sudo bash /tmp/kc-web.sh
# 控制面在其它机器时：sudo bash /tmp/kc-web.sh --api-addr http://<主控IP>:8080
```

控制面没装时会提示先跑主控安装；重新执行脚本即覆盖升级。

**经典方式**：

```bash
# 单机全栈（开发/体验/小规模生产）
export DATABASE_URL="postgres://kvmcloud:<密码>@127.0.0.1:5432/kvmcloud"
sudo -E ./install.sh all-in-one

# 生产：主控
sudo -E ./install.sh control

# 生产：每台计算节点（不装 PG/Redis/NATS，只装 KVM/libvirt/TC）
sudo ./install.sh agent --control-addr 10.0.0.10:9443 --token <JOIN_TOKEN> \
    --cpu-ratio 4 --mem-ratio 1.5 --disk-ratio 2 --bw-ratio 1
```

三形态（all-in-one / control+多 agent / agent-only）行为完全一致：依赖服务只装一份；Agent 不监听端口；端口规划 8080/9443/5432/6379/4222。完整步骤与验收见 [docs/deploy.md](docs/deploy.md)，功能全景见 [docs/features.md](docs/features.md)。

## 开发

```bash
make build     # bin/kvmcloud-control + bin/kvmcloud-agent
make test      # 单元测试（调度/仲裁/水位/QoS 命令生成）
make coverage  # 覆盖率
cd web && npm ci && npm run build   # 控制台（Vue3 + Vite）
# 发版时：tar -czf web-dist.tar.gz -C web/dist . ，随 release 附件上传（CDN 自动同步）
```

控制台 13 个页面：仪表盘（水位总览 + 新架构聚合）/ 虚拟机（创建 + 变配/迁移/回收站 + 任务轮询）/ 镜像市场（源同步 + 远端多选拉取 + 本地状态轮询）/ 云盘快照 / 安全组 / 端口转发 / 流量包 / 节点（超开比调优 + Pull 式接入向导）/ 带宽策略（借用/抢占 + VM 指标图）/ 共享池 / 任务 / 审计 / 水位告警。

控制台鉴权：新架构 API 走 `Bearer <KVMCLOUD_CONSOLE_TOKEN>`（主控 control.env，安装器随机生成，浏览器首次访问时粘贴一次）；前置缺失（Redis/令牌/基线迁移）时主控自动降级为 legacy-only。

## 自动更新

`kvmcloud-control` / `kvmcloud-agent` 内置自更新（默认开启）：定时检测 Gitee/GitHub 双通道新版本 → `checksums.txt` SHA-256 校验下载 → 原子替换二进制 → `systemctl restart` + 健康探测，失败自动回滚旧版。`KC_AUTO_UPDATE=check` 仅检测告警，`off` 关闭；详见 [docs/deploy.md](docs/deploy.md#6-本体自动更新)。

## 安全设计

- **源码零 SQL 文本**：语句经 squirrel 构建器生成，参数一律绑定占位符；DDL 为内嵌静态文件。
- **凭据不落源码**：`DATABASE_URL`、`CONTROL_JOIN_TOKEN` 等只从环境变量读取；env 文件 0600；`config/*.env.example` 不含可用凭据。
- **命令白名单**：Agent 侧仅 tc/virsh/nproc/df/free 可达，参数列表执行不经 shell，接口名正则白名单校验。
- **令牌校验**：注册令牌常量时间比较，支持有效期与一次性使用。

## 目录

```
api/proto/           gRPC 协议（Register/Heartbeat/QoS 下发）
cmd/control|agent    两个入口
internal/            store / bandwidth / monitor / grpcserver / api / agentlib / auth / model / pb
deploy/              systemd 单元
web/                 Vue3 控制台
install.sh           三形态安装/卸载
docs/deploy.md       部署指南（含 API 示例与故障排查）
```

## 赞助者
我们衷心感谢各位赞助者为我们提供的资金、服务器以及其他帮助。在大多数情况下，即使几乎没有反馈或回赠，他们依然慷慨地给予了我们这些支持。
这不仅推动了我们的开发进度，也为后续优化提供了更多可执行的建议，并为我们提供了部分可用于测试的硬件。
我们特别感谢以下赞助者：

企业赞助

[九霄云](https://idc.jiuxiaoyunidc.top/)——买服务器就找九霄云
![佛系云](.github/666576ed39582674ac58cedce2fbc406.png)
[佛系云](https://idc.idcfx.com/)——轻松上云，自营/合作资源主打一体化云资源

个人赞助


## License

Apache-2.0