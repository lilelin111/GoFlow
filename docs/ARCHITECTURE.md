# 架构与实现

本文按当前 `main` 的源码说明 GoFlow 的模块职责、数据库模型、调度与执行事务，并集中记录实现边界和改进顺序。它是现状文档，不代表已经实现的目标架构。

## 总体结构

```text
┌──────────────────────────────────────────────────────────────┐
│ HTTP Client                                                  │
└──────────────────────────────┬───────────────────────────────┘
                               ▼
┌──────────────────────────────────────────────────────────────┐
│ internal/httpapi                                             │
│ chi router · JSON decode · 写接口 · 查询接口 · /healthz      │
└──────────────────────────────┬───────────────────────────────┘
                               │ WorkflowStore
                               ▼
┌──────────────────────────────────────────────────────────────┐
│ internal/store                                               │
│ DAG 校验 · 事务 · 调度创建 · 任务领取 · 完成 / 失败          │
└───────────────▲────────────────────────────▲─────────────────┘
                │                            │
┌───────────────┴─────────────┐  ┌───────────┴─────────────────┐
│ internal/scheduler          │  │ internal/worker             │
│ 每 1 秒扫描到期 schedules   │  │ 每 5 秒领取 1 个 ready 任务 │
└───────────────┬─────────────┘  └───────────┬─────────────────┘
                │                            │
                └─────────────┬──────────────┘
                              ▼
┌──────────────────────────────────────────────────────────────┐
│ PostgreSQL                                                   │
│ workflows · workflow_tasks · task_dependencies · schedules   │
│ workflow_runs · task_runs                                    │
└──────────────────────────────────────────────────────────────┘
```

整个系统是单体 Go 进程内启动三类组件：

1. 一个 HTTP Server；
2. 一个 Scheduler goroutine；
3. 一个 Worker goroutine。

多个 GoFlow 进程可以连接同一个数据库；调度与领取 SQL 使用行锁以支持多实例，但当前没有集群成员管理、主节点选举或分布式锁服务。

## 进程生命周期

### 启动

```text
main()
  └─ run()
      ├─ signal.NotifyContext(Interrupt, SIGTERM)
      ├─ slog TextHandler → stdout
      ├─ 读取 DATABASE_URL / SERVER_ADDR
      ├─ pgxpool.New(ctx, dsn)
      ├─ db.Ping(ctx)                  // 失败立即返回
      ├─ store.New(db)
      ├─ httpapi.New(dataStore)
      ├─ scheduler.New(dataStore, logger)
      ├─ workerID = hostname + "-" + UnixNano
      ├─ worker.New(dataStore, workerID, logger)
      ├─ go cronScheduler.Run(ctx)     // wg +1
      ├─ go taskWorker.Run(ctx)        // wg +1
      └─ go server.ListenAndServe()    // 错误写入 channel
```

`http.Server` 配置：

| 配置 | 值 |
| --- | --- |
| `Addr` | `SERVER_ADDR`，默认 `:8080` |
| `Handler` | `api.Routes()` |
| `ReadHeaderTimeout` | 5 秒 |

没有额外配置读取头大小、读写超时、空闲超时、TLS 或中间件。

### 退出

主 goroutine 同时等待 `serverErr` 与 `ctx.Done()`：

```text
Ctrl+C / SIGTERM
  → ctx 取消
  → 记录 "shutdown signal received"
  → server.Shutdown(最多 5 秒)
  → wg.Wait() 等待 Scheduler 与 Worker
  → db.Close()（defer）
  → 记录 "server stopped"
```

实现细节：

- `server.ListenAndServe()` 正常关闭时返回 `http.ErrServerClosed`。
- 错误判断写成了 `errors.Is(err, http.ErrServerClosed)`，其中 `err` 是最初创建连接池返回的错误变量，不是 channel 中的 `err3`。由于连接池创建成功时 `err == nil`，正常关闭事件若先被 channel 分支处理，会被包装成 `http server : http: Server closed` 返回错误；收到信号时通常先走 `ctx.Done()`。
- Worker 的 `claimAndExecute` 不在单独可等待的任务上下文内；关闭时正执行的任务可能因 `ctx` 取消而失败落库失败。

## 模块职责

### `internal/httpapi`

- `WorkflowStore` 将 HTTP 层与具体存储解耦，便于未来用 mock 做测试；
- `API.Routes` 只注册 6 个端点，无路由分组、版本前缀或中间件；
- `writeJSON` 设置 `Content-Type: application/json` 后编码；
- `decodeJSON` 限制读取 1 MiB，禁止未知字段；
- `ParseID` 只接受大于 0 的 `int64`。

### `internal/store`

系统的事务核心。对外提供：

