# GoFlow

GoFlow 是一个用 **Go + PostgreSQL** 实现的轻量级任务编排与调度系统原型。它通过 HTTP API 创建工作流 DAG，支持手动触发和标准 Cron 调度，由后台 Worker 按依赖关系领取并执行任务，并记录工作流与每个任务的运行状态。

> **项目状态**
>
> 当前仓库是一个可编译、可阅读的核心原型，尚未达到生产级调度器标准：目前只有 `echo` 执行器，没有自动重试或租约回收，没有鉴权，也缺少自动化测试。请先阅读下方[当前能力与边界](#当前能力与边界)和[已知限制](#已知限制)。

## 核心能力

| 模块 | 当前实现 |
| --- | --- |
| 工作流定义 | `POST /workflows` 在单个数据库事务中创建流程、任务和依赖 |
| DAG 校验 | 拒绝空任务列表、空 `key`、重复 `key`、缺失依赖和循环依赖 |
| 手动触发 | `POST /workflows/{id}/runs` 创建一次 `manual` 运行 |
| Cron 调度 | `POST /workflows/{id}/schedules` 保存标准 5 段 Cron；每秒扫描到期配置 |
| 任务执行 | 后台 Worker 每 5 秒尝试领取 1 个就绪任务；当前仅支持 `echo` |
| 依赖推进 | 任务成功后，仅当某个下游任务的全部依赖都成功时，才将其置为 `ready` |
| 状态查询 | `GET /workflows/{id}` 查询流程定义；`GET /runs/{id}` 查询运行与各任务状态 |
| 并发控制 | 使用 PostgreSQL 行锁、`FOR UPDATE SKIP LOCKED` 和 Worker 租约字段协调多实例 |
| 健康检查 | `GET /healthz` 在 HTTP 进程存活时返回 `ok` |

## 工作架构

```text
                 ┌──────────────────────────────┐
HTTP Client ───▶ │ internal/httpapi（chi router）│
                 └──────────────┬───────────────┘
                                │
                                ▼
┌────────────────────────────────────────────────────────────┐
│ internal/store（pgxpool）                                  │
│ 工作流 / 任务 / 依赖 / 调度 / 运行 / 任务运行               │
└───────────────▲──────────────────────▲─────────────────────┘
                │                      │
     ┌──────────┴─────────┐   ┌────────┴──────────────┐
     │ scheduler（1 秒）   │   │ worker（5 秒）         │
     │ CreateDueRuns      │   │ ClaimTask → echo       │
     │ 生成 cron 运行      │   │ CompleteTask / FailTask│
     └────────────────────┘   └───────────────────────┘
                │                      │
                └──────────┬───────────┘
                           ▼
                    PostgreSQL 数据库
```

更详细的表结构、状态机、事务边界与实现评审见 [架构与实现](docs/ARCHITECTURE.md)。

## 环境要求

- Go `1.27.3`（与 [`go.mod`](go.mod) 一致）
- 可连接的 PostgreSQL 实例
- 用于首次建表的 PostgreSQL 客户端工具（如 `psql`）

> 仓库没有 Docker Compose、自动迁移程序或启动脚本；数据库与六张业务表需要手动准备。

## 快速开始

### 1. 初始化数据库

先创建空数据库，再执行唯一的初始化 SQL：

```powershell
psql "postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable" -c "CREATE DATABASE goflow;"
psql "postgres://postgres:postgres@localhost:5432/goflow?sslmode=disable" -v ON_ERROR_STOP=1 -f migrations/001_init.sql
```

连接信息请替换为你的实际 PostgreSQL 地址。`migrations/001_init.sql` 不是幂等脚本，只应对空数据库执行一次。

### 2. 配置环境变量

| 变量 | 必填 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `DATABASE_URL` | 否 | `postgres://postgres:postgres@localhost:5432/goflow?sslmode=disable` | pgx 连接串 |
| `SERVER_ADDR` | 否 | `:8080` | HTTP 监听地址；默认监听所有网卡 |

```powershell
$env:DATABASE_URL = "postgres://postgres:postgres@localhost:5432/goflow?sslmode=disable"
$env:SERVER_ADDR = "127.0.0.1:8080"
```

### 3. 启动服务

```powershell
go mod download
go run .
```

启动成功后会看到类似结构化日志：

```text
time=... level=INFO msg="http server started" addr=127.0.0.1:8080 worker_id=...
```

服务启动时会先连接并 `Ping` PostgreSQL。数据库不可用时进程直接退出，不会开始监听 HTTP。

### 4. 创建并运行第一个工作流

以下示例使用 `curl`（Windows 上请使用 `curl.exe`，或参考 [用户指南](docs/USER_GUIDE.md) 中的 PowerShell 示例）：

```bash
curl -sS http://127.0.0.1:8080/healthz

curl -sS -X POST http://127.0.0.1:8080/workflows \
  -H "Content-Type: application/json" \
  -d '{
    "name": "demo",
    "tasks": [
      {
        "key": "prepare",
        "executor": "echo",
        "config": {"message": "hello GoFlow", "delay_seconds": 1}
      },
      {
        "key": "finish",
        "depends_on": ["prepare"]
      }
    ]
  }'
```

响应返回 `workflow_id` 后，手动触发并查询运行：

```bash
curl -sS -X POST http://127.0.0.1:8080/workflows/1/runs
curl -sS http://127.0.0.1:8080/runs/1
```

工作流启动后的最初几秒内，`prepare` 会经历 `ready → running → succeeded`，`finish` 在依赖完成前保持 `waiting`，随后被解锁并在后续 Worker 轮询中执行。完整接口说明见 [API 参考](docs/API.md)，逐步操作见 [用户指南](docs/USER_GUIDE.md)。

## 执行器说明

当前[`worker.execute`](internal/worker/worker.go)只识别 `echo`：

| 配置字段 | 类型 | 默认值 | 限制 |
| --- | --- | --- | --- |
| `message` | string | `task <task_id> executed ` | 原样作为任务 `output` 保存 |
| `delay_seconds` | integer | `0` | 必须在 `0–20` 秒之间，用于模拟耗时 |

`echo` 不会执行系统命令、调用外部服务或运行动态脚本。未知执行器、非法配置和超范围延迟会把任务标记为失败。

## API 一览

| 方法与路径 | 用途 | 成功状态码 |
| --- | --- | --- |
| `GET /healthz` | 进程存活检查 | `200` |
| `POST /workflows` | 创建工作流及 DAG | `201` |
| `POST /workflows/{id}/runs` | 手动触发工作流 | `201` |
| `POST /workflows/{id}/schedules` | 创建 Cron 调度 | `201` |
| `GET /workflows/{id}` | 查询工作流定义 | `200` |
| `GET /runs/{id}` | 查询工作流运行及任务状态 | `200` |

所有 JSON 请求体最多读取 1 MiB，拒绝未知字段；错误响应格式为 `{"error":"..."}`。详细字段、状态码和示例见 [API 参考](docs/API.md)。

## 项目结构

```text
GoFlow/
├─ main.go                         # 配置、数据库连接池、HTTP / Scheduler / Worker 生命周期
├─ go.mod / go.sum                 # Go 依赖
├─ migrations/
│  └─ 001_init.sql                 # 六张核心表与两个索引
├─ internal/
│  ├─ httpapi/
│  │  ├─ httpapi.go                # 路由、写请求、健康检查
│  │  └─ query.go                  # 查询接口
│  ├─ scheduler/
│  │  └─ scheduler.go              # 每秒扫描到期 Cron
│  ├─ store/
│  │  ├─ store.go                  # DAG 校验、事务、调度、领取与任务完成 / 失败
│  │  └─ query.go                  # 工作流与运行详情查询
│  └─ worker/
│     └─ worker.go                 # 每 5 秒领取任务并执行 echo
├─ docs/                           # 用户、API、开发、架构文档
└─ .idea/                          # 当前仓库已有并被跟踪的 IDE 配置
```

## 当前能力与边界

### 调度模型

- **Cron 格式**：`robfig/cron/v3` 的 `ParseStandard`，即标准 5 段表达式（分、时、日、月、周）及库支持的标准描述符；不支持 6 段秒级表达式。
- **时区**：创建调度和推进下次时间均使用 UTC。
- **扫描频率**：调度器启动后每秒扫描，每次事务最多处理 20 条到期配置。
- **停机补偿**：若服务停机错过多次触发，恢复后只补建一次当前运行，并把下次时间推进到当前时刻之后，不会回放全部错过次数。
- **多实例调度**：到期配置通过 `FOR UPDATE SKIP LOCKED` 锁定，设计上避免多个调度器同时处理同一行。

### 执行模型

- 每个 GoFlow 进程启动一个调度器和一个 Worker。
- Worker 首次轮询要等待约 5 秒，每个轮询周期最多领取并执行一个任务；单进程稳态吞吐上限约为每 5 秒 1 个任务（不含执行耗时）。
- 多进程可并发领取不同任务，领取语句使用 `FOR UPDATE SKIP LOCKED`。
- 任务领取时写入 60 秒租约，`attempts` 加一；但当前没有租约过期回收器。
- 工作流运行状态只有 `running`、`succeeded`、`failed`；任务状态为 `ready`、`waiting`、`running`、`succeeded`、`failed`。

## 已知限制

以下问题均来自当前 `main` 源码核对；本次文档整理没有修改任何程序行为。

1. **只有 `echo` 执行器**：不能运行 Shell、HTTP、容器或其他真实任务；核心编排框架已经搭好，但执行能力仍是演示级。
2. **没有重试、死信或租约回收**：`attempts` 会累加、租约字段会写入，但领取只查询 `status = 'ready'`。Worker 崩溃、进程在任务中途退出或数据库写入失败后，任务可能永久停留在 `running`，需要人工处理。
3. **失败传播不完整**：某个任务失败后，工作流会立即标记为 `failed`；但同一运行中其他已 `ready` 的分支仍可能被 Worker 领取，等待失败依赖的下游任务则不会解锁。
4. **关闭期间失败状态可能无法落库**：[`worker.execute`](internal/worker/worker.go)在 `delay_seconds` 等待期间监听上下文取消；取消后调用 `FailTask` 仍复用已取消的 `ctx`，数据库更新可能随之中止，任务保持 `running`。
5. **部分客户端错误返回 500**：JSON 语法或未知字段错误返回 400；但无效 DAG、非法 Cron、引用不存在资源等错误通常直接返回 500，且把底层错误文本暴露给调用方。`name` 为空则不会被拒绝，而是以空字符串写入。
6. **未完成时间字段序列化为零值**：`finished_at`、`started_at` 使用 `time.Time` 搭配 `omitempty`；Go 对结构体不会因零值省略，未完成记录可能返回 `0001-01-01T00:00:00Z`。客户端应以状态字段判断，不要只依赖字段是否存在。
7. **健康检查不检查数据库**：`/healthz` 始终在 HTTP 层返回 `ok`，只代表进程能接收请求；不能作为数据库就绪探针。
8. **缺少生产安全能力**：没有认证、授权、TLS、限流、CORS、审计或请求追踪；默认 `:8080` 监听所有网卡，默认数据库口令也是开发示例值。不要直接暴露到不可信网络。
9. **交付与测试不完整**：没有自动化测试、迁移版本管理器、Docker / 部署配置、LICENSE 或根目录 `.gitignore`；`.idea/` 当前被提交到仓库。

根因分析、影响范围和建议修复顺序见 [架构与实现](docs/ARCHITECTURE.md#现状评审与改进顺序)。

## 验证记录

文档整理阶段在不改源码的前提下执行了以下检查（Windows amd64、Go `1.27.3`）：

| 检查 | 结果 |
| --- | --- |
| `go test ./...` | 5 个 Go 包全部编译成功，均输出 `[no test files]` |
| `go vet ./...` | 通过，无输出 |
| `go build -o <临时目录>/goflow-build-check.exe .` | 通过，生成约 15.7 MiB 的本地验证二进制 |
| PostgreSQL 集成测试 | 未执行；本机虽有 PostgreSQL 服务，但文档整理没有连接、创建或修改任何数据库 |

因此，编译与静态检查通过不代表 DAG 并发推进、Cron 调度、事务回滚和失败恢复已经在真实数据库上得到验证。

## 文档导航

- [用户指南](docs/USER_GUIDE.md)：数据库初始化、环境变量、完整操作示例与故障排查
- [API 参考](docs/API.md)：六个 HTTP 接口、请求响应字段、状态码与示例
- [开发指南](docs/DEVELOPMENT.md)：工具链、运行、构建、源码导览与测试建议
- [架构与实现](docs/ARCHITECTURE.md)：表结构、状态机、事务、并发控制与现状评审
- [贡献指南](CONTRIBUTING.md)：分支、文档与代码规范、提交前检查

## 许可证

仓库当前没有 `LICENSE` 文件。没有许可证不等于可以自由复制、修改或再分发；如需公开分发或商用，请先由仓库作者补充明确的许可证。
