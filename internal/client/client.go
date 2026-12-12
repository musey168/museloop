// Package client 是命令行侧的 HTTP 客户端：命令行不做业务逻辑，只经 HTTP 调用引擎接口。
// 错误统一解析为 *APIError，带错误码、中文说明与下一步动作（规格-接口 · 错误约定）。
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// Client 指向引擎进程。
type Client struct {
	base string
	hc   *http.Client
}

// New 用 host:port 构造客户端（内部补 http:// 前缀）。
func New(addr string) *Client {
	return &Client{
		base: "http://" + addr,
		hc:   &http.Client{Timeout: 10 * time.Second},
	}
}

// Health 是健康探针返回。
type Health struct {
	Status   string    `json:"status"`
	Version  string    `json:"version"`
	LastTick time.Time `json:"last_tick"`
}

// APIError 是接口返回的统一错误体。
type APIError struct {
	Status  int
	Code    string
	Message string
	Next    string
}

func (e *APIError) Error() string {
	if e.Next != "" {
		return e.Message + "（下一步：" + e.Next + "）"
	}
	return e.Message
}

// Health 调用 GET /api/v1/health。
func (c *Client) Health(ctx context.Context) (Health, error) {
	var h Health
	err := c.get(ctx, "/api/v1/health", &h)
	return h, err
}

// Issue 是工单列表项，字段与引擎 JSON 对应。
type Issue struct {
	ID          string         `json:"id"`
	Source      string         `json:"source"`
	ProjectID   *string        `json:"project_id"`
	WorkType    string         `json:"work_type"`
	RepoURL     string         `json:"repo_url"`
	Identifier  string         `json:"identifier"`
	Title       string         `json:"title"`
	Body        string         `json:"body"`
	Status      string         `json:"status"`
	Labels      []string       `json:"labels"`
	Priority    *int           `json:"priority"`
	Assignee    string         `json:"assignee"`
	URL         string         `json:"url"`
	Extra       map[string]any `json:"extra"`
	CreatedAt   string         `json:"created_at"`
	UpdatedAt   string         `json:"updated_at"`
	FirstSeenAt string         `json:"first_seen_at"`
	LastSeenAt  string         `json:"last_seen_at"`
}

// IssueDetail 是工单详情：工单本身 + 认领 / 运行 / 成本聚合。
type IssueDetail struct {
	Issue
	ClaimedBy       string  `json:"claimed_by"`
	Attempt         int     `json:"attempt"`
	LeaseAcquiredAt string  `json:"lease_acquired_at"`
	LeaseExpiresAt  string  `json:"lease_expires_at"`
	Runs            int     `json:"runs"`
	CostUSD         float64 `json:"cost_usd"`
	CostCNY         float64 `json:"cost_cny"`
}

// ListIssues 调用 GET /api/v1/issues，q 为过滤参数（status/source/repo/label/q/project）。
func (c *Client) ListIssues(ctx context.Context, q url.Values) ([]Issue, error) {
	var resp struct {
		Issues []Issue `json:"issues"`
	}
	path := "/api/v1/issues"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	if err := c.get(ctx, path, &resp); err != nil {
		return nil, err
	}
	return resp.Issues, nil
}

// GetIssue 调用 GET /api/v1/issues/{id}。
func (c *Client) GetIssue(ctx context.Context, id string) (IssueDetail, error) {
	var d IssueDetail
	err := c.get(ctx, "/api/v1/issues/"+url.PathEscape(id), &d)
	return d, err
}

// CreateIssue 调用 POST /api/v1/issues，往内建需求板建一张票，返回新建工单详情。
func (c *Client) CreateIssue(ctx context.Context, title, body string) (IssueDetail, error) {
	var d IssueDetail
	err := c.post(ctx, "/api/v1/issues", map[string]string{"title": title, "body": body}, &d)
	return d, err
}

