// dashboard 静态资源与页面路由：前端由二进制自身 embed 打包（ADR 0006），
// 原生 HTML/JS，无前端构建链、无外网 CDN。
// 形态参考 LoopForge web/embed.go 与 web/（MIT，只读参考，只借鉴 embed + 静态服务形状，未抄代码）。
package server

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

//go:embed web
var dashboardFS embed.FS

// dashboardPages 是规格-界面 · 页面清单的页面路由（详情子路径在 handleDashboard 里放行）。
var dashboardPages = map[string]bool{
	"/": true, "/issues": true, "/runs": true, "/inbox": true,
	"/costs": true, "/workspaces": true, "/flows": true, "/schedules": true, "/diagnostics": true,
}

// handleDashboard 服务 dashboard：/assets/* 走 embed 静态文件，页面路径一律返回同一份骨架
// （前端按路径渲染对应页面），其余路径保持统一 JSON 404。
func handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		WriteJSON(w, http.StatusMethodNotAllowed, errorResponse{errorDetail{
			Code:    "method_not_allowed",
			Message: "页面只支持 GET，收到 " + r.Method,
			Next:    "用浏览器打开 http://" + ListenAddr + "，或改用 GET",
		}})
		return
	}
	p := r.URL.Path
	if strings.HasPrefix(p, "/assets/") {
		serveDashboardAsset(w, r, strings.TrimPrefix(p, "/assets/"))
		return
	}
	if dashboardPages[p] || isDetailPage(p) {
		serveDashboardIndex(w, r)
		return
	}
	WriteError(w, NewAPIError(CatNotFound, "not_found",
		"接口不存在："+p,
		"页面入口见 http://"+ListenAddr+"/；接口列表见 docs/规格-接口.md"))
}

// isDetailPage 判定工单/运行详情子路径：/issues/{id}、/runs/{id}，只放行单段。
func isDetailPage(p string) bool {
	for _, prefix := range []string{"/issues/", "/runs/"} {
		if strings.HasPrefix(p, prefix) {
			rest := strings.TrimPrefix(p, prefix)
			return rest != "" && !strings.Contains(rest, "/")
		}
	}
	return false
}

func serveDashboardIndex(w http.ResponseWriter, r *http.Request) {
	data, err := fs.ReadFile(dashboardFS, "web/index.html")
	if err != nil {
		WriteError(w, NewAPIError(CatInternal, "dashboard_missing",
			"dashboard 页面资源缺失", "重新构建 musey 二进制（前端资源随二进制 embed 打包）"))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
}

func serveDashboardAsset(w http.ResponseWriter, r *http.Request, name string) {
	if name == "" || strings.Contains(name, "..") {
		WriteError(w, NewAPIError(CatNotFound, "not_found",
			"静态资源不存在："+r.URL.Path, "静态资源只有 /assets/app.css 与 /assets/app.js"))
		return
	}
	data, err := fs.ReadFile(dashboardFS, "web/assets/"+name)
	if err != nil {
		WriteError(w, NewAPIError(CatNotFound, "not_found",
			"静态资源不存在："+r.URL.Path, "静态资源只有 /assets/app.css 与 /assets/app.js"))
		return
	}
	switch {
	case strings.HasSuffix(name, ".css"):
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	case strings.HasSuffix(name, ".js"):
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
}
