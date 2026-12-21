package store

//pgx是数据库驱动和工具包
import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/robfig/cron/v3"
)

type Store struct {
	db *pgxpool.Pool
}

// TaskSpec 创建DAG时的任务定义
type TaskSpec struct {
	Key       string          `json:"key"`        //标识符
	Executor  string          `json:"executor"`   //执行器类型
	Config    json.RawMessage `json:"config"`     //任务具体配置参数
	DependsOn []string        `json:"depends_on"` //依赖列表，执行当前任务必须要完成的任务，即前提
}

// WorkflowInput 创建一个工作流的请求
type WorkflowInput struct {
	Name  string     `json:"name"`  //工作流名称
	Tasks []TaskSpec `json:"tasks"` //包含DAG图的节点
}

// ClaimedTask 成功领取的任务
type ClaimedTask struct {
	TaskRunID     int64  //任务运行的ID
	WorkflowRunID int64  //工作流实例ID，关联整个流程
	TaskID        int64  //静态任务的ID
	Executor      string //执行器类型，根据这个判断执行逻辑
	Config        []byte //反序列化为具体结构
	LeaseOwner    string //做这个任务的对象ID
}

// New 创建Store
func New(db *pgxpool.Pool) *Store {
	return &Store{db: db}
}

// CreateWorkflow input 为输入数据
func (s *Store) CreateWorkflow(ctx context.Context, input WorkflowInput) (int64, error) {
	//是否为合法的DAG
	if err := validateDAG(input.Tasks); err != nil {
		return 0, err
	}
	//开启数据库
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var workflowID int64
	//数据库操作：数据插入，防止SQL注入
	err = tx.QueryRow(ctx, `INSERT INTO workflows(name)VALUES($1) RETURNING id`, input.Name).Scan(&workflowID)
	if err != nil {
		return 0, err
	}
	taskIDs := make(map[string]int64, len(input.Tasks))
	for _, task := range input.Tasks {
		executer := task.Executor
		//检查执行器是否为空
		if executer == "" {
			executer = "echo"
		}
		config := task.Config
		//检查配置参数是否为0
		if len(config) == 0 {
			config = json.RawMessage(`{}`)
		}
		var taskID int64
		err = tx.QueryRow(ctx, `INSERT INTO workflow_tasks(workflow_id, task_key,executor,config) VALUES($1, $2, $3,$4::jsonb) RETURNING id`, workflowID, task.Key, executer, string(config)).Scan(&taskID)
		if err != nil {
			return 0, err
		}
		taskIDs[task.Key] = taskID
	}
	for _, task := range input.Tasks {
		for _, dependency := range task.DependsOn {
			_, err = tx.Exec(ctx, `INSERT INTO task_dependencies(task_id,depends_on_task_id)VALUES ($1,$2)`, taskIDs[task.Key], taskIDs[dependency])
			if err != nil {
				return 0, err
			}
		}
	}
	return workflowID, tx.Commit(ctx) //保存
}

// 检测任务key不重复且依赖存在，检测循环依赖
func validateDAG(tasks []TaskSpec) error {
	if len(tasks) == 0 {
		return errors.New("至少存在一条输入")
	}
	//按照大小创建键值对
	byKey := make(map[string]TaskSpec, len(tasks))
	for _, task := range tasks {
		//key存在
		if task.Key == "" {
			return errors.New("key不能为空")
		}
		//key是否重复存在
		if _, exists := byKey[task.Key]; exists {
			return fmt.Errorf("duplicate task key %q", task.Key)
		}
		byKey[task.Key] = task
	}
	//检测任务依赖性
	for _, task := range tasks {
		for _, dependency := range task.DependsOn {
			if _, exists := byKey[dependency]; !exists {
				return fmt.Errorf("task %q depends on missing task %q", task.Key, dependency)
			}
		}
	}
	state := make(map[string]uint8)
	var visit func(string) error
	//dfs检测循环依赖
	visit = func(key string) error {
		switch state[key] {
		case 1:
			return fmt.Errorf("cycle detected at task %q", key)
		case 2:
			return nil
		}
		state[key] = 1
		for _, dependency := range byKey[key].DependsOn {
			if err := visit(dependency); err != nil {
				return err
			}
		}
		state[key] = 2
		return nil
	}
	//进入dfs
	for key := range byKey {
		if err := visit(key); err != nil {
			return err
		}
	}
	return nil
}

