# 贡献指南

## 开发环境

- Go 1.23+（`go version`，工具链版本见 `go.mod`）
- Node 20+（前端）
- PostgreSQL 14+（本地开发可用 Docker）
- protoc 28+ 与 `protoc-gen-go`/`protoc-gen-go-grpc`（仅改动 `api/proto` 时需要）

## 目录速览

```
api/proto/          gRPC 协议定义（注册/心跳/QoS）
cmd/control         控制面入口（HTTP 8080 / gRPC 9443）
cmd/agent           计算节点 Agent 入口
internal/model      数据模型与状态常量
internal/store      持久层（squirrel 构建器，源码零 SQL 文本；migration.sql 内嵌 DDL）
internal/bandwidth  带宽仲裁纯函数（保障/借用/抢占）
internal/monitor    四维水位计算与告警
internal/grpcserver 节点注册/心跳 gRPC 服务端
internal/api        REST API（Gin）
internal/coreapi    租户 API、四维账本、Agent 命令投递与回报
internal/coredb     核心库编号迁移、角色授权及种子数据
internal/agentlib   Agent 侧 TC HTB QoS / 采集 / 气球 / KSM
deploy/             systemd 单元、SQL
web/                Vue3 控制台
install.sh          三形态安装（all-in-one / control / agent）
```

## 常用命令

```bash
make build      # 编译 control + agent 到 bin/
make test       # 全部单元测试
make coverage   # 覆盖率
make lint       # go vet
make frontend   # 构建前端
```

可选的本地集成验证（仓库根目录，临时依赖不写入应用的 `package.json`）：

```bash
checks="$(mktemp -d)"
npm install --prefix "$checks" --no-save @electric-sql/pglite playwright-core
node tools/validate_core_schema.mjs "$checks/node_modules/@electric-sql/pglite/dist/index.js"
npm --prefix web run build -- --outDir "$checks/web-dist"
node tools/validate_vm_console.mjs "$checks/node_modules/playwright-core/index.mjs" "$checks/web-dist" "$checks"
node tools/validate_image_market.mjs "$checks/node_modules/playwright-core/index.mjs" "$checks/web-dist" "$checks"
```

数据库脚本按编号加载 `internal/coredb/*.sql`，在内存库中验证权限、租户隔离、回收重试、IP 复用等；
不替代真实 PostgreSQL 的多连接并发或存量升级测试。控制台脚本需要本机安装 Chrome，使用模拟接口，
不连接控制面；分别验证虚拟机与云盘操作，以及镜像目录筛选、指定节点批量下载、部分失败重试、源同步和建机预选。
最后一个参数是可选的截图目录。

## 提交规范

- feat: 新功能
- fix: 缺陷修复
- perf: 性能优化
- docs/test/chore: 文档/测试/杂项

PR 请附：变更动机、验证方式（测试输出）、对四维超开或带宽语义的影响说明（如涉及）。

## 设计红线（评审必查）

1. **四维一致性**：任何新资源路径必须同时校验/更新 vCPU、内存、磁盘、带宽四个维度，
   复用 `store.PlaceVM` / `store.CheckOvercommit`，禁止绕行。
2. **保障值不可压穿**：抢占后 victim 的 `current_ceil_kbps >= min_kbps`，
   由 `bandwidth.Decide` 保证，改动需同步单测。
3. **同池串行化**：借用/回收必须经过 `pg_advisory_xact_lock(hashtext(pool_id))`。
4. **源码零 SQL 文本**：语句一律经 squirrel 构建器；参数一律绑定占位符。
5. **凭据不落源码**：只从环境变量读取；`config/*.env.example` 不含可用凭据。
6. **命令白名单**：Agent 新增命令执行需在 `agentlib.ExecRunner.Run` 白名单注册并写测试。
