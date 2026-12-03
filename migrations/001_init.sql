-- 文件路径: goflow/migrations/001_init.sql
-- 文件含义: 工作流、任务、依赖、调度、运行记录和任务执行记录的表结构。
-- 执行方式: psql "$DATABASE_URL" -f migrations/001_init.sql

CREATE TABLE workflows (
                           id BIGSERIAL PRIMARY KEY,
                           name TEXT NOT NULL,
                           created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE workflow_tasks (
                                id BIGSERIAL PRIMARY KEY,
                                workflow_id BIGINT NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
                                task_key TEXT NOT NULL,
                                executor TEXT NOT NULL DEFAULT 'echo',
                                config JSONB NOT NULL DEFAULT '{}'::jsonb,
                                UNIQUE (workflow_id, task_key)
);

CREATE TABLE task_dependencies (
                                   task_id BIGINT NOT NULL REFERENCES workflow_tasks(id) ON DELETE CASCADE,
                                   depends_on_task_id BIGINT NOT NULL REFERENCES workflow_tasks(id) ON DELETE CASCADE,
                                   PRIMARY KEY (task_id, depends_on_task_id),
                                   CHECK (task_id <> depends_on_task_id)
);

CREATE TABLE schedules (
                           id BIGSERIAL PRIMARY KEY,
                           workflow_id BIGINT NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
                           cron_expr TEXT NOT NULL,
                           next_run_at TIMESTAMPTZ NOT NULL,
                           enabled BOOLEAN NOT NULL DEFAULT TRUE,
                           created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE workflow_runs (
                               id BIGSERIAL PRIMARY KEY,
                               workflow_id BIGINT NOT NULL REFERENCES workflows(id),
                               trigger_type TEXT NOT NULL,
                               status TEXT NOT NULL DEFAULT 'running',
                               created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
                               finished_at TIMESTAMPTZ
);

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

CREATE INDEX task_runs_ready_idx
    ON task_runs (status, available_at);

CREATE INDEX schedules_due_idx
    ON schedules (next_run_at)
    WHERE enabled = TRUE;