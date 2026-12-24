# GoFlow 用户指南

本文说明如何准备 PostgreSQL、配置并启动 GoFlow，以及如何通过 HTTP 完成创建、触发、调度与查询。

## 使用前须知

- GoFlow 当前是服务端原型，没有网页控制台或命令行管理工具。
- 当前任务执行器只有 `echo`，用于验证调度和依赖推进，不能执行任意命令。
- 没有用户体系与权限控制，默认监听 `:8080` 所有网卡；请只在可信本机或隔离网络使用。
- 不要将默认口令用于生产或公开网络。

## 环境要求

- Go `1.27.3`
- PostgreSQL 服务
- `psql`（用于创建数据库与执行初始化 SQL）；其他 PostgreSQL 客户端也可以
- `curl.exe` 或 PowerShell 7 的 `Invoke-RestMethod`（调用 API）

## 初始化 PostgreSQL

以下命令使用源码中的默认连接信息：

```text
主机：localhost
端口：5432
用户：postgres
密码：postgres
数据库：goflow
SSL：disable
```

### 1. 创建数据库

```powershell
psql "postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable" -c "CREATE DATABASE goflow;"
```

### 2. 执行初始化 SQL

```powershell
psql "postgres://postgres:postgres@localhost:5432/goflow?sslmode=disable" -v ON_ERROR_STOP=1 -f migrations/001_init.sql
```

说明：

- `migrations/001_init.sql` 创建 6 张表和 2 个索引。
- SQL 中没有 `IF NOT EXISTS`，重复执行会因表已存在而失败。
- 脚本没有 `BEGIN` / `COMMIT`；使用 `psql -1` 可以把执行包装在单事务中：

  ```powershell
  psql "postgres://postgres:postgres@localhost:5432/goflow?sslmode=disable" -v ON_ERROR_STOP=1 -1 -f migrations/001_init.sql
  ```

- 仓库没有迁移版本表，后续 SQL 变更需要人工管理。

## 配置环境变量

`main.go` 只读取两个环境变量：

| 变量 | 默认值 | 建议 |
| --- | --- | --- |
| `DATABASE_URL` | `postgres://postgres:postgres@localhost:5432/goflow?sslmode=disable` | 生产或共享环境必须改为自己的账号、密码并启用合适 SSL 模式 |
| `SERVER_ADDR` | `:8080` | 本地使用时建议明确写 `127.0.0.1:8080`，避免监听所有网卡 |

PowerShell 示例：

```powershell
$env:DATABASE_URL = "postgres://goflow_user:change-me@localhost:5432/goflow?sslmode=disable"
$env:SERVER_ADDR = "127.0.0.1:8080"
```

环境变量只在当前 PowerShell 会话及其子进程中有效。

## 启动服务

```powershell
go mod download
go run .
```

启动顺序：

1. 读取 `DATABASE_URL` 和 `SERVER_ADDR`；
2. 创建 pgx 连接池并 `Ping`；
3. 启动 Cron 调度器 goroutine；
4. 启动 Worker goroutine；
5. 启动 HTTP Server。

成功日志示例：

```text
time=2026-12-24T12:00:00.000+08:00 level=INFO msg="http server started" addr=127.0.0.1:8080 worker_id=HOST-1766558400000000000
```

如果数据库连接或 `Ping` 失败，服务会在监听 HTTP 之前退出。`worker_id` 由主机名和启动时的 Unix 纳秒时间生成，每个进程不同。

## 停止服务

在运行终端按 `Ctrl+C`，或在支持 Unix 信号的终端发送 `SIGTERM`：

1. 主上下文被取消；
2. HTTP Server 最多用 5 秒优雅关闭；
3. 调度器和 Worker 退出；
4. 连接池关闭。

