# 开发指南

本文面向准备阅读、运行、调试或贡献 GoFlow 代码的开发者。开始前请先看 [架构与实现](ARCHITECTURE.md) 的现状评审，避免把当前原型接口当作稳定契约。

## 分支与目录

- 远程主分支：`main`
- Go 模块：`module goflow`
- 入口：`main.go`
- 核心包：`internal/httpapi`、`internal/store`、`internal/scheduler`、`internal/worker`
- 数据库初始化：`migrations/001_init.sql`
- 当前没有前端工程，也没有 `Makefile`、Dockerfile 或 docker-compose 配置

建议从 `main` 创建 `docs/...`、`fix/...`、`feat/...` 分支。

## 工具链

本次文档整理在以下环境完成静态验证：

| 工具 | 版本 / 状态 | 说明 |
| --- | --- | --- |
| Windows | amd64 | 本地验证平台 |
| Go | `1.27.3` | 与 `go.mod` 完全一致 |
| chi | `v5.1.0` | HTTP 路由与 URL 参数 |
| pgx | `v5.7.1` | PostgreSQL 连接池与驱动 |
| robfig/cron | `v3.0.1` | 标准 Cron 解析 |
| PostgreSQL | 本机存在服务但未连接 | 文档整理不创建、不修改数据库 |

`go.mod` 没有声明 PostgreSQL 最低版本。实际使用前请结合组织内的 PostgreSQL 支持策略确认。

## 获取源码与依赖

```powershell
git clone git@github.com:lilelin111/GoFlow.git
cd GoFlow
git switch main
go mod download
```

仓库没有 `.gitignore`，执行 `go build .` 会在当前目录写出二进制。开发时建议总是显式指定临时目录或独立构建目录，避免把产物提交进仓库。

## 数据库准备

GoFlow 启动时只创建连接池并 `Ping`，不会自动建表。运行服务前必须：

1. 准备 PostgreSQL 实例；
2. 创建 `goflow` 数据库（名称可自定义，但 `DATABASE_URL` 要一致）；
3. 执行 `migrations/001_init.sql`。

推荐在空数据库上用 `psql` 的单事务模式执行：

```powershell
$env:DATABASE_URL = "postgres://postgres:postgres@localhost:5432/goflow?sslmode=disable"

psql $env:DATABASE_URL -v ON_ERROR_STOP=1 -1 -f migrations/001_init.sql
```

注意：

- `001_init.sql` 不是幂等脚本，重复执行会因对象已存在而失败；
- 脚本本身没有版本表或迁移运行器；
- SQL 开头保留了作者本地路径注释，不影响执行，但属于仓库整洁度问题；
- 如果使用测试数据库，请在独立库执行，不要用开发者的日常库做实验。

## 配置与运行

只用两个环境变量：

| 变量 | 默认值 |
| --- | --- |
| `DATABASE_URL` | `postgres://postgres:postgres@localhost:5432/goflow?sslmode=disable` |
| `SERVER_ADDR` | `:8080` |

启动：

```powershell
$env:SERVER_ADDR = "127.0.0.1:8080"
go run .
```

启动时 `run()` 的执行顺序：

1. 创建可被 `Ctrl+C` / `SIGTERM` 取消的根上下文；
2. 创建文本格式 `slog` logger，输出到标准输出；
3. 创建 `pgxpool.Pool` 并 `Ping`；
4. 构造 `store.Store` 与 `httpapi.API`；
5. 构造调度器、生成 `workerID`、构造 Worker；
6. 启动调度器和 Worker goroutine；
7. 启动监听 `SERVER_ADDR` 的 HTTP Server。

任一前置连接步骤失败都会向标准错误输出并退出码 1。

## 构建

### 只验证编译

```powershell
go test ./...
go vet ./...
```

`go test ./...` 当前不连接 PostgreSQL，因为包内没有任何测试文件；它只完成编译。

### 构建到临时目录

本次实际验证过的写法：

```powershell
$out = Join-Path $env:TEMP "goflow-build-check.exe"
go build -o $out .
Get-Item $out
```

验证产物位于用户临时目录，不污染仓库。正式部署时可按目标平台自行使用 `go build -trimpath -o <目标路径> .`；仓库没有发布脚本或版本注入约定。

## 校验结果

文档整理阶段只读源码后执行：

| 命令 | 结果 |
| --- | --- |
| `go test ./...` | 通过；`goflow` 及 4 个 `internal` 子包全部 `[no test files]` |
| `go vet ./...` | 通过，无输出 |
| `go build -o <临时路径> .` | 通过，生成约 15.7 MiB Windows 可执行文件 |

未执行内容：

- 未运行 `go run .`；
- 未连接本机正在运行的 PostgreSQL 服务；
- 未创建数据库、表或测试数据；
- 未验证真实 HTTP 请求、Cron 到点触发和 Worker 执行链路。

因此当前只有编译级保证，没有行为级验证。

## 源码导览

### `main.go`

- `env(key, fallback)` 读取非空环境变量，否则用默认值；
- `run()` 组合数据库、HTTP、Scheduler、Worker；
- Worker ID 为 `主机名-UnixNano`；
- HTTP Server 只设置 `ReadHeaderTimeout: 5s`，没有 `ReadTimeout`、`WriteTimeout`、`IdleTimeout`；
- 收到退出信号后给 `server.Shutdown` 5 秒，再等待两个后台 goroutine。

### `internal/httpapi`

`httpapi.go`：

