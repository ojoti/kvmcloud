# 开放 API（自助重装 / 电源 / 任务查询）

租户可通过 API Key 直接调用控制面 REST API（与控制台相同的能力面）。当前版本先
提供**文档合同**（端点、鉴权、错误码）；客户区/上游计费系统按此对接，无需再为
重装单独提权。

## 鉴权

```
Authorization: Bearer <API_KEY>
```

- API Key 由平台签发，服务端仅保存 SHA-256 摘要（旧架构 `api_keys` 表，
  `docs/api/design.md`）；明文 Key 仅创建时展示一次，不落日志。
- 主体与租户在网关层解析（`coreapi.Principal`），请求体不参与身份注入；
  所有资源路由强制租户归属（RLS + WHERE tenant_id）。
- `Idempotency-Key`：所有 `POST` 状态变更请求必填（UUID 或 ≤64 字符安全
  字符集），同一 key 重复请求返回首次结果（幂等重放）。

## 重装系统盘

```
POST /api/v1/vms/{id}/reinstall
```

- **前置**：仅 `stopped` 状态可重装（`vm_running` → 422）；运行中实例先
  `POST /api/v1/vms/{id}/actions/stop` 并轮询到 stopped（回报链路自动收敛状态）。
- **镜像模式（二选一）**：
  - `image_id`（UUID）：本地镜像（列表 `GET /api/v1/local-images`，
    仅 `available`）；如 `{"image_id": "…"}`
  - `image_source_name`：预置第三方镜像源名称（本地直装镜像，如
    `aliyun-ubuntu-releases` 等 8 个平台级源）；如
    `{"image_source_name": "ubuntu-24.04-lts"}`
- 响应 `202 Accepted`：`{"task_id": "…", "state": "running"}`；随后
  `GET /api/v1/tasks/{task_id}` 轮询到 `succeeded|failed`。
- 重装语义：仅重建系统盘（保留 IP、账本、数据盘/快照不受影响）；Agent 端
  shutoff → dumpxml 留档 → undefine → 旧盘 .bak → 下载校验/池引用 → 新 qcow2
  → re-define，完成后保持 `stopped`，租户自行开机。
- 失败错误码：`vm_not_found` / `vm_not_stopped(409)` / `image_not_found` /
  `image_pull_required`（远端镜像模式，暂不支持）/ `idempotency_key_required` /
  `forbidden` / `unsupported_kind`（Agent 他类型执行器未落地时回报）。

## 电源

```
POST /api/v1/vms/{id}/actions/{start|stop|reboot}?hard=<0|1>
```

- `202`：状态随 Agent domstate 回报收敛；重装前的关机用普通 `stop` 即可。

## 任务对账

```
GET /api/v1/tasks?vm_id={id}&limit=&cursor=
```

- 列表/详情（`GET /tasks/{id}`）返回 `kind / state(running|succeeded|failed) /
  error_code / timestamps`；建议轮询间隔 2s、终态即停。

## 示例（curl）

```bash
KEY="kc_live_xxx"          # 平台签发的明文 Key
BASE="https://console.example.com/api/v1"
ID=$(uuidgen)              # Idempotency-Key 每次新建

# 1) 关机（若运行中）
curl -sS -X POST "$BASE/vms/<vm-id>/actions/stop" \
  -H "Authorization: Bearer $KEY" -H "Idempotency-Key: $ID"

# 2) 重装为本地镜像（可为 Ctrl 面板内置源）
curl -sS -X POST "$BASE/vms/<vm-id>/reinstall" \
  -H "Authorization: Bearer $KEY" -H "Idempotency-Key: $(uuidgen)" \
  -H "Content-Type: application/json" \
  -d '{"image_source_name":"ubuntu-24.04-lts"}'

# 3) 轮询任务
curl -sS "$BASE/tasks/<task-id>" -H "Authorization: Bearer $KEY"
```

> 边界：`vm.reset_password` 执行器尚未落地，Agent 回报 `unsupported_kind`
> 确定性失败；文档合同先行，执行器落地后语义不变。
