# GoFlow API 参考

本文按当前 `main` 源码记录 HTTP 接口的实际行为。GoFlow 不提供 OpenAPI 文件或前端页面，所有操作通过 HTTP 完成。

## 基本约定

- 默认地址：`http://localhost:8080`
- 请求体：`application/json`
- 响应体：除 `/healthz` 外均为 `application/json`
- JSON 请求体通过 `io.LimitReader` 最多读取 1 MiB
- 解码启用 `DisallowUnknownFields()`，出现未知字段返回 400
- 解码只调用一次 `Decode`，没有显式检查请求体尾部是否还有第二个 JSON 值
- 路径中的 `{id}` 必须是正十进制 `int64`；非法值返回 400
- 错误统一为：

```json
{"error":"错误信息"}
```

> 状态码说明：当前实现只把 JSON 解码和路径 ID 解析错误映射为 400。DAG 语义错误、Cron 解析错误以及不存在的外键等存储层错误通常直接返回 500，并返回底层错误文本。

## 接口总览

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| `GET` | `/healthz` | 进程存活检查 |
| `POST` | `/workflows` | 创建工作流与 DAG |
| `POST` | `/workflows/{id}/runs` | 手动触发运行 |
| `POST` | `/workflows/{id}/schedules` | 为工作流创建 Cron 调度 |
| `GET` | `/workflows/{id}` | 查询工作流定义 |
| `GET` | `/runs/{id}` | 查询运行状态及任务明细 |

未注册的路径由 chi 返回默认 `404 page not found` 纯文本响应。

## 健康检查

### `GET /healthz`

只要 HTTP 服务可以处理请求，就返回：

```http
HTTP/1.1 200 OK
Content-Type: text/plain; charset=utf-8

ok
```

该接口不访问数据库，因此数据库中途失联时仍可能返回 `ok`。

## 创建工作流

### `POST /workflows`

在一个数据库事务中创建工作流、任务定义和依赖关系。

请求字段：

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `name` | string | 约定必填 | 工作流名称；数据库列为 `NOT NULL`，但当前不会拒绝空字符串 |
| `tasks` | array | 是 | 至少一个任务 |
| `tasks[].key` | string | 是 | 流程内唯一任务标识，不能为空 |
| `tasks[].executor` | string | 否 | 为空时默认 `echo` |
| `tasks[].config` | JSON | 否 | 为空时默认 `{}`；原样保存到 `workflow_tasks.config` |
| `tasks[].depends_on` | string[] | 否 | 当前任务依赖的 `key` 列表 |

服务端 DAG 校验：

- `tasks` 不能为空；
- `key` 不能为空且不能重复；
- 每个依赖必须引用同一请求中存在的任务；
- 不允许循环依赖。

请求示例：

```json
{
  "name": "daily-report",
  "tasks": [
    {
      "key": "extract",
      "executor": "echo",
      "config": {
        "message": "extract finished",
        "delay_seconds": 2
      }
    },
    {
      "key": "transform",
      "depends_on": ["extract"]
    },
    {
      "key": "notify",
      "depends_on": ["transform"]
    }
  ]
}
```

成功响应 `201 Created`：

```json
{"workflow_id":1}
```

可能错误：

| 状态码 | 场景 | 示例 |
| --- | --- | --- |
| 400 | 非法 JSON、未知字段、请求体无法解码 | `json: unknown field "owner"` |
| 500 | DAG 校验失败 | `至少存在一条输入`、`duplicate task key "a"`、`task "b" depends on missing task "x"`、`cycle detected at task "a"` |
| 500 | 数据库约束或写入失败 | 重复依赖导致主键冲突、连接异常 |

说明：

- `executor` 当前不校验取值，未知值会到 Worker 执行阶段才失败。
- `config` 只要求是合法 JSON；`echo` 执行时再反序列化为对象，类型不符会在执行阶段失败。
- 同一任务重复列出相同 `depends_on` 会触发依赖表主键冲突并返回 500。

## 手动触发运行

### `POST /workflows/{id}/runs`

为指定工作流创建一次 `trigger_type = manual` 的运行，并为该流程中每个任务创建一条 `task_runs` 记录。

- 无依赖任务初始化为 `ready`；
- 有任意依赖的任务初始化为 `waiting`。

请求示例：

```http
POST /workflows/1/runs
```

成功响应 `201 Created`：

```json
{
  "workflow_id": 1,
  "run_id": 1,
  "trigger": "manual"
}
```

可能错误：

| 状态码 | 场景 |
| --- | --- |
| 400 | `id` 不是正整数 |
| 500 | 工作流不存在导致外键错误、流程没有任务或数据库异常 |

当前不会把“工作流不存在”映射为 404。

## 创建 Cron 调度

### `POST /workflows/{id}/schedules`

请求示例：

```json
{
  "cron": "*/5 * * * *"
}
```

字段：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `cron` | string | `robfig/cron/v3` 的 `ParseStandard` 格式：标准 5 段表达式或该库支持的标准描述符 |

