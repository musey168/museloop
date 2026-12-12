package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/harnesstest"
	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/repo"
	"github.com/musey168/museloop/internal/scheduler"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/workspace"
)

// 逐端点契约总表：每个已注册路由都真发一次 HTTP 请求，断言成功状态码与响应结构，
// 再各走一遍错误路径（方法不对 / 不存在 / 参数错 / 状态冲突 / 校验错 / 引擎不可用）。
// 全部真 HTTP + 真 SQLite，不 mock（#126 验收：逐个端点做请求级契约测试）。
// 形状借鉴 Sortie internal/server/api_contract_test.go（按响应类型逐一断言契约）与
// internal/httpkit/client.go（错误按类别归类），只读参考、未抄代码（Apache-2.0 §4）。

// fullEngine 起一个接齐能力的引擎：状态库、成本刹车、工作区清理、派工、角色目录。
func fullEngine(t *testing.T) (*httptest.Server, *store.Store) {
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
	eng := NewEngine("contract")
	eng.SetStore(st)
	eng.SetCostBrake(scheduler.NewCostBrake(st, scheduler.BudgetLimits{DailyUSD: 100, WarnPercent: 80}))
	eng.SetWorkspaceCleaner(func(ctx context.Context) (workspace.CleanReport, error) {
		return workspace.Clean(ctx, st, t.TempDir(), workspace.Hooks{})
	})
	// 派工能力按真实编排接线：只演练（dry-run），仓库定位与工单存在性都走真判定。
	repoDir := t.TempDir()
	gitIn(t, repoDir, "init", "-q")
	gitIn(t, repoDir, "remote", "add", "origin", "https://example.com/museloop/contract.git")
	loc, err := repo.Load(ctx, []repo.Spec{{Path: repoDir}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}
	rc := scheduler.RunOneConfig{
		Store: st, Locator: loc, TasksDir: t.TempDir(), WorkspaceRoot: filepath.Join(t.TempDir(), "ws"),
		Provider: workspace.CodexProvider{Name: "minimax", Model: "MiniMax-M2.7-highspeed"},
		Holder:   "contract:test",
		NewDriver: func(string, int) harness.Driver {
			return harnesstest.New()
		},
	}
	eng.SetDispatcher(func(ctx context.Context, id string, dryRun bool) (scheduler.DispatchReport, error) {
		return scheduler.Dispatch(ctx, rc, scheduler.DispatchOptions{Mode: scheduler.DispatchManual, IssueID: id, DryRun: dryRun})
	})
	eng.SetRoleDirs(t.TempDir(), t.TempDir())
	ts := httptest.NewServer(eng.Handler())
	t.Cleanup(ts.Close)
	return ts, st
}

// requestJSON 发任意方法的真实请求，返回状态码、Content-Type 与解析后的对象。
func requestJSON(t *testing.T, method, url, body string) (int, string, map[string]any) {
	t.Helper()
	var req *http.Request
	var err error
	if body == "" {
		req, err = http.NewRequest(method, url, nil)
	} else {
		req, err = http.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	if err != nil {
		t.Fatalf("构造 %s %s 失败：%v", method, url, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s 失败：%v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("%s %s 响应不是合法 JSON：%v", method, url, err)
	}
	return resp.StatusCode, resp.Header.Get("Content-Type"), out
}

// assertOK 断言成功状态码、JSON Content-Type 与必需字段齐全。
func assertOK(t *testing.T, method, url, body string, wantStatus int, keys ...string) map[string]any {
	t.Helper()
	status, ct, out := requestJSON(t, method, url, body)
	if status != wantStatus {
		t.Fatalf("%s %s 状态码 = %d，期望 %d：%#v", method, url, status, wantStatus, out)
	}
	if !strings.HasPrefix(ct, "application/json") {
		t.Errorf("%s %s Content-Type = %q，期望 application/json", method, url, ct)
	}
	for _, k := range keys {
		if _, ok := out[k]; !ok {
			t.Errorf("%s %s 响应缺少字段 %q：%#v", method, url, k, out)
		}
	}
	if _, bad := out["error"]; bad {
		t.Errorf("%s %s 成功响应不应带 error：%#v", method, url, out)
	}
	return out
}

// assertErr 断言错误状态码、JSON Content-Type 与三段错误体，并核对错误码。
func assertErr(t *testing.T, method, url, body string, wantStatus int, wantCode string) {
	t.Helper()
	status, ct, out := requestJSON(t, method, url, body)
	if status != wantStatus {
		t.Fatalf("%s %s 状态码 = %d，期望 %d：%#v", method, url, status, wantStatus, out)
	}
	if !strings.HasPrefix(ct, "application/json") {
		t.Errorf("%s %s 错误响应 Content-Type = %q，期望 application/json", method, url, ct)
	}
	e := errorField(t, out)
	if wantCode != "" && e["code"] != wantCode {
		t.Errorf("%s %s 错误码 = %v，期望 %s", method, url, e["code"], wantCode)
	}
}

// 成功路径总表：每个已注册端点真发一次请求，断言状态码与结构。
func TestEveryEndpointSuccessContract(t *testing.T) {
	ts, st := fullEngine(t)
	ctx := context.Background()
	// 派工要求票上有可定位的仓库地址，这里用与 fullEngine 的 checkout 一致的远端。
	if _, err := st.UpsertIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{
			ID: "1", Title: "契约票", Body: "正文", State: "todo",
			RepoURL: "https://example.com/museloop/contract.git", Labels: []string{"bug"}, Extra: map[string]any{},
		},
		Source: "file", Status: "todo",
	}); err != nil {
		t.Fatalf("落库工单失败：%v", err)
	}
	if err := st.CreateProject(ctx, store.Project{ID: "museloop", Name: "主项目", Budget: store.ProjectBudget{DailyUSD: 10}}); err != nil {
		t.Fatal(err)
	}
	runID, err := st.StartRun(ctx, store.Run{IssueID: "file:1", ProjectID: "museloop"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AppendRunEventForRun(ctx, runID, "file:1", store.RunEventText, "输出", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveWorkspace(ctx, store.Workspace{
		IssueID: "1", Path: "/ws/1", RepoPath: "/repo", Branch: "feat-1", State: "active",
		CreatedAt: "2026-12-12T00:00:00Z", LastUsedAt: "2026-12-12T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	inboxID := seedInboxWaiting(t, st, "file:2", "请确认")

	cases := []struct {
		method, path, body string
		status             int
		keys               []string
	}{
		{http.MethodGet, "/api/v1/health", "", 200, []string{"status", "version", "last_tick"}},
		{http.MethodGet, "/api/v1/issues", "", 200, []string{"issues"}},
		{http.MethodGet, "/api/v1/issues?status=todo&label=bug", "", 200, []string{"issues"}},
		{http.MethodPost, "/api/v1/issues", `{"title":"新票"}`, 201, []string{"id", "source", "status", "title"}},
		{http.MethodGet, "/api/v1/issues/file:1", "", 200, []string{"id", "status", "claimed_by", "attempt", "runs", "cost_usd"}},
		{http.MethodPost, "/api/v1/issues/file:1/claim", `{"holder":"cli:1"}`, 200, []string{"id", "status", "claimed_by", "lease_expires_at"}},
		{http.MethodPost, "/api/v1/issues/file:1/release", "", 200, []string{"id", "status"}},
		{http.MethodPost, "/api/v1/issues/file:1/dispatch", `{"dry_run":true}`, 200, []string{"mode", "dry_run", "plan"}},
		{http.MethodGet, "/api/v1/runs", "", 200, []string{"runs"}},
		{http.MethodGet, "/api/v1/runs?issue_id=file:1&limit=1", "", 200, []string{"runs"}},
		{http.MethodGet, "/api/v1/runs/" + runID, "", 200, []string{"id", "status", "turn_seq", "events", "logs"}},
		{http.MethodGet, "/api/v1/runs/" + runID + "/events", "", 200, []string{"events"}},
		{http.MethodGet, "/api/v1/runs/" + runID + "/logs", "", 200, []string{"logs"}},
		{http.MethodGet, "/api/v1/projects", "", 200, []string{"projects"}},
		{http.MethodGet, "/api/v1/projects?include_archived=1", "", 200, []string{"projects"}},
		{http.MethodGet, "/api/v1/projects/museloop", "", 200, []string{"id", "state", "repos", "issue_count", "budget_remaining_usd", "braked"}},
		{http.MethodPost, "/api/v1/projects/museloop/archive", "", 200, []string{"id", "state", "repos", "issue_count"}},
		{http.MethodGet, "/api/v1/inbox", "", 200, []string{"inbox"}},
		{http.MethodGet, "/api/v1/inbox?state=pending", "", 200, []string{"inbox"}},
		{http.MethodPost, "/api/v1/inbox/" + inboxID + "/decide", `{"decision":"approve","note":"同意"}`, 200, []string{"id", "state", "decision", "decided_at"}},
		{http.MethodGet, "/api/v1/workspaces", "", 200, []string{"workspaces"}},
		{http.MethodPost, "/api/v1/workspaces/clean", "", 200, []string{"root", "removed", "skipped", "unanchored"}},
		{http.MethodGet, "/api/v1/costs/brake", "", 200, []string{"global", "projects"}},
		{http.MethodGet, "/api/v1/roles", "", 200, []string{"roles"}},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			assertOK(t, tc.method, ts.URL+tc.path, tc.body, tc.status, tc.keys...)
		})
	}
}

// 错误路径总表：每个端点各走一遍 405 / 404 / 400 / 409 / 422，全部统一错误体。
func TestEveryEndpointErrorContract(t *testing.T) {
	ts, st := fullEngine(t)
	ctx := context.Background()
	seedIssue(t, st, "1", "契约票", "", "todo", nil)
	runID, err := st.StartRun(ctx, store.Run{IssueID: "file:1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateProject(ctx, store.Project{ID: "museloop"}); err != nil {
		t.Fatal(err)
	}
	inboxID := seedInboxWaiting(t, st, "file:1", "请确认")

	cases := []struct {
		name               string
		method, path, body string
		status             int
		code               string
	}{
		// 方法不对
		{"health 方法", http.MethodPost, "/api/v1/health", "", 405, "method_not_allowed"},
		{"issues 方法", http.MethodPut, "/api/v1/issues", "", 405, "method_not_allowed"},
		{"issue 详情方法", http.MethodPost, "/api/v1/issues/file:1", "", 405, "method_not_allowed"},
		{"claim 方法", http.MethodGet, "/api/v1/issues/file:1/claim", "", 405, "method_not_allowed"},
		{"release 方法", http.MethodGet, "/api/v1/issues/file:1/release", "", 405, "method_not_allowed"},
		{"dispatch 方法", http.MethodGet, "/api/v1/issues/file:1/dispatch", "", 405, "method_not_allowed"},
		{"runs 方法", http.MethodPost, "/api/v1/runs", "", 405, "method_not_allowed"},
		{"run 详情方法", http.MethodPost, "/api/v1/runs/" + runID, "", 405, "method_not_allowed"},
		{"projects 方法", http.MethodPost, "/api/v1/projects", "", 405, "method_not_allowed"},
		{"project 详情方法", http.MethodPost, "/api/v1/projects/museloop", "", 405, "method_not_allowed"},
		{"archive 方法", http.MethodGet, "/api/v1/projects/museloop/archive", "", 405, "method_not_allowed"},
		{"inbox 方法", http.MethodPost, "/api/v1/inbox", "", 405, "method_not_allowed"},
		{"decide 方法", http.MethodGet, "/api/v1/inbox/" + inboxID + "/decide", "", 405, "method_not_allowed"},
		{"workspaces 方法", http.MethodPost, "/api/v1/workspaces", "", 405, "method_not_allowed"},
		{"clean 方法", http.MethodGet, "/api/v1/workspaces/clean", "", 405, "method_not_allowed"},
		{"brake 方法", http.MethodPost, "/api/v1/costs/brake", "", 405, "method_not_allowed"},
		{"roles 方法", http.MethodPost, "/api/v1/roles", "", 405, "method_not_allowed"},
		// 不存在
		{"未知路径", http.MethodGet, "/api/v1/nope", "", 404, "not_found"},
		{"未知页面路径", http.MethodGet, "/nope", "", 404, "not_found"},
		{"缺工单号", http.MethodGet, "/api/v1/issues/", "", 404, "not_found"},
		{"工单未知动作", http.MethodGet, "/api/v1/issues/file:1/whatever", "", 404, "not_found"},
		{"工单不存在", http.MethodGet, "/api/v1/issues/file:nope", "", 404, "issue_not_found"},
		{"认领不存在", http.MethodPost, "/api/v1/issues/file:nope/claim", "", 404, "issue_not_found"},
		{"释放不存在", http.MethodPost, "/api/v1/issues/file:nope/release", "", 404, "issue_not_found"},
		{"缺运行 ID", http.MethodGet, "/api/v1/runs/", "", 404, "not_found"},
		{"运行未知动作", http.MethodGet, "/api/v1/runs/" + runID + "/whatever", "", 404, "not_found"},
		{"运行不存在", http.MethodGet, "/api/v1/runs/run-nope", "", 404, "run_not_found"},
		{"运行事件不存在", http.MethodGet, "/api/v1/runs/run-nope/events", "", 404, "run_not_found"},
		{"运行日志不存在", http.MethodGet, "/api/v1/runs/run-nope/logs", "", 404, "run_not_found"},
		{"缺项目标识", http.MethodGet, "/api/v1/projects/", "", 404, "not_found"},
		{"项目未知动作", http.MethodGet, "/api/v1/projects/museloop/whatever", "", 404, "not_found"},
		{"项目不存在", http.MethodGet, "/api/v1/projects/nope", "", 404, "project_not_found"},
		{"归档不存在", http.MethodPost, "/api/v1/projects/nope/archive", "", 404, "project_not_found"},
		{"收件箱未知动作", http.MethodGet, "/api/v1/inbox/" + inboxID + "/whatever", "", 404, "not_found"},
		{"收件箱条目不存在", http.MethodPost, "/api/v1/inbox/9999/decide", `{"decision":"approve"}`, 404, "inbox_not_found"},
		// 参数错
		{"health 带参数", http.MethodGet, "/api/v1/health?bogus=1", "", 400, "bad_request"},
		{"建票坏 JSON", http.MethodPost, "/api/v1/issues", `{bad`, 400, "bad_request"},
		{"认领坏 JSON", http.MethodPost, "/api/v1/issues/file:1/claim", `{bad`, 400, "bad_request"},
		{"派工坏 JSON", http.MethodPost, "/api/v1/issues/file:1/dispatch", `{bad`, 400, "bad_request"},
		{"runs limit 非数字", http.MethodGet, "/api/v1/runs?limit=abc", "", 400, "bad_request"},
		{"runs limit 负数", http.MethodGet, "/api/v1/runs?limit=-1", "", 400, "bad_request"},
		{"events since 非数字", http.MethodGet, "/api/v1/runs/" + runID + "/events?since=abc", "", 400, "bad_request"},
		{"inbox state 非法", http.MethodGet, "/api/v1/inbox?state=whatever", "", 400, "bad_request"},
		{"decide 坏 JSON", http.MethodPost, "/api/v1/inbox/" + inboxID + "/decide", `{bad`, 400, "bad_request"},
		{"decide 未知决策", http.MethodPost, "/api/v1/inbox/" + inboxID + "/decide", `{"decision":"whatever"}`, 400, "bad_request"},
		// 校验错
		{"建票空标题", http.MethodPost, "/api/v1/issues", `{"title":"  "}`, 422, "title_required"},
		{"rerun 缺说明", http.MethodPost, "/api/v1/inbox/" + inboxID + "/decide", `{"decision":"rerun"}`, 422, "rerun_note_required"},
		// 状态冲突
		{"释放未认领", http.MethodPost, "/api/v1/issues/file:1/release", "", 409, "issue_not_claimed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertErr(t, tc.method, ts.URL+tc.path, tc.body, tc.status, tc.code)
		})
	}

	// 重复认领 / 重复答复：先造出冲突状态，再断言 409。
	assertOK(t, http.MethodPost, ts.URL+"/api/v1/issues/file:1/claim", `{"holder":"agent:A"}`, 200, "claimed_by")
	assertErr(t, http.MethodPost, ts.URL+"/api/v1/issues/file:1/claim", `{"holder":"agent:B"}`, 409, "issue_already_claimed")
	assertOK(t, http.MethodPost, ts.URL+"/api/v1/inbox/"+inboxID+"/decide", `{"decision":"approve"}`, 200, "state")
	assertErr(t, http.MethodPost, ts.URL+"/api/v1/inbox/"+inboxID+"/decide", `{"decision":"reject"}`, 409, "inbox_already_decided")
}

// 引擎能力未接线时逐个端点返回 503（引擎不可用），而不是空数据假装成功。
func TestEveryEndpointUnavailableWithoutWiring(t *testing.T) {
	ts := newTestServer(t) // 只有引擎自身，没有状态库 / 刹车 / 清理 / 派工 / 角色目录
	cases := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/v1/issues", ""},
		{http.MethodPost, "/api/v1/issues", `{"title":"x"}`},
		{http.MethodGet, "/api/v1/issues/file:1", ""},
		{http.MethodPost, "/api/v1/issues/file:1/claim", ""},
		{http.MethodPost, "/api/v1/issues/file:1/release", ""},
		{http.MethodPost, "/api/v1/issues/file:1/dispatch", ""},
		{http.MethodGet, "/api/v1/runs", ""},
		{http.MethodGet, "/api/v1/runs/run-1", ""},
		{http.MethodGet, "/api/v1/runs/run-1/events", ""},
		{http.MethodGet, "/api/v1/runs/run-1/logs", ""},
		{http.MethodGet, "/api/v1/projects", ""},
		{http.MethodGet, "/api/v1/projects/p", ""},
		{http.MethodPost, "/api/v1/projects/p/archive", ""},
		{http.MethodGet, "/api/v1/inbox", ""},
		{http.MethodPost, "/api/v1/inbox/1/decide", `{"decision":"approve"}`},
		{http.MethodGet, "/api/v1/workspaces", ""},
		{http.MethodPost, "/api/v1/workspaces/clean", ""},
		{http.MethodGet, "/api/v1/costs/brake", ""},
		{http.MethodGet, "/api/v1/roles", ""},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			status, ct, out := requestJSON(t, tc.method, ts.URL+tc.path, tc.body)
			if status != http.StatusServiceUnavailable {
				t.Fatalf("未接线时状态码 = %d，期望 503：%#v", status, out)
			}
			if !strings.HasPrefix(ct, "application/json") {
				t.Errorf("Content-Type = %q，期望 application/json", ct)
			}
			errorField(t, out)
		})
	}
}

// 派工被并发 / 成本刹车拦下时落 429，并带中文原因与下一步（规格-接口 · 错误约定）。
func TestDispatchBrakeAndCapacityContract(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code string
	}{
		{"成本刹车", &scheduler.BrakeBlockedError{Reason: "今日成本 6 美元已超上限 5 美元"}, "cost_braked"},
		{"并发准入", &scheduler.AdmissionBlockedError{Reason: "全局槽位已满"}, "dispatch_capacity"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := NewEngine("contract")
			eng.SetDispatcher(func(context.Context, string, bool) (scheduler.DispatchReport, error) {
				return scheduler.DispatchReport{}, tc.err
			})
			ts := httptest.NewServer(eng.Handler())
			defer ts.Close()
			assertErr(t, http.MethodPost, ts.URL+"/api/v1/issues/file:1/dispatch", "", http.StatusTooManyRequests, tc.code)
		})
	}
}

// 工单来源与状态过滤真的生效（不是把参数吃掉返回全量）。
func TestIssueFilterContract(t *testing.T) {
	ts, st := fullEngine(t)
	ctx := context.Background()
	if _, err := st.SyncIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: "9", Title: "GitHub 票", State: "open", RepoURL: "https://github.com/o/r", Labels: []string{"bug"}},
		Source: "github", Status: "todo", ProjectID: "museloop",
	}); err != nil {
		t.Fatal(err)
	}
	seedIssue(t, st, "1", "文件票", "", "done", nil)

	for _, tc := range []struct {
		query string
		want  int
	}{
		{"?source=github", 1},
		{"?source=file", 1},
		{"?status=done", 1},
		{"?label=bug", 1},
		{"?repo=https://github.com/o/r", 1},
		{"?q=GitHub", 1},
		{"?source=github&status=done", 0},
	} {
		out := assertOK(t, http.MethodGet, ts.URL+"/api/v1/issues"+tc.query, "", 200, "issues")
		if got := len(out["issues"].([]any)); got != tc.want {
			t.Errorf("%s 命中 %d 条，期望 %d", tc.query, got, tc.want)
		}
	}
}
