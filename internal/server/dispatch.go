package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/musey168/museloop/internal/repo"
	"github.com/musey168/museloop/internal/scheduler"
	"github.com/musey168/museloop/internal/store"
)

// Dispatcher 是引擎执行一次手动派工的能力，由组合根注入 scheduler.Dispatch。
// dryRun=true 只返回计划、不产生副作用；false 真派一张并返回产出。
type Dispatcher func(ctx context.Context, issueID string, dryRun bool) (scheduler.DispatchReport, error)

// SetDispatcher 注入派工能力（serve 启动时调用）；未注入时派工接口返回 503。
func (e *Engine) SetDispatcher(d Dispatcher) { e.disp = d }

// dispatchRequest 是派工请求体：dry_run=true 时只演练。
type dispatchRequest struct {
	DryRun bool `json:"dry_run"`
}

// handleIssueDispatch 处理 POST /api/v1/issues/{id}/dispatch。
// 支持 ?dry_run=1 / ?dry_run=true 或请求体 {"dry_run":true}；真派工同步跑到该票跑完再返回。
func (e *Engine) handleIssueDispatch(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		WriteJSON(w, http.StatusMethodNotAllowed, errorResponse{errorDetail{
			Code:    "method_not_allowed",
			Message: "派工只支持 POST，收到 " + r.Method,
			Next:    "改用 POST /api/v1/issues/{工单号}/dispatch",
		}})
		return
	}
	if e.disp == nil {
		WriteError(w, NewAPIError(CatUnavailable, "dispatch_unavailable",
			"引擎未接入派工能力，暂时无法派工",
			"用 musey serve 启动引擎（已配置 repos 与凭据）后再派工"))
		return
	}

	dryRun := false
	if v := r.URL.Query().Get("dry_run"); v != "" {
		dryRun = v == "1" || strings.EqualFold(v, "true")
	}
	var req dispatchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		WriteError(w, NewAPIError(CatBadRequest, "bad_request",
			"派工请求体不是合法 JSON："+err.Error(),
			`请求体可留空，或传 {"dry_run":true}`))
		return
	}
	if req.DryRun {
		dryRun = true
	}

	report, err := e.disp(r.Context(), id, dryRun)
	if err != nil {
		writeDispatchError(w, id, err)
		return
	}
	WriteJSON(w, http.StatusOK, report)
}

// writeDispatchError 把派工错误映射成带指引的接口错误（区分不存在 / 已被认领 / 仓库定位不上）。
func writeDispatchError(w http.ResponseWriter, id string, err error) {
	var conflict *store.ClaimConflict
	var notLocated *repo.NotLocatedError
	var braked *scheduler.BrakeBlockedError
	var capacity *scheduler.AdmissionBlockedError
	switch {
	case errors.As(err, &capacity):
		WriteError(w, NewAPIError(CatTooManyRequests, "dispatch_capacity",
			"工单 "+id+" 暂不能派工："+capacity.Error(),
			"等自动派工释放槽位或资源恢复后重试；也可用 musey status 查看当前状态"))
	case errors.As(err, &braked):
		WriteError(w, NewAPIError(CatTooManyRequests, "cost_braked",
			"工单 "+id+" 派工被成本刹车拦下："+braked.Reason,
			"调高项目/全局预算或单票上限，或等下一个 UTC 结算窗口再派"))
	case errors.Is(err, store.ErrIssueNotFound):
		WriteError(w, NewAPIError(CatNotFound, "issue_not_found",
			"工单不存在："+id, "先运行 musey issue list 查看现有工单号"))
	case errors.As(err, &conflict):
		holder := conflict.Holder
		if holder == "" {
			holder = "他人"
		}
		WriteError(w, NewAPIError(CatConflict, "issue_already_claimed",
			"工单 "+id+" 已被 "+holder+" 认领，无法重复派工",
			"等租约到期，或先 musey issue release "+id))
	case errors.As(err, &notLocated):
		WriteError(w, NewAPIError(CatUnprocessable, "repo_not_located",
			notLocated.Error(), "在 museloop.yaml 的 repos: 里加一条指向该仓库的节点 checkout"))
	default:
		WriteError(w, NewAPIError(CatInternal, "dispatch_failed",
			"派工未成功："+err.Error(), "查看引擎日志；若票已置失败，用 musey issue show "+id+" 回查失败原因"))
	}
}
