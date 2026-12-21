package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"goflow/internal/store"
	"log/slog"
	"time"
)

type Worker struct {
	store  *store.Store
	id     string
	logger *slog.Logger
}

func New(datastore *store.Store, id string, logger *slog.Logger) *Worker {
	return &Worker{
		store:  datastore,
		id:     id,
		logger: logger,
	}
}

// Run 领取任务，直到上下文取消
func (w *Worker) Run(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.claimAndExecute(ctx)
		}
	}
}

// 根据任务配置出执行结果可能是错误返回
func (w *Worker) execute(ctx context.Context, task store.ClaimedTask) (string, error) {
	switch task.Executor {
	case "echo":
		var config struct {
			Message      string `json:"message"`
			DelaySeconds int    `json:"delay_seconds"`
		}
		if len(task.Config) > 0 {
			if err := json.Unmarshal(task.Config, &config); err != nil {
				return "", fmt.Errorf("parse task config:%w", err)
			}
		}
		if config.DelaySeconds < 0 || config.DelaySeconds > 20 {
			return "", fmt.Errorf("delay_seconds must be between 0 and 20")
		}
		if config.DelaySeconds > 0 {
			timer := time.NewTimer(time.Duration(config.DelaySeconds) * time.Second)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-timer.C:
			}
		}
		if config.Message == "" {
			config.Message = fmt.Sprintf("task %d executed ", task.TaskID)
		}
		return config.Message, nil
	default:
		return "", fmt.Errorf("unknown  executor:%q", task.Executor)
	}
}

// 领取任务，成功后接触之后任务对它的依赖
func (w *Worker) claimAndExecute(ctx context.Context) {
	task, err := w.store.ClaimTask(ctx, w.id)
	if err != nil {
		w.logger.Error("claim task failed", "worker_id", w.id, "error", err)
		return
	}
	if task == nil {
		return
	}
	output, executeErr := w.execute(ctx, *task)

	if executeErr != nil {
		w.logger.Error("execute task failed", "task_run_id", task.TaskRunID, "error", executeErr)
		if err1 := w.store.FailTask(ctx, *task, executeErr); err != nil {
			w.logger.Error("fail task", "task_run_id", task.TaskRunID, "error", err1)
		}
		return
	}
	if err2 := w.store.CompleteTask(ctx, *task, output); err2 != nil {
		w.logger.Error("complete task failed", "task_run_id", task.TaskRunID, "error", err2)
		return
	}
	w.logger.Info("task completed successfully", "task_run_id", task.TaskRunID, "workflow_run_id", task.WorkflowRunID, "worker_id", w.id)
}