// ClaimIssue 调用 POST /api/v1/issues/{id}/claim，holder 为认领者标识。
func (c *Client) ClaimIssue(ctx context.Context, id, holder string) (IssueDetail, error) {
	var d IssueDetail
	err := c.post(ctx, "/api/v1/issues/"+url.PathEscape(id)+"/claim", map[string]string{"holder": holder}, &d)
	return d, err
}

// ReleaseIssue 调用 POST /api/v1/issues/{id}/release。
func (c *Client) ReleaseIssue(ctx context.Context, id string) (IssueDetail, error) {
	var d IssueDetail
	err := c.post(ctx, "/api/v1/issues/"+url.PathEscape(id)+"/release", nil, &d)
	return d, err
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return err
	}
	return c.do(req, out)
}

func (c *Client) post(ctx context.Context, path string, in, out any) error {
	return c.postWith(ctx, c.hc, path, in, out)
}

func (c *Client) postWith(ctx context.Context, hc *http.Client, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("编码请求体失败：%w", err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.doWith(hc, req, out)
}

func (c *Client) do(req *http.Request, out any) error {
	return c.doWith(c.hc, req, out)
}

func (c *Client) doWith(hc *http.Client, req *http.Request, out any) error {
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("引擎不可用：连不上 %s（%v）", c.base, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("读取响应失败：%w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeError(resp.StatusCode, body)
	}
	if out != nil {
		if err := json.Unmarshal(bytes.TrimSpace(body), out); err != nil {
			return fmt.Errorf("解析响应失败：%w", err)
		}
	}
	return nil
}

func decodeError(status int, body []byte) error {
	var er struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Next    string `json:"next"`
		} `json:"error"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(body), &er); err == nil && er.Error.Code != "" {
		return &APIError{Status: status, Code: er.Error.Code, Message: er.Error.Message, Next: er.Error.Next}
	}
	return &APIError{Status: status, Code: "unknown", Message: "引擎返回了无法解析的错误", Next: "查看引擎日志"}
}

// ProjectBudget 是项目级预算。
type ProjectBudget struct {
	DailyUSD      float64 `json:"daily_usd"`
	WeeklyUSD     float64 `json:"weekly_usd"`
	MonthlyUSD    float64 `json:"monthly_usd"`
	DailyTokens   int     `json:"daily_tokens"`
	WeeklyTokens  int     `json:"weekly_tokens"`
	MonthlyTokens int     `json:"monthly_tokens"`
	WarnPercent   int     `json:"warn_percent"`
}

// ProjectRepo 是项目绑定的一条 checkout。
type ProjectRepo struct {
	ProjectID string `json:"project_id"`
	RepoURL   string `json:"repo_url"`
	Path      string `json:"path"`
	Role      string `json:"role"`
	CreatedAt string `json:"created_at"`
}

// ProjectSummary 是项目列表项（引擎侧聚合结果）。
type ProjectSummary struct {
	ID                 string        `json:"id"`
	Name               string        `json:"name"`
	Description        string        `json:"description"`
	DefaultRepoURL     string        `json:"default_repo_url"`
	Workflow           string        `json:"workflow"`
	Budget             ProjectBudget `json:"budget"`
	MaxConcurrent      int           `json:"max_concurrent"`
	WorkspaceRoot      string        `json:"workspace_root"`
	State              string        `json:"state"`
	ArchivedAt         string        `json:"archived_at,omitempty"`
	CreatedAt          string        `json:"created_at"`
	UpdatedAt          string        `json:"updated_at"`
	Repos              []ProjectRepo `json:"repos"`
	IssueCount         int           `json:"issue_count"`
	RunningCount       int           `json:"running_count"`
	CostTodayUSD       float64       `json:"cost_today_usd"`
	CostTodayCNY       float64       `json:"cost_today_cny"`
	CostTodayTokens    int           `json:"cost_today_tokens"`
	BudgetRemainingUSD float64       `json:"budget_remaining_usd"`
	Braked             bool          `json:"braked"`
	BrakeReason        string        `json:"brake_reason,omitempty"`
}

// ListProjects 调用 GET /api/v1/projects。
func (c *Client) ListProjects(ctx context.Context, includeArchived bool) ([]ProjectSummary, error) {
	var resp struct {
		Projects []ProjectSummary `json:"projects"`
	}
	path := "/api/v1/projects"
	if includeArchived {
		path += "?include_archived=1"
	}
	if err := c.get(ctx, path, &resp); err != nil {
		return nil, err
	}
	return resp.Projects, nil
}

// GetProject 调用 GET /api/v1/projects/{id}。
func (c *Client) GetProject(ctx context.Context, id string) (ProjectSummary, error) {
	var p ProjectSummary
	err := c.get(ctx, "/api/v1/projects/"+url.PathEscape(id), &p)
	return p, err
}

// ArchiveProject 调用 POST /api/v1/projects/{id}/archive。
func (c *Client) ArchiveProject(ctx context.Context, id string) (ProjectSummary, error) {
	var p ProjectSummary
	err := c.post(ctx, "/api/v1/projects/"+url.PathEscape(id)+"/archive", nil, &p)
	return p, err
}

// Workspace 是工作区列表项，字段与引擎 JSON 对应。
type Workspace struct {
	IssueID     string `json:"issue_id"`
	Identifier  string `json:"identifier"`
	Title       string `json:"title"`
	Path        string `json:"path"`
	Branch      string `json:"branch"`
	State       string `json:"state"`
	IssueStatus string `json:"issue_status"`
	Exists      bool   `json:"exists"`
}

// ListWorkspaces 调用 GET /api/v1/workspaces。
func (c *Client) ListWorkspaces(ctx context.Context) ([]Workspace, error) {
	var resp struct {
		Workspaces []Workspace `json:"workspaces"`
	}
	if err := c.get(ctx, "/api/v1/workspaces", &resp); err != nil {
		return nil, err
	}
	return resp.Workspaces, nil
}

// CleanItem 是一条清理动作（已删或跳过）。
type CleanItem struct {
	IssueID string `json:"issue_id,omitempty"`
	Path    string `json:"path"`
	Reason  string `json:"reason,omitempty"`
}

// CleanReport 是一次清理的结果。
type CleanReport struct {
	Root       string      `json:"root"`
	Roots      []string    `json:"roots,omitempty"`
	Removed    []CleanItem `json:"removed"`
	Skipped    []CleanItem `json:"skipped"`
	Unanchored []string    `json:"unanchored"`
}

// CleanWorkspaces 调用 POST /api/v1/workspaces/clean，清理终态工单的工作区。
func (c *Client) CleanWorkspaces(ctx context.Context) (CleanReport, error) {
	var rep CleanReport
	err := c.post(ctx, "/api/v1/workspaces/clean", nil, &rep)
	return rep, err
}

// DispatchPlan 与引擎派工计划 JSON 对应：dry-run 时输出「将要做什么」。
type DispatchPlan struct {
	Mode          string   `json:"mode"`
	IssueID       string   `json:"issue_id"`
	Identifier    string   `json:"identifier"`
	Title         string   `json:"title"`
	WorkType      string   `json:"work_type"`
	RepoURL       string   `json:"repo_url"`
	RepoPath      string   `json:"repo_path"`
	WorkspacePath string   `json:"workspace_path"`
	Branch        string   `json:"branch"`
	Harness       string   `json:"harness"`
	Model         string   `json:"model"`
	GateCommands  []string `json:"gate_commands"`
	Reactions     []string `json:"reactions"`
	Steps         []string `json:"steps"`
}

// DispatchOutcome 是真派工跑完一张票的产出摘要。
type DispatchOutcome struct {
	IssueID       string `json:"issue_id"`
	WorkspacePath string `json:"workspace_path"`
	Branch        string `json:"branch"`
	ThreadID      string `json:"thread_id"`
	PRNumber      any    `json:"pr_number"`
}

// DispatchReport 是派工响应体：计划 +（真派工时）产出。
type DispatchReport struct {
	Mode   string           `json:"mode"`
	DryRun bool             `json:"dry_run"`
	Plan   DispatchPlan     `json:"plan"`
	Result *DispatchOutcome `json:"result,omitempty"`
}

// DispatchIssue 调用 POST /api/v1/issues/{id}/dispatch。
// 真派工会同步跑到该票跑完（可能几分钟），这里不设客户端超时，由调用方 ctx 控制。
func (c *Client) DispatchIssue(ctx context.Context, id string, dryRun bool) (DispatchReport, error) {
	var rep DispatchReport
	path := "/api/v1/issues/" + url.PathEscape(id) + "/dispatch"
	err := c.postWith(ctx, &http.Client{}, path, map[string]bool{"dry_run": dryRun}, &rep)
	return rep, err
}

// Run 是运行历史的一条（与引擎 /api/v1/runs 的 JSON 对应）。
type Run struct {
	ID         string  `json:"id"`
	IssueID    string  `json:"issue_id"`
	ProjectID  string  `json:"project_id"`
	Attempt    int     `json:"attempt"`
	TurnSeq    int     `json:"turn_seq"`
	Role       string  `json:"role"`
	ThreadID   string  `json:"thread_id"`
	Status     string  `json:"status"`
	StartedAt  string  `json:"started_at"`
	FinishedAt string  `json:"finished_at"`
	Model      string  `json:"model"`
	Workspace  string  `json:"workspace"`
	ExitReason string  `json:"exit_reason"`
	CostUSD    float64 `json:"cost_usd"`
	CostCNY    float64 `json:"cost_cny"`
}

// RunEvent 是一条运行事件（工具轨迹 / 文本输出 / 门禁结果）。
type RunEvent struct {
	ID        int64  `json:"id"`
	IssueID   string `json:"issue_id"`
	Kind      string `json:"kind"`
	Message   string `json:"message"`
	Data      string `json:"data"`
	CreatedAt string `json:"created_at"`
}

// RunDetail 是一次运行的详情：运行 + 事件 + worker 日志行。
type RunDetail struct {
	Run
	Events []RunEvent `json:"events"`
	Logs   []string   `json:"logs"`
}

// ListRuns 调用 GET /api/v1/runs，可按 issue_id / status 过滤，limit>0 时截断。
func (c *Client) ListRuns(ctx context.Context, issueID, status string, limit int) ([]Run, error) {
	q := url.Values{}
	if issueID != "" {
		q.Set("issue_id", issueID)
	}
	if status != "" {
		q.Set("status", status)
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	path := "/api/v1/runs"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var resp struct {
		Runs []Run `json:"runs"`
	}
	if err := c.get(ctx, path, &resp); err != nil {
		return nil, err
	}
	return resp.Runs, nil
}

// GetRun 调用 GET /api/v1/runs/{id}，返回运行详情（含事件与日志）。
func (c *Client) GetRun(ctx context.Context, id string) (RunDetail, error) {
	var d RunDetail
	err := c.get(ctx, "/api/v1/runs/"+url.PathEscape(id), &d)
	return d, err
}

// GetRunEvents 调用 GET /api/v1/runs/{id}/events?since=，增量拉取某次运行的事件。
func (c *Client) GetRunEvents(ctx context.Context, id string, since int64) ([]RunEvent, error) {
	path := "/api/v1/runs/" + url.PathEscape(id) + "/events"
	if since > 0 {
		path += fmt.Sprintf("?since=%d", since)
	}
	var resp struct {
		Events []RunEvent `json:"events"`
	}
	if err := c.get(ctx, path, &resp); err != nil {
		return nil, err
	}
	return resp.Events, nil
}