// 创建工作流和任务运行记录
func startRunTx(ctx context.Context, tx pgx.Tx, workflowID int64, triggerType string) (int64, error) {
	var runID int64
	err := tx.QueryRow(ctx, `
		INSERT INTO workflow_runs(workflow_id, trigger_type)
		VALUES ($1, $2)
		RETURNING id
	`, workflowID, triggerType).Scan(&runID)
	if err != nil {
		return 0, err
	}
	// 使用一条 SQL 语句，从 workflow_tasks 表中查出该工作流的所有任务
	// 并为每个任务在 task_runs 表中插入一条运行记录
	// 核心逻辑：通过 CASE WHEN 判断任务是否有依赖
	// - 如果 task_dependencies 表中存在该任务的依赖记录 → 状态为 'waiting'
	// - 如果不存在依赖记录 → 状态为 'ready'
	//
	// 这种写法比在 Go 代码里循环查询更高效，只需要一次数据库交互
	tag, err := tx.Exec(ctx, `INSERT INTO task_runs(workflow_run_id,task_id,status) SELECT $1,t.id,CASE  WHEN EXISTS(SELECT 1 FROM  task_dependencies d WHERE d.task_id=t.id) THEN 'waiting' ELSE 'ready' END FROM workflow_tasks t 
                                                                                                                                                                                WHERE t.workflow_id=$2`, runID, workflowID)
	if err != nil {
		return 0, err
	}
	//检查插入是否有效。插入行数为0则无效
	if tag.RowsAffected() == 0 {
		return 0, fmt.Errorf("workflow %d has no tasks", workflowID)
	}
	return runID, nil
}

// StartRun 触发工作流
func (s *Store) StartRun(ctx context.Context, workflowID int64, triggerType string) (int64, error) {
	//开启数据库
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	runID, err := startRunTx(ctx, tx, workflowID, triggerType)
	if err != nil {
		return 0, err
	}
	return runID, tx.Commit(ctx)
}

// CreateSchedule 校验时间合法性，计算下一次执行时间
func (s *Store) CreateSchedule(ctx context.Context, workflowID int64, expression string) (time.Time, error) {
	schedule, err := cron.ParseStandard(expression)
	if err != nil {
		return time.Time{}, err
	}
	//计算下次执行的时间
	next := schedule.Next(time.Now().UTC())
	_, err = s.db.Exec(ctx, `
		INSERT INTO schedules(workflow_id, cron_expr, next_run_at)
		VALUES ($1, $2, $3)
	`, workflowID, expression, next)
	if err != nil {
		return time.Time{}, err
	}
	return next, nil
}

