package httpapi

import (
	"errors"
	"goflow/internal/store"
	"net/http"
)

func (a *API) getWorkflow(w http.ResponseWriter, r *http.Request) {
	workflowID, err := ParseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// 调用数据层查询工作流。
	workflow, err := a.store.GetWorkflow(
		r.Context(),
		workflowID,
	)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "workflow not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, workflow)
}

// getRun 处理 GET /runs/{id}。
func (a *API) getRun(
	w http.ResponseWriter,
	r *http.Request,
) {
	// 读取 URL 中的 {id}。
	runID, err := ParseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// 调用数据层查询运行记录和任务状态。
	run, err := a.store.GetRun(r.Context(), runID)

	// 数据库没有记录时返回 404。
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, run)
}
