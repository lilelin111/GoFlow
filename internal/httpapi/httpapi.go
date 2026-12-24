package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"goflow/internal/store"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
)

type WorkflowStore interface {
	CreateWorkflow(ctx context.Context, input store.WorkflowInput) (int64, error)
	StartRun(ctx context.Context, workflowID int64, triggerType string) (int64, error)
	CreateSchedule(ctx context.Context, workflowID int64, expression string) (time.Time, error)
	GetWorkflow(ctx context.Context, workflowID int64) (*store.WorkflowDetail, error)
	GetRun(ctx context.Context, runID int64) (*store.RunDetail, error)
}

var _ WorkflowStore = (*store.Store)(nil)

type API struct {
	store WorkflowStore
}

func New(datastore WorkflowStore) *API {
	return &API{store: datastore}
}
func (a *API) Routes() http.Handler {
	router := chi.NewRouter()

	router.Post("/workflows", a.createWorkflow)
	router.Post("/workflows/{id}/runs", a.manualRun)
	router.Post("/workflows/{id}/schedules", a.createSchedule)

	// GET 查询路由缺失时，请求会返回 chi 默认的 404 page not found。
	router.Get("/workflows/{id}", a.getWorkflow)
	router.Get("/runs/{id}", a.getRun)

	router.Get("/healthz", a.health)

	return router
}
func writeJSON(w http.ResponseWriter, statusCode int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(value)

}
func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{
		"error": message,
	})

}
func decodeJSON(r *http.Request, destination any) error {
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20)) //1MB
	decoder.DisallowUnknownFields()                           //拒绝未定义字符
	return decoder.Decode(destination)                        //读取JSON数据填充到Go里面

}

// 解析请求并创建工作流
func (a *API) createWorkflow(w http.ResponseWriter, r *http.Request) {
	var input store.WorkflowInput
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	workflowID, err := a.store.CreateWorkflow(r.Context(), input)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"workflow_id": workflowID,
	})
}
func ParseID(r *http.Request, name string) (int64, error) {
	raw := chi.URLParam(r, name)
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid %s %s", name, raw)
	}
	return id, nil
}
func (a *API) manualRun(w http.ResponseWriter, r *http.Request) {
	workflowID, err := ParseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	runID, err := a.store.StartRun(r.Context(), workflowID, "manual")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"workflow_id": workflowID,
		"run_id":      runID,
		"trigger":     "manual",
	})
}
func (a *API) createSchedule(w http.ResponseWriter, r *http.Request) {
	workflowID, err := ParseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var input struct {
		Cron string `json:"cron"`
	}
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	next, err := a.store.CreateSchedule(r.Context(), workflowID, input.Cron)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"workflow_id": workflowID,
		"cron":        input.Cron,
		"next_run_at": next,
	})
}
func (a *API) health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}
