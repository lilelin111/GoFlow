package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

var ErrNotFound = errors.New("resource not found")

// WorkflowTaskDetail 查询单个任务定义
type WorkflowTaskDetail struct {
	ID        int64           `json:"id"`
	Key       string          `json:"key"`
	Executor  string          `json:"executor"`
	Config    json.RawMessage `json:"config"`
	DependsOn []string        `json:"depends_on"`
}

// WorkflowDetail 是 GET /workflows/{id} 的返回结构。
type WorkflowDetail struct {
	ID        int64                `json:"id"`
	Name      string               `json:"name"`
	CreatedAt time.Time            `json:"created_at"`
	Tasks     []WorkflowTaskDetail `json:"tasks"`
}

// TaskRunDetail 表示某次工作流运行中一个任务的实际状态。
type TaskRunDetail struct {
	ID           int64     `json:"id"`
	TaskID       int64     `json:"task_id"`
	TaskKey      string    `json:"task_key"`
	Status       string    `json:"status"`
	Attempts     int32     `json:"attempts"`
	Output       *string   `json:"output,omitempty"`
	ErrorMessage *string   `json:"error_message,omitempty"`
	StartedAt    time.Time `json:"started_at,omitempty"`
	FinishedAt   time.Time `json:"finished_at,omitempty"`
}

// RunDetail 是 GET /runs/{id} 的返回结构
type RunDetail struct {
	ID          int64           `json:"id"`
	WorkflowID  int64           `json:"workflow_id"`
	TriggerType string          `json:"trigger_type"`
	Status      string          `json:"status"`
	CreatedAt   time.Time       `json:"created_at"`
	FinishedAt  time.Time       `json:"finished_at,omitempty"`
	Tasks       []TaskRunDetail `json:"tasks"`
}

// GetWorkflow 按照工作流ID查询定义，任务和DAG依赖
func (s *Store) GetWorkflow(ctx context.Context, workflowID int64) (*WorkflowDetail, error) {
	workflow := &WorkflowDetail{
		Tasks: make([]WorkflowTaskDetail, 0),
	}
	// GetWorkflow 中查询工作流主记录。
	// name 字段只存在于 workflows 表。
	err := s.db.QueryRow(ctx, `
	SELECT id, name, created_at
	FROM workflows
	WHERE id = $1
`, workflowID).Scan(
		&workflow.ID,
		&workflow.Name,
		&workflow.CreatedAt,
	)

	// pgx.ErrNoRows 表示 SQL 执行成功，但没有 id=workflowID 的记录。
	// 这时应转为业务层 ErrNotFound，让 HTTP 返回 404。
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	//查询工作流的任务
	rows, err := s.db.Query(ctx,
		`SELECT id, task_key, 
       executor, config ::text
		FROM workflow_tasks                      
        WHERE workflow_id = $1 
        ORDER BY id`,
		workflowID)
	if err != nil {
		return nil, err
	}
	//记录切片ID位置
	indexByID := make(map[int64]int)
	for rows.Next() {
		var task WorkflowTaskDetail
		var config string
		if err := rows.Scan(&task.ID, &task.Key, &task.Executor, &config); err != nil {
			rows.Close()
			return nil, err
		}
		task.Config = json.RawMessage(config)
		task.DependsOn = make([]string, 0)
		indexByID[task.ID] = len(workflow.Tasks)
		workflow.Tasks = append(workflow.Tasks, task)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	// 查询各任务的依赖名称。
	dependencyRows, err := s.db.Query(ctx, `
		SELECT d.task_id, parent.task_key
		FROM task_dependencies d
		JOIN workflow_tasks child ON child.id = d.task_id
		JOIN workflow_tasks parent ON parent.id = d.depends_on_task_id
		WHERE child.workflow_id = $1
		ORDER BY d.task_id, parent.task_key
	`, workflowID)
	if err != nil {
		return nil, err
	}
	defer dependencyRows.Close()
	for dependencyRows.Next() {
		var taskID int64
		var dependencyKey string
		if err := dependencyRows.Scan(&taskID, &dependencyKey); err != nil {

			return nil, err
		}
		//填入依赖
		index, exists := indexByID[taskID]
		if exists {
			workflow.Tasks[index].DependsOn = append(workflow.Tasks[index].DependsOn, dependencyKey)
		}
	}
	if err := dependencyRows.Err(); err != nil {
		return nil, err
	}
	return workflow, nil
}

// GetRun 按运行 ID 查询工作流状态和所有任务执行状态。
func (s *Store) GetRun(ctx context.Context, runID int64) (*RunDetail, error) {
	run := &RunDetail{
		Tasks: make([]TaskRunDetail, 0),
	}
	// finished_at 在运行期间为 NULL，所以使用 sql.NullTime。
	var finishedAt sql.NullTime

	err := s.db.QueryRow(ctx, `
	SELECT
		id,
		workflow_id,
		trigger_type,
		status,
		created_at,
		finished_at
	FROM workflow_runs
	WHERE id = $1
`, runID).Scan(
		&run.ID,
		&run.WorkflowID,
		&run.TriggerType,
		&run.Status,
		&run.CreatedAt,
		&finishedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if finishedAt.Valid {
		value := finishedAt.Time
		run.FinishedAt = value
	}
	// 查询该运行下的全部任务状态。
	rows, err := s.db.Query(ctx, `
		SELECT
			tr.id,
			tr.task_id,
			wt.task_key,
			tr.status,
			tr.attempts,
			tr.output,
			tr.error_message,
			tr.started_at,
			tr.finished_at
		FROM task_runs tr
		JOIN workflow_tasks wt ON wt.id = tr.task_id
		WHERE tr.workflow_run_id = $1
		ORDER BY tr.id
	`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		// 这些字段在数据库中允许为 NULL，先扫描到可空类型。
		var task TaskRunDetail
		var output sql.NullString
		var errorMessage sql.NullString
		var startedAt sql.NullTime
		var taskFinishedAt sql.NullTime

		if err1 := rows.Scan(
			&task.ID,
			&task.TaskID,
			&task.TaskKey,
			&task.Status,
			&task.Attempts,
			&output,
			&errorMessage,
			&startedAt,
			&taskFinishedAt,
		); err1 != nil {
			return nil, err1
		}
		// 只有数据库值有效时才转换成 JSON 指针字段。
		if output.Valid {
			value := output.String
			task.Output = new(value)
		}
		if errorMessage.Valid {
			value1 := errorMessage.String
			task.ErrorMessage = new(value1)
		}
		if startedAt.Valid {
			value2 := startedAt.Time
			task.StartedAt = value2
		}
		if taskFinishedAt.Valid {
			value3 := taskFinishedAt.Time
			task.FinishedAt = value3
		}
		run.Tasks = append(run.Tasks, task)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return run, nil
}