- 工作流：`CreateWorkflow`、`GetWorkflow`
- 运行：`StartRun`、`GetRun`
- 调度：`CreateSchedule`、`CreateDueRuns`
- Worker：`ClaimTask`、`CompleteTask`、`FailTask`

`httpapi` 仅依赖其中 5 个方法；Scheduler / Worker 持有具体 `*store.Store`。

### `internal/scheduler`

- 简单 Ticker 循环，周期 1 秒；
- 每个 tick 调 `CreateDueRuns(ctx, time.Now().UTC())`；
- 数据库错误只记日志，不终止循环；
- 单次事务最多处理 20 条到期配置。

### `internal/worker`

- 简单 Ticker 循环，周期 5 秒；
- 每个 tick 最多领取并执行一个任务；
- 当前唯一执行器是内存级 `echo`；
- 结果调用 `CompleteTask` 或 `FailTask`；
- Worker ID 每次进程启动重新生成，不是稳定节点身份。

## 数据模型

### 表关系

```text
workflows 1 ─── * workflow_tasks
    │                   │  ▲
    │                   │  └── task_dependencies * ── * workflow_tasks
    │                   │          (task_id depends_on_task_id)
    │                   │
    ├── * schedules     │
    │                   │
    └── * workflow_runs 1 ─── * task_runs * ── 1 workflow_tasks
                               (每次运行每个任务唯一)
```

### 表与关键约束

| 表 | 关键字段 | 约束 / 索引 |
| --- | --- | --- |
| `workflows` | `id`, `name`, `created_at` | 主键 `id`；`name NOT NULL`，不禁止空串 |
| `workflow_tasks` | `workflow_id`, `task_key`, `executor`, `config` | 外键级联删除；`UNIQUE(workflow_id, task_key)`；`executor` 默认 `echo`；`config JSONB NOT NULL DEFAULT '{}'` |
| `task_dependencies` | `task_id`, `depends_on_task_id` | 联合主键；两侧外键级联删除；`CHECK(task_id <> depends_on_task_id)` |
| `schedules` | `workflow_id`, `cron_expr`, `next_run_at`, `enabled` | 外键级联删除；`enabled` 默认 true；部分索引 `schedules_due_idx` |
| `workflow_runs` | `workflow_id`, `trigger_type`, `status`, `created_at`, `finished_at` | 外键到 `workflows(id)`，未声明级联；状态默认 `running` |
| `task_runs` | `workflow_run_id`, `task_id`, `status`, `attempts`, `available_at`, `lease_owner`, `lease_expires_at`, `started_at`, `finished_at`, `output`, `error_message` | 运行外键级联删除；任务外键；`UNIQUE(workflow_run_id, task_id)`；`task_runs_ready_idx(status, available_at)` |

没有数据库级枚举或 CHECK 约束限制状态值、`trigger_type`、`attempts >= 0` 或租约字段组合，合法性完全依赖 Go 代码。

### 状态机

工作流运行：

```text
INSERT 默认 running
  ├─ 任一任务 FailTask ─────────────▶ failed + finished_at
  └─ 所有 task_runs 都是 succeeded ─▶ succeeded + finished_at
```

任务运行：

```text
无依赖：ready
有依赖：waiting
waiting + 所有依赖 succeeded → ready
ready + Worker ClaimTask → running（attempts += 1，写 lease）
running + CompleteTask → succeeded（清 lease、finished_at）
running + FailTask → failed（清 lease、finished_at）
```

没有其他迁移路径。

## 关键事务与并发

### 1. 创建工作流

`CreateWorkflow` 先做纯内存 `validateDAG`，再开启事务：

1. 插入 `workflows` 获取 `workflowID`；
2. 遍历任务，插入 `workflow_tasks`，记录 `key → id`；
3. 遍历依赖，插入 `task_dependencies`；
4. 提交；任一步失败由 `defer tx.Rollback` 回滚。

DAG 校验算法：

- 用 map 建 key 索引并检测空 key / 重复 key；
- 检测依赖是否在 map 中；
- 用 0 / 1 / 2 三色状态 DFS 判环。

校验局限：

- 不校验 `name` 非空；
- 不校验执行器已注册；
- 不校验 `echo.config` 字段类型与延迟范围；
- 不预检 `depends_on` 内部重复，重复会在数据库主键处失败。

### 2. 手动触发

`StartRun` 开启事务并调用 `startRunTx`：

1. `INSERT workflow_runs(...) RETURNING id`，状态用表默认 `running`；
2. 单条 `INSERT ... SELECT` 从 `workflow_tasks` 为每个任务创建 `task_runs`：
   - 若在 `task_dependencies` 中存在该 `task_id` 的任意行，状态 `waiting`；
   - 否则状态 `ready`；
3. 插入行数为 0 则报错并回滚；
4. 提交。

步骤 2 由数据库一次完成，依赖存在性判断与 `task_runs` 初始化处于同一事务。

