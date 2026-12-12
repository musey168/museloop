package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/server"
	"github.com/musey168/museloop/internal/store"
)

// 客户端返回体必须与接口返回体逐字一致：真起引擎（真 HTTP + 真 SQLite），
// 把原始响应与客户端结构重新序列化后逐键比对，抓「客户端悄悄丢字段 / 改类型」（#126）。
func newContractEngine(t *testing.T) (*Client, *store.Store, string) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "musey.db"))
	if err != nil {
		t.Fatalf("打开状态库失败：%v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	eng := server.NewEngine("contract")
	eng.SetStore(st)
	ts := httptest.NewServer(eng.Handler())
	t.Cleanup(ts.Close)
	return New(addrOf(ts)), st, ts.URL
}

// sameJSON 把「接口原文」与「客户端结构再序列化」归一后比对；不同则报出双方原文。
func sameJSON(t *testing.T, raw []byte, got any) {
	t.Helper()
	var want any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("接口返回不是合法 JSON：%v（%s）", err, raw)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("客户端结构序列化失败：%v", err)
	}
	var have any
	if err := json.Unmarshal(encoded, &have); err != nil {
		t.Fatalf("客户端 JSON 不合法：%v", err)
	}
	if !reflect.DeepEqual(want, have) {
		t.Errorf("客户端返回与接口返回不一致\n接口：%s\n客户端：%s", raw, encoded)
	}
}

func rawGet(t *testing.T, base, path string) []byte {
	t.Helper()
	resp, err := http.Get(base + path)
	if err != nil {
		t.Fatalf("GET %s 失败：%v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取响应失败：%v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s 状态码 = %d：%s", path, resp.StatusCode, body)
	}
	return body
}

func seedContractIssue(t *testing.T, st *store.Store, id, title, status string) {
	t.Helper()
	if _, err := st.UpsertIssue(context.Background(), store.IssueInput{
		Ticket: model.Ticket{ID: id, Title: title, State: "todo", Labels: []string{"bug"}, Extra: map[string]any{}},
		Source: "file", Status: status,
	}); err != nil {
		t.Fatalf("落库工单失败：%v", err)
	}
}