// CreateDueRuns 扫描到期的 Cron 配置并创建运行记录。
// 使用 FOR UPDATE SKIP LOCKED 防止多个调度器重复处理同一条配置
func (s *Store) CreateDueRuns(ctx context.Context, now time.Time) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `
		SELECT id, workflow_id, cron_expr
		FROM schedules
		WHERE enabled = TRUE
		  AND next_run_at <= $1
		ORDER BY next_run_at
		FOR UPDATE SKIP LOCKED
		LIMIT 20
	`, now)
	if err != nil {
		return err
	}
	type dueSchedule struct {
		ID         int64  //标识符
		Workflow   int64  //所绑定的工作流ID
		Expression string //下一次执行的时间
	}
	var due []dueSchedule
	for rows.Next() {
		var item dueSchedule
		//添加到结构体的对应字段里
		if err := rows.Scan(&item.ID, &item.Workflow, &item.Expression); err != nil {
			return err
		}
		due = append(due, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, item := range due {
		schedule, err := cron.ParseStandard(item.Expression)
		if err != nil {
			return err
		}
		if _, err := startRunTx(ctx, tx, item.Workflow, "cron"); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE schedules SET next_run_at = $1 WHERE id = $2`, schedule.Next(now), item.ID)
		if err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ClaimTask 拿不同的任务
func (s *Store) ClaimTask(ctx context.Context, workerID string) (*ClaimedTask, error) {
	var task ClaimedTask
	err := s.db.QueryRow(ctx, `
		WITH picked AS (
			SELECT
				tr.id AS task_run_id,
				tr.workflow_run_id,
				tr.task_id,
				t.executor,
				t.config
			FROM task_runs tr
			JOIN workflow_tasks t ON t.id = tr.task_id
			WHERE tr.status = 'ready'
			  AND tr.available_at <= now()
			ORDER BY tr.available_at
			FOR UPDATE OF tr SKIP LOCKED
			LIMIT 1
		)
		UPDATE task_runs tr
		SET
			status = 'running',
			lease_owner = $1,
			lease_expires_at = now() + interval '60 seconds',
			attempts = attempts + 1,
			started_at = COALESCE(tr.started_at, now())
		FROM picked p
		WHERE tr.id = p.task_run_id
		RETURNING
			tr.id,
			p.workflow_run_id,
			p.task_id,
			p.executor,
			p.config
	`, workerID).Scan(
		&task.TaskRunID,
		&task.WorkflowRunID,
		&task.TaskID,
		&task.Executor,
		&task.Config,
	)
	//errors.Is：Go 标准库的错误比较函数
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	task.LeaseOwner = workerID
	return &task, nil
}

// CompleteTask 将任务标记为成功，并解锁接下来的任务
func (s *Store) CompleteTask(ctx context.Context, task ClaimedTask, output string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	//标记当前任务为成功
	tag, err := tx.Exec(ctx, `
		UPDATE task_runs
		SET
			status = 'succeeded',
			output = $2,
			finished_at = now(),
			lease_owner = NULL,
			lease_expires_at = NULL
		WHERE id = $1
		  AND status = 'running'
		  AND lease_owner = $3
	`, task.TaskRunID, output, task.LeaseOwner)

	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("task run %d is no longer owned by worker", task.TaskRunID)
	}
	//如果任务的前置已经完成就ready
	_, err = tx.Exec(ctx, `
		UPDATE task_runs child
		SET
			status = 'ready',
			available_at = now()
		WHERE child.workflow_run_id = $1
		  AND child.status = 'waiting'
		  AND EXISTS (
			  SELECT 1
			  FROM task_dependencies d
			  WHERE d.task_id = child.task_id
		  )
		  AND (
			  SELECT count(*)
			  FROM task_dependencies d
			  WHERE d.task_id = child.task_id
		  ) = (
			  SELECT count(*)
			  FROM task_dependencies d
			  JOIN task_runs dependency_run
				ON dependency_run.workflow_run_id = child.workflow_run_id
			   AND dependency_run.task_id = d.depends_on_task_id
			  WHERE d.task_id = child.task_id
				AND dependency_run.status = 'succeeded'
		  )
	`, task.WorkflowRunID)
	if err != nil {
		return err
	}
	//检查整个工作流是否完成
	_, err = tx.Exec(ctx, `
		UPDATE workflow_runs wr
		SET
			status = 'succeeded',
			finished_at = now()
		WHERE wr.id = $1
		  AND NOT EXISTS (
			  SELECT 1
			  FROM task_runs tr
			  WHERE tr.workflow_run_id = wr.id
				AND tr.status <> 'succeeded'
		  )
	`, task.WorkflowRunID)
	if err != nil {
		return err
	}

	return tx.Commit(ctx)
}
func (s *Store) FailTask(ctx context.Context, task ClaimedTask, taskError error) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE task_runs
		SET
			status = 'failed',
			error_message = $2,
			finished_at = now(),
			lease_owner = NULL,
			lease_expires_at = NULL
		WHERE id = $1
		  AND status = 'running'
		  AND lease_owner = $3
	`, task.TaskRunID, taskError, task.LeaseOwner)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("task run %d is no longer owned by worker", task.TaskRunID)
	}
	_, err = tx.Exec(ctx, `
		UPDATE workflow_runs
		SET status = 'failed', finished_at = now()
		WHERE id = $1
	`, task.WorkflowRunID)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}
