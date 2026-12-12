package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/musey168/museloop/internal/store"
)

// inboxListResponse 是收件箱列表响应体：始终给数组，空列表为 []。
type inboxListResponse struct {
	Inbox []store.InboxItem `json:"inbox"`
}

// handleInboxList 处理 GET /api/v1/inbox，支持 ?state=（pending/approved/rejected/rerun，空=全部）。
func (e *Engine) handleInboxList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		WriteJSON(w, http.StatusMethodNotAllowed, errorResponse{errorDetail{
			Code:    "method_not_allowed",
			Message: "收件箱列表只支持 GET，收到 " + r.Method,
			Next:    "改用 GET /api/v1/inbox",
		}})
		return
	}
	if e.st == nil {
		WriteError(w, NewAPIError(CatUnavailable, "engine_unavailable",
			"状态库尚未就绪，暂时查不到待确认收件箱", "先运行 musey serve 启动引擎"))
		return
	}
	items, err := e.st.ListInbox(r.Context(), r.URL.Query().Get("state"))
	if err != nil {
		WriteError(w, NewAPIError(CatBadRequest, "bad_request",
			err.Error(), "state 可用 pending / approved / rejected / rerun，留空列全部"))
		return
	}
	WriteJSON(w, http.StatusOK, inboxListResponse{Inbox: items})
}

// inboxDecideRequest 是答复请求体（docs/规格-接口.md）：decision 必填，note 是给人的说明。
type inboxDecideRequest struct {
	Decision string `json:"decision"`
	Note     string `json:"note"`
}

// handleInboxRoute 分发 /api/v1/inbox/{id}/decide。
func (e *Engine) handleInboxRoute(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/inbox/")
	id, action, _ := strings.Cut(rest, "/")
	if id == "" || action != "decide" {
		WriteError(w, NewAPIError(CatNotFound, "not_found",
			"接口不存在："+r.URL.Path,
			"答复收件箱用 POST /api/v1/inbox/{条目ID}/decide"))
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		WriteJSON(w, http.StatusMethodNotAllowed, errorResponse{errorDetail{
			Code:    "method_not_allowed",
			Message: "收件箱答复只支持 POST，收到 " + r.Method,
			Next:    "改用 POST /api/v1/inbox/{条目ID}/decide",
		}})
		return
	}
	if e.st == nil {
		WriteError(w, NewAPIError(CatUnavailable, "engine_unavailable",
			"状态库尚未就绪，暂时无法答复收件箱", "先运行 musey serve 启动引擎"))
		return
	}
	var req inboxDecideRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, NewAPIError(CatBadRequest, "bad_request",
			"答复请求体不是合法 JSON："+err.Error(),
			`请求体形如 {"decision":"approve|reject|rerun","note":"说明"}`))
		return
	}
	item, err := e.st.DecideInbox(r.Context(), id, req.Decision, req.Note)
	if err != nil {
		writeInboxDecideError(w, id, err)
		return
	}
	WriteJSON(w, http.StatusOK, item)
}

// writeInboxDecideError 把答复错误映射成统一错误体（不存在 404 / 已处理 409 / 参数错 400 / 校验错 422）。
func writeInboxDecideError(w http.ResponseWriter, id string, err error) {
	switch {
	case errors.Is(err, store.ErrInboxNotFound):
		WriteError(w, NewAPIError(CatNotFound, "inbox_not_found",
			"收件箱条目不存在："+id, "先运行 musey inbox list 查看现有条目"))
	case errors.Is(err, store.ErrInboxDecided):
		WriteError(w, NewAPIError(CatConflict, "inbox_already_decided",
			"收件箱条目 "+id+" 已处理，不能重复答复", "用 musey inbox list --state approved 等查看已有答复"))
	case strings.Contains(err.Error(), "决策不合法"):
		WriteError(w, NewAPIError(CatBadRequest, "bad_request",
			err.Error(), `decision 可用 approve / reject / rerun`))
	case strings.Contains(err.Error(), "必须带说明"):
		WriteError(w, NewAPIError(CatUnprocessable, "rerun_note_required",
			err.Error(), `补上说明，如 {"decision":"rerun","note":"先跑测试再改迁移"}`))
	default:
		WriteError(w, NewAPIError(CatInternal, "inbox_decide_failed",
			"答复收件箱失败："+err.Error(), "查看引擎日志；用 musey inbox list 确认条目状态"))
	}
}