### 3. 到期 Cron 调度

`CreateDueRuns(ctx, now)` 事务：

1. 查询 `enabled = TRUE AND next_run_at <= now`；
2. `ORDER BY next_run_at FOR UPDATE SKIP LOCKED LIMIT 20`；
3. 收集被锁定的 `id / workflow_id / cron_expr` 并关闭 rows；
4. 对每条：
   - `cron.ParseStandard` 解析表达式；
   - `startRunTx(..., "cron")` 创建运行；
   - `UPDATE schedules SET next_run_at = schedule.Next(now)`；
5. 全部提交，任何一条失败整个批次回滚。

并发与边界：

- `SKIP LOCKED` 让多个调度器实例可以并行处理不同到期行；
- 每次在同一事务里创建运行并推进时间；
- `schedule.Next(now)` 从当前时间计算，所以停机错过多个周期时只生成一条运行，不补历史；
- 单批一条失败会回滚整批，下个 tick 重试；
- 未对 `enabled=false` 提供 API，只在数据库层保留开关。

### 4. 领取任务

`ClaimTask(ctx, workerID)` 是一条 CTE SQL：

```text
picked = SELECT task_run JOIN workflow_task
         WHERE status='ready' AND available_at <= now()
         ORDER BY available_at
         FOR UPDATE OF task_run SKIP LOCKED
         LIMIT 1

UPDATE picked task_run
   SET status='running'
       lease_owner=workerID
       lease_expires_at=now()+60s
       attempts=attempts+1
       started_at=COALESCE(started_at, now())
RETURNING ...
```

含义：

- `ready` 且到期可执行的任务才能领取；
- 并发 Worker 不会拿到同一个被锁 task_run；
- 所有权写入 `lease_owner`；
- 首次开始时间保留，后续若重新领取不会覆盖 `started_at`。

关键缺口：领取条件没有 `lease_expires_at < now()` 的 running 任务回收分支，因此租约只写不回收。

### 5. 任务成功与 DAG 解锁

`CompleteTask` 事务：

1. 更新 `task_runs` 为 `succeeded`，写 `output`、`finished_at`，清空租约；
   - WHERE 包含 `status='running' AND lease_owner=$worker`；
   - 影响 0 行说明所有权已丢失，返回错误并回滚。
2. 更新同一运行的 `waiting` 下游：
   - 计算该下游依赖总数；
   - 计算其依赖中状态为 `succeeded` 的数量；
   - 两者相等才置 `ready`、`available_at=now()`。
3. 若该运行不存在任何 `status <> 'succeeded'` 的任务，则把 `workflow_runs` 置 `succeeded` 并写 `finished_at`。
4. 提交。

该事务同时保证“当前任务成功”“下游解锁”“整个运行完成”的原子性。

### 6. 任务失败

`FailTask` 事务：

1. 按 `running + lease_owner` 所有权条件更新当前任务为 `failed`，写错误与结束时间，清租约；
2. 无条件把所属 `workflow_runs` 更新为 `failed + finished_at`；
3. 提交。

当前仅这些动作：

- 不取消同运行中其他 `ready` / `running` 任务；
- 不把等待失败依赖的 `waiting` 任务改成失败或取消；
- 不设置重试时间或死信状态；
- Worker 之后仍可领取同运行其他 `ready` 行；
- 无租约所有权时本次 `FailTask` 返回错误；Worker 的 `FailTask` 错误处理判断的也是外层 `err`（此时通常为 nil），因此 `FailTask` 自身失败时不会按预期记录 `err1`，见下文。

## 查询实现

### `GetWorkflow`

1. 查询 `workflows` 主记录，无行转 `ErrNotFound`；
2. 查询 `workflow_tasks` 按 `id` 排序，把 `config::text` 转为 `json.RawMessage`；
3. 查询 `task_dependencies` 并关联父任务 `task_key`；
4. 在内存中把依赖名填回对应任务。

全部查询使用连接池但没有显式只读事务；当前没有修改工作流定义的 API，因此实际并发定义变更很少。

### `GetRun`

1. 查询 `workflow_runs`，`finished_at` 用 `sql.NullTime` 接收；
2. 无效 NULL 时不赋给响应，因此 `time.Time` 保持零值；
3. 查询该运行的 `task_runs` 并 JOIN `workflow_tasks` 取 `task_key`；
4. `output`、`error_message` 转指针；NULL 时保持 nil 并被 `omitempty` 省略；
5. `started_at`、`finished_at` 转 `time.Time`；NULL 时零值但不会被 `omitempty` 省略。

## 可观测性

当前只有标准输出 `slog.TextHandler`：

