package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/musey168/museloop/internal/store"
)

// projectListResponse 是项目列表响应体：始终给数组，空列表为 []。
type projectListResponse struct {
	Projects []store.ProjectSummary `json:"projects"`
}

// projectBrake 用真实账本给出某项目的刹车状态；未接刹车或评估失败按未刹车处理。
func (e *Engine) projectBrake(ctx context.Context, p store.Project) (bool, string) {
	if e.brake == nil {
		return false, ""
	}
	st, err := e.brake.ProjectState(ctx, p)
	if err != nil {
		return false, ""
	}
	return st.Braked, st.Reason
}

// handleProjectList 处理 GET /api/v1/projects；?include_archived=1 时连归档项目一起列。
func (e *Engine) handleProjectList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		WriteJSON(w, http.StatusMethodNotAllowed, errorResponse{errorDetail{
			Code:    "method_not_allowed",
			Message: "项目列表只支持 GET，收到 " + r.Method,
			Next:    "改用 GET /api/v1/projects",
		}})
		return
	}
	if e.st == nil {
		WriteError(w, NewAPIError(CatUnavailable, "engine_unavailable",
			"状态库尚未就绪，暂时查不到项目", "先运行 musey serve 启动引擎"))
		return
	}
	includeArchived := isTruthy(r.URL.Query().Get("include_archived"))
	sums, err := e.st.ListProjects(r.Context(), includeArchived)
	if err != nil {
		WriteError(w, err)
		return
	}
	for i := range sums {
		sums[i].Braked, sums[i].BrakeReason = e.projectBrake(r.Context(), sums[i].Project)
	}
	WriteJSON(w, http.StatusOK, projectListResponse{Projects: sums})
}

// handleProjectRoute 分发 /api/v1/projects/{id}[/archive]。
func (e *Engine) handleProjectRoute(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/projects/")
	id, action, _ := strings.Cut(rest, "/")
	if id == "" {
		WriteError(w, NewAPIError(CatNotFound, "not_found",
			"缺少项目标识", "请求 GET /api/v1/projects/{项目标识}"))
		return
	}
	switch action {
	case "":
		e.handleProjectDetail(w, r, id)
	case "archive":
		e.handleProjectArchive(w, r, id)
	default:
		WriteError(w, NewAPIError(CatNotFound, "not_found",
			"接口不存在："+r.URL.Path, "项目接口只有 详情 / archive"))
	}
}

// handleProjectDetail 处理 GET /api/v1/projects/{id}。
func (e *Engine) handleProjectDetail(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		WriteJSON(w, http.StatusMethodNotAllowed, errorResponse{errorDetail{
			Code:    "method_not_allowed",
			Message: "项目详情只支持 GET，收到 " + r.Method,
			Next:    "改用 GET /api/v1/projects/{项目标识}",
		}})
		return
	}
	if e.st == nil {
		WriteError(w, NewAPIError(CatUnavailable, "engine_unavailable",
			"状态库尚未就绪，暂时查不到项目", "先运行 musey serve 启动引擎"))
		return
	}
	e.writeProjectSummary(w, r, id)
}

// handleProjectArchive 处理 POST /api/v1/projects/{id}/archive：只归档不删，历史保留。
func (e *Engine) handleProjectArchive(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		WriteJSON(w, http.StatusMethodNotAllowed, errorResponse{errorDetail{
			Code:    "method_not_allowed",
			Message: "归档只支持 POST，收到 " + r.Method,
			Next:    "改用 POST /api/v1/projects/{项目标识}/archive",
		}})
		return
	}
	if e.st == nil {
		WriteError(w, NewAPIError(CatUnavailable, "engine_unavailable",
			"状态库尚未就绪，暂时无法归档", "先运行 musey serve 启动引擎"))
		return
	}
	if err := e.st.ArchiveProject(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrProjectNotFound) {
			WriteError(w, NewAPIError(CatNotFound, "project_not_found",
				"项目不存在："+id, "先运行 musey project list 查看现有项目标识"))
			return
		}
		WriteError(w, err)
		return
	}
	e.writeProjectSummary(w, r, id)
}

// writeProjectSummary 写出单个项目，字段与列表项完全一致（同一 store.ProjectSummary），
// 命令行 --json 与界面因此只需解析一种形状。
func (e *Engine) writeProjectSummary(w http.ResponseWriter, r *http.Request, id string) {
	sums, err := e.st.ListProjects(r.Context(), true)
	if err != nil {
		WriteError(w, err)
		return
	}
	for _, sum := range sums {
		if sum.ID == id {
			sum.Braked, sum.BrakeReason = e.projectBrake(r.Context(), sum.Project)
			WriteJSON(w, http.StatusOK, sum)
			return
		}
	}
	WriteError(w, NewAPIError(CatNotFound, "project_not_found",
		"项目不存在："+id, "先运行 musey project list 查看现有项目标识"))
}

// isTruthy 接受 1/true/yes 视为真。
func isTruthy(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes":
		return true
	}
	return false
}