// 工单列表：客户端解包 issues 数组，每一项的字段与接口完全一致（含 null 与空数组）。
func TestClientIssueListMatchesEndpoint(t *testing.T) {
	c, st, base := newContractEngine(t)
	seedContractIssue(t, st, "1", "契约票", "todo")
	ctx := context.Background()

	raw := rawGet(t, base, "/api/v1/issues")
	var envelope struct {
		Issues []json.RawMessage `json:"issues"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	issues, err := c.ListIssues(ctx, nil)
	if err != nil {
		t.Fatalf("ListIssues 失败：%v", err)
	}
	if len(issues) != len(envelope.Issues) {
		t.Fatalf("条数不一致：接口 %d，客户端 %d", len(envelope.Issues), len(issues))
	}
	for i := range issues {
		sameJSON(t, envelope.Issues[i], issues[i])
	}
}

// 工单详情：认领 / 尝试 / 运行 / 成本等聚合字段一个都不能丢。
func TestClientIssueDetailMatchesEndpoint(t *testing.T) {
	c, st, base := newContractEngine(t)
	seedContractIssue(t, st, "1", "契约票", "todo")
	ctx := context.Background()
	if _, err := c.ClaimIssue(ctx, "file:1", "cli:1"); err != nil {
		t.Fatalf("认领失败：%v", err)
	}

	sameJSON(t, rawGet(t, base, "/api/v1/issues/file:1"), mustGetIssue(t, c, "file:1"))
}

func mustGetIssue(t *testing.T, c *Client, id string) IssueDetail {
	t.Helper()
	d, err := c.GetIssue(context.Background(), id)
	if err != nil {
		t.Fatalf("GetIssue 失败：%v", err)
	}
	return d
}

// 项目详情：周预算等字段不能被客户端结构吃掉（历史坑：client.ProjectBudget 少了 weekly_*）。
func TestClientProjectDetailMatchesEndpoint(t *testing.T) {
	c, st, base := newContractEngine(t)
	ctx := context.Background()
	if err := st.CreateProject(ctx, store.Project{
		ID: "museloop", Name: "主项目", MaxConcurrent: 3,
		Budget: store.ProjectBudget{DailyUSD: 5, WeeklyUSD: 20, MonthlyUSD: 60, DailyTokens: 100, WeeklyTokens: 400, MonthlyTokens: 900, WarnPercent: 80},
	}); err != nil {
		t.Fatalf("建项目失败：%v", err)
	}
	if err := st.BindRepo(ctx, "museloop", "https://github.com/musey168/museloop", "/w/museloop", "default"); err != nil {
		t.Fatalf("绑仓库失败：%v", err)
	}

	p, err := c.GetProject(ctx, "museloop")
	if err != nil {
		t.Fatalf("GetProject 失败：%v", err)
	}
	sameJSON(t, rawGet(t, base, "/api/v1/projects/museloop"), p)

	projects, err := c.ListProjects(ctx, false)
	if err != nil {
		t.Fatalf("ListProjects 失败：%v", err)
	}
	var envelope struct {
		Projects []json.RawMessage `json:"projects"`
	}
	if err := json.Unmarshal(rawGet(t, base, "/api/v1/projects"), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(projects) != len(envelope.Projects) {
		t.Fatalf("项目条数不一致：接口 %d，客户端 %d", len(envelope.Projects), len(projects))
	}
	for i := range projects {
		sameJSON(t, envelope.Projects[i], projects[i])
	}
}

// 运行详情：turn_seq 等新增字段必须跟着接口走，不能靠客户端手抄字段表。
func TestClientRunDetailMatchesEndpoint(t *testing.T) {
	c, st, base := newContractEngine(t)
	ctx := context.Background()
	runID, err := st.StartRun(ctx, store.Run{IssueID: "file:1", ProjectID: "museloop", Model: "m"})
	if err != nil {
		t.Fatalf("造运行失败：%v", err)
	}
	if err := st.AppendRunEventForRun(ctx, runID, "file:1", store.RunEventText, "第一段输出", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishRun(ctx, runID, store.RunFinish{Status: store.RunOK, Workspace: "/w/1"}); err != nil {
		t.Fatal(err)
	}

	d, err := c.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun 失败：%v", err)
	}
	sameJSON(t, rawGet(t, base, "/api/v1/runs/"+runID), d)

	runs, err := c.ListRuns(ctx, "file:1", "", 0)
	if err != nil {
		t.Fatalf("ListRuns 失败：%v", err)
	}
	var envelope struct {
		Runs []json.RawMessage `json:"runs"`
	}
	if err := json.Unmarshal(rawGet(t, base, "/api/v1/runs"), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(runs) != len(envelope.Runs) {
		t.Fatalf("运行条数不一致：接口 %d，客户端 %d", len(envelope.Runs), len(runs))
	}
	for i := range runs {
		sameJSON(t, envelope.Runs[i], runs[i])
	}
}

// 工作区列表与清理报告：客户端结构不得吃掉 roots / reason 等字段。
func TestClientWorkspaceMatchesEndpoint(t *testing.T) {
	c, st, base := newContractEngine(t)
	ctx := context.Background()
	seedContractIssue(t, st, "1", "工作区票", "done")
	if err := st.SaveWorkspace(ctx, store.Workspace{
		IssueID: "1", Path: "/ws/1", RepoPath: "/repo", Branch: "feat-1", State: "active",
		CreatedAt: "2026-12-12T00:00:00Z", LastUsedAt: "2026-12-12T00:00:00Z",
	}); err != nil {
		t.Fatalf("登记工作区失败：%v", err)
	}

	ws, err := c.ListWorkspaces(ctx)
	if err != nil {
		t.Fatalf("ListWorkspaces 失败：%v", err)
	}
	var envelope struct {
		Workspaces []json.RawMessage `json:"workspaces"`
	}
	if err := json.Unmarshal(rawGet(t, base, "/api/v1/workspaces"), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(ws) != len(envelope.Workspaces) {
		t.Fatalf("工作区条数不一致：接口 %d，客户端 %d", len(envelope.Workspaces), len(ws))
	}
	for i := range ws {
		sameJSON(t, envelope.Workspaces[i], ws[i])
	}
}

// 角色列表：客户端结构与接口一致（含来源层、文件路径与内容五项）。
func TestClientRolesMatchEndpoint(t *testing.T) {
	ctx := context.Background()
	repoDir, personalDir := t.TempDir(), t.TempDir()
	writeContractRole(t, filepath.Join(repoDir, "developer.yaml"), "prompt: 仓库层开发者\nrules:\n  - 先写测试\n")
	writeContractRole(t, filepath.Join(personalDir, "developer.yaml"), "prompt: 个人层开发者\n")

	eng := server.NewEngine("contract")
	eng.SetRoleDirs(repoDir, personalDir)
	ts := httptest.NewServer(eng.Handler())
	defer ts.Close()
	c := New(addrOf(ts))

	roles, err := c.ListRoles(ctx)
	if err != nil {
		t.Fatalf("ListRoles 失败：%v", err)
	}
	var envelope struct {
		Roles []json.RawMessage `json:"roles"`
	}
	if err := json.Unmarshal(rawGet(t, ts.URL, "/api/v1/roles"), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(roles) != len(envelope.Roles) {
		t.Fatalf("角色条数不一致：接口 %d，客户端 %d", len(envelope.Roles), len(roles))
	}
	for i := range roles {
		sameJSON(t, envelope.Roles[i], roles[i])
	}
}

func writeContractRole(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// 运行事件增量：since 参数真的生效，客户端结构与接口一致。
func TestClientRunEventsMatchEndpoint(t *testing.T) {
	c, st, base := newContractEngine(t)
	ctx := context.Background()
	runID, err := st.StartRun(ctx, store.Run{IssueID: "file:1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range []string{"一", "二", "三"} {
		if err := st.AppendRunEventForRun(ctx, runID, "file:1", store.RunEventText, msg, nil); err != nil {
			t.Fatal(err)
		}
	}
	all, err := c.GetRunEvents(ctx, runID, 0)
	if err != nil {
		t.Fatalf("GetRunEvents 失败：%v", err)
	}
	if len(all) != 3 {
		t.Fatalf("应有 3 条事件，得到 %d", len(all))
	}
	tail, err := c.GetRunEvents(ctx, runID, all[0].ID)
	if err != nil {
		t.Fatalf("增量拉取失败：%v", err)
	}
	if len(tail) != 2 {
		t.Fatalf("since 之后应有 2 条，得到 %d", len(tail))
	}
	var envelope struct {
		Events []json.RawMessage `json:"events"`
	}
	raw := rawGet(t, base, "/api/v1/runs/"+runID+"/events?since="+strconv.FormatInt(all[0].ID, 10))
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	for i := range tail {
		sameJSON(t, envelope.Events[i], tail[i])
	}
}