注意：Worker 若正在执行 `echo` 延迟，会尝试把取消视为任务失败；但此时使用已取消的上下文写数据库，失败状态可能无法保存，任务可能保持 `running`。详见 [已知问题](#常见问题与排查)。

## 完整操作示例

以下示例使用 `curl.exe`，JSON 用单引号包裹时适用于 bash / Git Bash；Windows PowerShell 的引号规则不同，建议复制文件或使用下一节的 PowerShell 示例。

### 1. 健康检查

```bash
curl -sS http://127.0.0.1:8080/healthz
```

预期输出 `ok`。它只表示 HTTP 进程存活，不表示数据库可用。

### 2. 创建三节点工作流

```bash
curl -sS -X POST http://127.0.0.1:8080/workflows \
  -H "Content-Type: application/json" \
  -d '{
    "name": "demo-pipeline",
    "tasks": [
      {
        "key": "extract",
        "executor": "echo",
        "config": {"message": "extract done", "delay_seconds": 1}
      },
      {
        "key": "transform",
        "depends_on": ["extract"]
      },
      {
        "key": "notify",
        "depends_on": ["extract"]
      }
    ]
  }'
```

预期返回 `{"workflow_id":1}`。

### 3. 查看工作流

```bash
curl -sS http://127.0.0.1:8080/workflows/1
```

应看到 `extract`、`transform`、`notify` 三个任务，其中后两者的 `depends_on` 都包含 `extract`。

### 4. 手动触发

```bash
curl -sS -X POST http://127.0.0.1:8080/workflows/1/runs
```

预期返回：

```json
{"workflow_id":1,"run_id":1,"trigger":"manual"}
```

### 5. 查询运行状态

```bash
curl -sS http://127.0.0.1:8080/runs/1
```

时间线大致如下：

1. 刚创建时：`extract=ready`，`transform=waiting`，`notify=waiting`，工作流 `running`；
2. Worker 首个 5 秒轮询后：领取 `extract`，状态变 `running`，`attempts=1`；
3. `echo` 等待 `delay_seconds` 后完成，输出 `extract done`；
4. `CompleteTask` 解锁两个下游为 `ready`；
5. Worker 每个 5 秒周期只能领取一个任务，因此 `transform`、`notify` 会在后续周期依次完成；
6. 三者都成功后，工作流变 `succeeded` 并写入 `finished_at`。

### 6. 创建定时调度

每分钟触发一次：

```bash
curl -sS -X POST http://127.0.0.1:8080/workflows/1/schedules \
  -H "Content-Type: application/json" \
  -d '{"cron":"* * * * *"}'
```

预期返回 `workflow_id`、`cron` 和 UTC 时间 `next_run_at`。

调度器每秒检查到期时间。到点后创建一条 `trigger_type=cron` 的新运行，并把 `next_run_at` 推进到当前时刻之后的下一次触发时间。若停机跨过多个周期，只补一次运行。

## PowerShell 调用示例

PowerShell 7 推荐使用 `ConvertTo-Json` 构造请求体，避免手写引号：

```powershell
$body = @{
    name  = "powershell-demo"
    tasks = @(
        @{
            key            = "hello"
            executor       = "echo"
            config         = @{ message = "hello from PowerShell"; delay_seconds = 1 }
            depends_on     = @()
        }
    )
} | ConvertTo-Json -Depth 8

$workflow = Invoke-RestMethod `
    -Method Post `
    -Uri "http://127.0.0.1:8080/workflows" `
    -ContentType "application/json" `
    -Body $body

$workflow

$run = Invoke-RestMethod `
    -Method Post `
    -Uri "http://127.0.0.1:8080/workflows/$($workflow.workflow_id)/runs"

$run

Invoke-RestMethod -Uri "http://127.0.0.1:8080/runs/$($run.run_id)"
```

## 任务配置与执行结果

当前只支持 `executor = "echo"`：

| 配置 | 说明 |
| --- | --- |
| `message` | 非空字符串会原样写入 `task_runs.output`；为空或省略时输出 `task <task_id> executed ` |
| `delay_seconds` | 0–20 的整数；模拟执行耗时，负数或大于 20 会使任务失败 |

执行失败的可观察结果：

- 当前 `task_runs.status = failed`；
- 写入 `error_message` 与 `finished_at`；
- `workflow_runs.status = failed`，写入 `finished_at`；
- 下游依赖该任务的行不会解锁；同一运行里其他已 `ready` 的分支仍可能被执行。

## 数据库对象

初始化脚本创建：

| 表 | 用途 |
| --- | --- |
| `workflows` | 工作流定义 |
| `workflow_tasks` | 工作流内的任务节点 |
| `task_dependencies` | DAG 依赖边 |
| `schedules` | Cron 配置与下次运行时间 |
| `workflow_runs` | 工作流运行实例 |
| `task_runs` | 每个任务在一次运行中的状态、租约、输出与错误 |

索引：

- `task_runs_ready_idx (status, available_at)`：Worker 查找可领取任务；
- `schedules_due_idx (next_run_at) WHERE enabled = TRUE`：调度器查找到期配置。

## 常见问题与排查

| 现象 | 可能原因 | 排查 / 处理 |
| --- | --- | --- |
| 启动报 `create database pool` 或 `ping database` | `DATABASE_URL` 错误、PostgreSQL 未启动、网络或认证失败 | 检查服务、数据库名、账号密码、SSL 模式 |
| 启动报 `dial tcp ... connectex` | PostgreSQL 未监听目标地址或端口 | 检查主机、端口、防火墙和 PostgreSQL `listen_addresses` |
| API 报 `relation "workflows" does not exist` | 未执行初始化 SQL，或连接到错误数据库 | 确认 `DATABASE_URL` 指向的库并执行一次 `001_init.sql` |
| 端口监听失败 | `SERVER_ADDR` 被占用或格式不对 | 改用 `127.0.0.1:8081` 等可用地址 |
| POST 返回 400 `unknown field` | JSON 含未定义字段 | 对照 [API 参考](API.md) 删除未知字段 |
| POST 返回 400 `EOF` | 请求体为空 | 检查 `-d` 或 PowerShell `-Body` |
| 创建 DAG 返回 500 | 任务为空、key 重复、依赖不存在或成环 | 用返回的 `error` 文本定位；当前语义错误使用 500 |
| 创建 Cron 返回 500 | 表达式不是标准 5 段格式 | 使用如 `*/5 * * * *`、`0 2 * * *` 并检查返回错误 |
| 任务一直 `ready` | Worker 每 5 秒才轮询一次 | 等待至少一个轮询周期并查看 Worker 日志 |
| 任务一直 `running` | Worker 崩溃、关闭中断、数据库更新失败或租约无回收 | 当前没有自动恢复；需要人工检查数据库与日志 |
| 工作流已 `failed`，仍有其他任务运行 | 失败只标记当前任务与工作流，不取消兄弟分支 | 当前已知行为，见 [架构与实现](ARCHITECTURE.md#现状评审与改进顺序) |
| `/healthz` 返回 `ok` 但 API 报数据库错误 | 健康检查未 ping 数据库 | 不要把 `/healthz` 当作数据库就绪检查 |
| 多个实例会不会重复执行 | 领取与调度使用行锁 | 设计上会跳过已锁定行，但尚未用集成测试验证故障与租约边界 |

## 安全与数据清理

- 所有工作流、调度和运行记录都保存在 PostgreSQL，没有本地文件或缓存。
- 服务没有鉴权与 TLS，任何能访问 `SERVER_ADDR` 的客户端都可以创建流程、触发运行和创建调度。
- API 错误可能包含数据库原始错误文本，不要向不可信客户端暴露服务。
- 未设置请求级日志、审计、限流或配额。
- 如需清理测试数据，请在确认数据库仅用于测试后，由数据库管理员按外键顺序处理；仓库没有删除 API，也没有内置清理命令。