- 定义 `WorkflowStore` 接口，编译期断言 `*store.Store` 实现该接口；
- 注册 6 条路由；
- 写 JSON / 错误响应；
- `decodeJSON` 使用 1 MiB 限制并禁止未知字段；
- `ParseID` 解析正 `int64`；
- 实现创建、手动触发、创建调度与 `/healthz`。

`query.go`：

- `GET /workflows/{id}` 调用 `GetWorkflow`；
- `GET /runs/{id}` 调用 `GetRun`；
- 将 `store.ErrNotFound` 映射为 404。

### `internal/store/store.go`

- 数据结构：`TaskSpec`、`WorkflowInput`、`ClaimedTask`；
- `CreateWorkflow`：DAG 校验 + 事务插入工作流、任务、依赖；
- `validateDAG`：非空、key 唯一、依赖存在、DFS 判环；
- `StartRun` / `startRunTx`：创建运行和所有任务运行记录；
- `CreateSchedule`：解析标准 Cron、计算 UTC 下次时间；
- `CreateDueRuns`：锁定到期配置、创建 cron 运行、推进时间；
- `ClaimTask`：用 CTE + `FOR UPDATE SKIP LOCKED` 领取一个任务并写租约；
- `CompleteTask`：标记成功、解锁全部依赖满足的下游、必要时完成工作流；
- `FailTask`：标记当前任务和工作流失败。

### `internal/store/query.go`

- `GetWorkflow`：先查工作流，再查任务和依赖；返回 `WorkflowDetail`；
- `GetRun`：先查工作流运行，再查任务运行；返回 `RunDetail`；
- 使用 `sql.NullTime` / `sql.NullString` 中转数据库 NULL；
- 空列表显式初始化为 `[]`。

### `internal/scheduler/scheduler.go`

- `time.NewTicker(time.Second)`；
- 每个 tick 调用 `CreateDueRuns(ctx, time.Now().UTC())`；
- 出错只记录日志，下个 tick 继续重试。

### `internal/worker/worker.go`

- `time.NewTicker(5 * time.Second)`；
- 每个 tick 只调用一次 `claimAndExecute`；
- `execute` 当前 `switch task.Executor` 只有 `case "echo"`；
- 支持 `message` 与 `delay_seconds`，延迟范围 0–20 秒；
- 失败调用 `FailTask`，成功调用 `CompleteTask`。

### `migrations/001_init.sql`

创建六张表：

- `workflows`
- `workflow_tasks`
- `task_dependencies`
- `schedules`
- `workflow_runs`
- `task_runs`

以及 `task_runs_ready_idx`、`schedules_due_idx` 两个索引。表关系与字段约束见 [架构与实现](ARCHITECTURE.md#数据模型)。

## 接口联调

服务启动后可先调用 `/healthz`，再按 [用户指南](USER_GUIDE.md) 创建工作流与手动运行。API 字段和实际状态码见 [API 参考](API.md)。

本地排查建议：

1. 先确认 PostgreSQL 中六张表存在；
2. 确认 `SERVER_ADDR` 与请求地址一致；
3. 创建 DAG 后先用 `GET /workflows/{id}` 检查保存结果；
4. 手动触发后记录 `run_id`，轮询 `GET /runs/{id}`；
5. 同时观察标准输出中的 Worker 日志：
   - `claim task failed`
   - `execute task failed`
   - `fail task`
   - `complete task failed`
   - `task completed successfully`
6. Worker 首次领取前约需等待 5 秒，不应立即判断失败。

## 修改代码时的重点风险

- **事务边界**：`CreateWorkflow`、`StartRun`、`CreateDueRuns`、`CompleteTask`、`FailTask` 都依赖事务；修改时确保 defer rollback 与 commit 语义不被破坏。
- **并发领取**：`ClaimTask` 的 CTE、`FOR UPDATE OF tr SKIP LOCKED`、所有权条件三者共同防止重复执行；改动 SQL 需要并发集成测试。
- **下游解锁**：`CompleteTask` 用依赖总数与成功依赖数比较；新增状态或可选依赖时需重新验证 NULL / 计数语义。
- **失败处理**：`FailTask` 不取消兄弟分支，也不解锁下游；若扩展重试，需先定义失败、重试、终止状态机。
- **上下文取消**：Worker 在失败后使用同一 `ctx` 写库；优雅关闭时需要注意取消传播。
- **时间语义**：调度统一 UTC；响应中的零值时间目前不会被 `omitempty` 省略。
- **HTTP 错误映射**：当前只有查询接口映射 404，写接口大量语义错误返回 500。

## 测试建议

当前没有测试文件。后续优先级建议：

1. `validateDAG` 单元测试：空任务、空 key、重复 key、缺失依赖、自依赖、多节点环、合法 DAG；
2. `echo` 执行器表驱动测试：默认消息、自定义消息、0/20 秒边界、负数、>20、非法 JSON、上下文取消；
3. HTTP 层测试：可用 `httptest` + `WorkflowStore` mock 验证状态码与 JSON；
4. PostgreSQL 集成测试：临时 schema / 独立测试库，覆盖事务回滚、DAG 解锁、失败传播、多 Worker 领取；
5. 时间相关测试：通过注入时钟或直接调用 `CreateDueRuns(ctx, fixedTime)` 验证错过窗口和 `next_run_at` 推进。

## 文档贡献

只整理文档时：

1. 不要运行 `go run .`、迁移 SQL 或任何写数据库命令；
2. 不要修改 `.idea/`、源码、`go.mod`、`go.sum` 或 `migrations/`；
3. 保持 README、API、用户指南、架构文档中的状态码与限制一致；
4. 运行 `git diff --check` 和本地 Markdown 链接检查。

协作规则见 [贡献指南](../CONTRIBUTING.md)。
