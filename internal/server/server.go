// Package server 提供 museloop 的 HTTP 服务：路由、中间件、统一错误体与健康探针。
// 监听地址固定为回环 127.0.0.1:7878，不接受配置覆盖（规格-总览 · 硬约束）。
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/musey168/museloop/internal/scheduler"
	"github.com/musey168/museloop/internal/store"
)

// ListenAddr 是固定的监听地址：只绑本机回环，配置文件改不动它。
const ListenAddr = "127.0.0.1:7878"

// Engine 持有引擎的运行时状态，供健康探针读取。
type Engine struct {
	version string
	st      *store.Store         // 工单查询用；nil 时相关接口返回 503
	disp    Dispatcher           // 手动派工能力；nil 时派工接口返回 503
	cleaner WorkspaceCleaner     // 工作区清理能力；nil 时清理接口返回 503
	brake   *scheduler.CostBrake // 成本刹车判定；nil 时项目列表不带刹车状态

	roleRepoDir     string // 仓库层角色目录（ADR 0010）；空表示未接线
	rolePersonalDir string // 个人层角色目录（ADR 0010）；空表示未接线

	mu       sync.Mutex
	status   string
	lastTick time.Time
}

// NewEngine 创建一个处于 running 状态的引擎状态持有者。
func NewEngine(version string) *Engine {
	return &Engine{
		version:  version,
		status:   "running",
		lastTick: time.Now(),
	}
}

// SetStore 注入状态库，供工单列表与详情查询使用。
func (e *Engine) SetStore(st *store.Store) {
	e.st = st
}

// SetCostBrake 注入成本刹车判定器，供项目列表展示「已刹车」与 /api/v1/costs/brake 使用。
func (e *Engine) SetCostBrake(b *scheduler.CostBrake) {
	e.brake = b
}

// Tick 记录一次心跳（主循环每跳调用一次），顺带扫描并回收过期租约。
// 这是过期回收的触发点：引擎每跳都扫一遍，崩溃后逾期的票自动回到可做。
func (e *Engine) Tick() {
	e.mu.Lock()
	e.lastTick = time.Now()
	e.mu.Unlock()

	if st := e.st; st != nil {
		ids, err := st.ReclaimExpired(context.Background(), time.Now())
		if err != nil {
			log.Printf("扫描过期租约失败：%v", err)
		} else if len(ids) > 0 {
			log.Printf("回收过期租约 %d 张：%v", len(ids), ids)
		}
	}
}

// MarkTick 只刷新心跳时间（自动派工主循环每跳结束时调用）。
// 回收由主循环自己负责，这里不再重复扫描过期租约。
func (e *Engine) MarkTick() {
	e.mu.Lock()
	e.lastTick = time.Now()
	e.mu.Unlock()
}

// TickEvery 每隔 d 让引擎心跳一次，用于占位的主循环。
func TickEvery(e *Engine, d time.Duration) {
	t := time.NewTicker(d)
	defer t.Stop()
	for range t.C {
		e.Tick()
	}
}

// healthResponse 只含引擎自身状态，不含任何业务数据（工单、运行、成本、项目等）。
type healthResponse struct {
	Status   string    `json:"status"`
	Version  string    `json:"version"`
	LastTick time.Time `json:"last_tick"`
}

// Handler 返回挂好路由与中间件的 HTTP 处理器。
func (e *Engine) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", e.handleHealth)
	mux.HandleFunc("/api/v1/issues", e.handleIssues)
	mux.HandleFunc("/api/v1/issues/", e.handleIssueRoute)
	mux.HandleFunc("/api/v1/runs", e.handleRunList)
	mux.HandleFunc("/api/v1/runs/", e.handleRunRoute)
	mux.HandleFunc("/api/v1/projects", e.handleProjectList)
	mux.HandleFunc("/api/v1/projects/", e.handleProjectRoute)
	mux.HandleFunc("/api/v1/costs/brake", e.handleCostBrake)
	mux.HandleFunc("/api/v1/inbox", e.handleInboxList)
	mux.HandleFunc("/api/v1/inbox/", e.handleInboxRoute)
	mux.HandleFunc("/api/v1/workspaces", e.handleWorkspaceList)
	mux.HandleFunc("/api/v1/workspaces/clean", e.handleWorkspaceClean)
	mux.HandleFunc("/api/v1/roles", e.handleRoleList)
	// 兜底：未命中的路径统一走 404 错误体，而不是 Go 默认的纯文本。
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		WriteError(w, NewAPIError(CatNotFound, "not_found",
			"接口不存在："+r.URL.Path,
			"检查请求路径；当前可用接口见 GET /api/v1/health"))
	})
	return withMiddleware(mux)
}

func (e *Engine) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		WriteJSON(w, http.StatusMethodNotAllowed, errorResponse{errorDetail{
			Code:    "method_not_allowed",
			Message: "健康探针只支持 GET，收到 " + r.Method,
			Next:    "改用 GET /api/v1/health",
		}})
		return
	}
	if r.URL.RawQuery != "" {
		WriteError(w, NewAPIError(CatBadRequest, "bad_request",
			"健康探针不接受查询参数："+r.URL.RawQuery,
			"直接请求 GET /api/v1/health，不带任何参数"))
		return
	}
	e.mu.Lock()
	resp := healthResponse{Status: e.status, Version: e.version, LastTick: e.lastTick}
	e.mu.Unlock()
	WriteJSON(w, http.StatusOK, resp)
}

// statusRecorder 记录实际写出的状态码，供访问日志使用。
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(p)
}

// withMiddleware 串起请求 ID、访问日志与 panic 兜底。
func withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := r.Header.Get("X-Request-ID")
		if reqID == "" {
			reqID = newRequestID()
		}
		w.Header().Set("X-Request-ID", reqID)
		rec := &statusRecorder{ResponseWriter: w}

		defer func() {
			if p := recover(); p != nil {
				log.Printf("[%s] panic %s %s: %v", reqID, r.Method, r.URL.Path, p)
				WriteError(rec, NewAPIError(CatInternal, "internal_error",
					"服务器处理请求时出错",
					"请查看引擎日志（按请求 ID "+reqID+" 检索）"))
			}
			log.Printf("[%s] %s %s -> %d (%s)", reqID, r.Method, r.URL.Path, rec.status, time.Since(start).Round(time.Millisecond))
		}()

		next.ServeHTTP(rec, r)
	})
}

// newRequestID 生成可 grep 的唯一请求 ID。
func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return strings.ReplaceAll(time.Now().Format("20060102150405.000000000"), ".", "")
}
