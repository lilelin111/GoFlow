-- 文件路径: C:\Users\27128\Desktop\GoFlow\migrations\001_init.sql
-- 文件含义: 创建任务编排系统需要的六张核心表。
-- 注意: 这个文件已经存在，不需要重写；新数据库首次初始化时执行。

-- 工作流定义表。
CREATE TABLE workflows (
                           id BIGSERIAL PRIMARY KEY,
                           name TEXT NOT NULL,
                           created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 工作流中的任务定义表。
-- task_key 是创建 DAG 时使用的任务标识。
-- executor 决定 Worker 用哪个执行器执行任务。
-- config 保存执行器需要的 JSON 参数。
CREATE TABLE workflow_tasks (
                                id BIGSERIAL PRIMARY KEY,
                                workflow_id BIGINT NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
                                task_key TEXT NOT NULL,
                                executor TEXT NOT NULL DEFAULT 'echo',
                                config JSONB NOT NULL DEFAULT '{}'::jsonb,
                                UNIQUE (workflow_id, task_key)
);

-- DAG 依赖表。
-- 一行表示 task_id 必须等待 depends_on_task_id 成功后才能执行。
CREATE TABLE task_dependencies (
                                   task_id BIGINT NOT NULL REFERENCES workflow_tasks(id) ON DELETE CASCADE,
                                   depends_on_task_id BIGINT NOT NULL REFERENCES workflow_tasks(id) ON DELETE CASCADE,
                                   PRIMARY KEY (task_id, depends_on_task_id),
                                   CHECK (task_id <> depends_on_task_id)
);

-- Cron 调度配置表。
-- next_run_at 表示下一次应该触发工作流的时间。
CREATE TABLE schedules (
                           id BIGSERIAL PRIMARY KEY,
                           workflow_id BIGINT NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
                           cron_expr TEXT NOT NULL,
                           next_run_at TIMESTAMPTZ NOT NULL,
                           enabled BOOLEAN NOT NULL DEFAULT TRUE,
                           created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 每次工作流运行对应一行。
-- trigger_type 表示 manual 或 cron 等触发来源。
CREATE TABLE workflow_runs (
                               id BIGSERIAL PRIMARY KEY,
                               workflow_id BIGINT NOT NULL REFERENCES workflows(id),
                               trigger_type TEXT NOT NULL,
                               status TEXT NOT NULL DEFAULT 'running',
                               created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
                               finished_at TIMESTAMPTZ
);

-- 每次任务执行对应一行。
-- status 用于表示 ready、waiting、running、succeeded、failed。
-- lease_owner 和 lease_expires_at 用于 Worker 租约控制。
CREATE TABLE task_runs (
                           id BIGSERIAL PRIMARY KEY,
                           workflow_run_id BIGINT NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
                           task_id BIGINT NOT NULL REFERENCES workflow_tasks(id),
                           status TEXT NOT NULL,
                           attempts INT NOT NULL DEFAULT 0,
                           available_at TIMESTAMPTZ NOT NULL DEFAULT now(),
                           lease_owner TEXT,
                           lease_expires_at TIMESTAMPTZ,
                           started_at TIMESTAMPTZ,
                           finished_at TIMESTAMPTZ,
                           output TEXT,
                           error_message TEXT,
                           UNIQUE (workflow_run_id, task_id)
);

-- Worker 查询 ready 任务时使用的索引。
CREATE INDEX task_runs_ready_idx
    ON task_runs (status, available_at);

-- Scheduler 查询到期 Cron 时使用的索引。
CREATE INDEX schedules_due_idx
    ON schedules (next_run_at)
    WHERE enabled = TRUE;