- 启动：`http server started`，带 `addr`、`worker_id`；
- 关闭：`shutdown signal received`、`server stopped`；
- Scheduler：`scan cron schedules failed`；
- Worker：`claim task failed`、`execute task failed`、`fail task`、`complete task failed`、`task completed successfully`。

缺少：

- HTTP 访问日志、请求 ID、耗时、状态码；
- 指标（Prometheus 等）与追踪（OpenTelemetry 等）；
- 任务执行耗时、队列长度、调度延迟、重试次数指标；
- 日志级别配置与 JSON 日志选项。

## 安全边界

| 风险 | 当前情况 |
| --- | --- |
| 身份与权限 | 无认证、无授权；任何可达客户端可创建 / 触发流程和调度 |
| 传输安全 | HTTP 明文，无 TLS 配置 |
| 网络暴露 | `SERVER_ADDR` 默认 `:8080`，监听所有网卡 |
| 数据库凭据 | 默认 `postgres/postgres` 仅为开发示例；未强制从安全存储读取 |
| 输入限制 | JSON 体限制 1 MiB、未知字段拒绝、路径 ID 正数校验；无严格 schema 字段长度 / 值域校验 |
| 错误泄露 | 大量存储错误原样写入 HTTP `error` |
| 执行安全 | 当前只有内存 `echo`，不执行命令；新增执行器时必须单独定义沙箱、超时与凭据策略 |
| 审计 | 无审计日志、无操作者身份 |

## 现状评审与改进顺序

以下按对可靠性与安全性的影响排序，供后续代码迭代参考。

### P0：租约回收、重试与崩溃恢复

**现象**：`ClaimTask` 只领取 `ready`，不扫描过期 `running`；`attempts` 字段只增加，无重试策略；Worker 中途退出后任务永久卡住。

**影响**：系统无法从 Worker 崩溃或网络分区恢复，不符合调度器基本可靠性。

**建议**：增加租约回收查询 / 后台 reaper，明确最大尝试次数、退避 `available_at`、终态 `failed` 或死信策略；所有回收和重领取操作保持所有权条件与事务安全。

### P0：修正失败传播和取消上下文

**现象**：`FailTask` 将工作流标失败后，兄弟 `ready` 任务仍可领取；依赖失败任务的下游一直 `waiting`；取消时 FailTask 复用已取消 ctx。

**影响**：运行状态与任务状态不一致，关闭服务可能留下永久 running。

**建议**：定义失败语义（fail-fast 或允许其他分支完成）；在同一事务中处理未执行任务；对终态持久化使用独立短超时上下文；修正 Worker 日志判断中的变量误用。

### P0：HTTP 错误语义与输入验证

**现象**：无效 DAG、非法 Cron、缺失外键等返回 500；空 workflow 名称可写入；错误文本直出。

**影响**：客户端无法区分请求错误与服务端故障，并暴露内部细节。

**建议**：引入领域错误类型并映射 400 / 404 / 409 / 422 / 500；校验名称、执行器、配置、重复依赖与长度；对外返回稳定错误码和不透明消息，详细错误只记服务端日志。

### P1：鉴权、网络与数据库安全

**现象**：无认证、无 TLS、默认监听全网卡、默认数据库口令、无速率限制。

**影响**：任意网络访问者都能写入工作流并消耗数据库/Worker 资源。

**建议**：默认仅绑定回环地址或显式要求安全配置；增加认证、授权、TLS 终止指引、限流和审计；默认配置不携带可用口令。

### P1：可观测性与就绪检查

**现象**：`/healthz` 不检查 DB；没有请求日志、指标、追踪和队列态势。

**影响**：故障难定位，无法基于数据库状态做就绪探针。

**建议**：区分 `/livez` 与 `/readyz`；增加 HTTP 请求日志、请求 ID、关键指标和任务耗时；接入统一日志配置。

### P1：补齐管理能力与响应类型

**现象**：只能创建和查询单个工作流/运行，没有列表、取消、重试、调度启停 API；未完成时间字段返回零值。

**影响**：实际使用难以管理和诊断；客户端需特判零时间。

**建议**：先为响应时间字段使用指针或 `omitzero` 并明确 JSON 契约，再增加分页列表、运行取消、手动重试、调度启停与审计。

### P2：迁移、测试与仓库卫生

- 引入版本化迁移工具和幂等 / 回滚策略；
- 为 DAG 校验、echo 执行器、HTTP、并发领取、解锁、失败、调度和关闭编写单元与 PostgreSQL 集成测试；
- 补充 README 之外的部署、备份、容量和升级说明；
- 增加 `.gitignore` 并清理 `.idea/`、SQL 本地路径注释等历史文件；
- 明确开源许可证与版本发布策略；
- 评估定时器轮询批量大小、Worker 并发度与优雅关闭等待上限。

以上属于后续代码与仓库维护工作，本次文档整理均未实施。