创建时以 `time.Now().UTC()` 计算 `next_run_at`，保存到 `schedules` 表并默认 `enabled = true`。同一工作流可以创建多条调度。

成功响应 `201 Created`：

```json
{
  "workflow_id": 1,
  "cron": "*/5 * * * *",
  "next_run_at": "2026-12-24T04:05:00Z"
}
```

可能错误：

| 状态码 | 场景 |
| --- | --- |
| 400 | `id` 非法、JSON 解码失败或出现未知字段 |
| 500 | Cron 表达式非法、工作流不存在或数据库异常 |

补充：

- 不接受 6 段秒级格式。
- 调度中没有显式时区字段，统一按 UTC 解释和推进。
- 调度创建后没有对应的查询、修改、启停或删除 API。

## 查询工作流定义

### `GET /workflows/{id}`

返回工作流元数据、全部任务及每个任务的依赖名称。任务按数据库 `id` 升序排列，依赖按父任务 `task_key` 排序。

成功响应 `200 OK`：

```json
{
  "id": 1,
  "name": "daily-report",
  "created_at": "2026-12-24T03:00:00.123456Z",
  "tasks": [
    {
      "id": 1,
      "key": "extract",
      "executor": "echo",
      "config": {
        "message": "extract finished",
        "delay_seconds": 2
      },
      "depends_on": []
    },
    {
      "id": 2,
      "key": "transform",
      "executor": "echo",
      "config": {},
      "depends_on": ["extract"]
    }
  ]
}
```

可能错误：

| 状态码 | 响应 |
| --- | --- |
| 400 | `{"error":"invalid id ..."}` |
| 404 | `{"error":"workflow not found"}` |
| 500 | `{"error":"..."}`，数据库查询失败 |

`tasks` 初始化为空切片而不是 `null`；没有依赖的任务返回 `depends_on: []`。

## 查询运行详情

### `GET /runs/{id}`

返回一条 `workflow_runs` 记录及其全部 `task_runs`，任务按 `task_runs.id` 升序排列。

运行中示例：

```json
{
  "id": 1,
  "workflow_id": 1,
  "trigger_type": "manual",
  "status": "running",
  "created_at": "2026-12-24T03:01:00.123456Z",
  "finished_at": "0001-01-01T00:00:00Z",
  "tasks": [
    {
      "id": 1,
      "task_id": 1,
      "task_key": "extract",
      "status": "succeeded",
      "attempts": 1,
      "output": "extract finished",
      "started_at": "2026-12-24T03:01:05.234567Z",
      "finished_at": "2026-12-24T03:01:07.345678Z"
    },
    {
      "id": 2,
      "task_id": 2,
      "task_key": "transform",
      "status": "ready",
      "attempts": 0,
      "started_at": "0001-01-01T00:00:00Z",
      "finished_at": "0001-01-01T00:00:00Z"
    }
  ]
}
```

字段说明：

| 字段 | 说明 |
| --- | --- |
| `trigger_type` | `manual` 或 `cron` |
| `status` | 工作流运行状态：`running`、`succeeded`、`failed` |
| `tasks[].status` | `ready`、`waiting`、`running`、`succeeded`、`failed` |
| `tasks[].attempts` | 每次成功领取加一；当前没有自动重试 |
| `tasks[].output` | 成功时的输出；未成功时省略 |
| `tasks[].error_message` | 失败原因；未失败时省略 |

时间字段注意：

- `finished_at`、`started_at` 是 `time.Time` 值搭配 `omitempty`；
- Go 不会因 `time.Time` 为零值而省略该字段；
- 所以未完成运行 / 任务仍会返回 `0001-01-01T00:00:00Z`，客户端应结合 `status` 判断。

可能错误：

| 状态码 | 响应 |
| --- | --- |
| 400 | `{"error":"invalid id ..."}` |
| 404 | `{"error":"run not found"}` |
| 500 | `{"error":"..."}`，数据库查询失败 |

## 状态模型

### 工作流运行 `workflow_runs.status`

```text
running ──(全部 task_runs 都 succeeded)──▶ succeeded
   │
   └──(任一任务执行失败)──────────────────▶ failed
```

### 任务运行 `task_runs.status`

```text
无依赖 ──▶ ready ──Worker 领取──▶ running ──成功──▶ succeeded
有依赖 ──▶ waiting                    │
             │                       └─失败──▶ failed
             └─所有依赖 succeeded──▶ ready
```

当前没有 `cancelled`、`retrying`、`timed_out` 或 `dead` 状态。

## 最小调用序列

```text
GET  /healthz
POST /workflows                          → workflow_id
POST /workflows/{workflow_id}/runs       → run_id
GET  /runs/{run_id}                      → 轮询状态
POST /workflows/{workflow_id}/schedules  → 创建周期触发
GET  /workflows/{workflow_id}            → 查看定义
```

完整可复制示例与 PowerShell 写法见 [用户指南](USER_GUIDE.md)。
