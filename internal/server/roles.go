package server

import (
	"net/http"

	"github.com/musey168/museloop/internal/role"
)

// roleListResponse 是角色列表响应体：始终给数组，空列表为 []。
type roleListResponse struct {
	Roles []role.Role `json:"roles"`
}

// SetRoleDirs 注入角色两层目录（仓库层 + 个人层，ADR 0010），供 GET /api/v1/roles 使用。
// 只在启动时设置一次，之后只读，无需加锁。
func (e *Engine) SetRoleDirs(repoDir, personalDir string) {
	e.roleRepoDir = repoDir
	e.rolePersonalDir = personalDir
}

// handleRoleList 处理 GET /api/v1/roles：列出两层角色，同名个人层覆盖仓库层，并标出角色来自哪一层。
func (e *Engine) handleRoleList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		WriteJSON(w, http.StatusMethodNotAllowed, errorResponse{errorDetail{
			Code:    "method_not_allowed",
			Message: "角色列表只支持 GET，收到 " + r.Method,
			Next:    "改用 GET /api/v1/roles",
		}})
		return
	}
	if e.roleRepoDir == "" && e.rolePersonalDir == "" {
		WriteError(w, NewAPIError(CatUnavailable, "roles_unavailable",
			"角色目录尚未就绪，暂时查不到角色", "先运行 musey serve 启动引擎"))
		return
	}
	roles, err := role.Load(e.roleRepoDir, e.rolePersonalDir)
	if err != nil {
		WriteError(w, NewAPIError(CatUnprocessable, "role_invalid",
			"加载角色失败："+err.Error(),
			"检查 roles/ 与 ~/.museloop/roles/ 下的角色文件；skills、MCP、模型字段由 codex 自己管，不能写在角色里"))
		return
	}
	if roles == nil {
		roles = []role.Role{}
	}
	WriteJSON(w, http.StatusOK, roleListResponse{Roles: roles})
}
