package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/store"
)

func seedProject(t *testing.T, st *store.Store, id, name string, budgetUSD float64, repoURL string) {
	t.Helper()
	ctx := context.Background()
	if err := st.CreateProject(ctx, store.Project{ID: id, Name: name, Budget: store.ProjectBudget{DailyUSD: budgetUSD}}); err != nil {
		t.Fatalf("建项目失败：%v", err)
	}
	if repoURL != "" {
		if err := st.BindRepo(ctx, id, repoURL, "/w/"+id, "default"); err != nil {
			t.Fatalf("绑仓库失败：%v", err)
		}
	}
}

func seedProjectIssue(t *testing.T, st *store.Store, ticketID, projectID, status, repoURL string) {
	t.Helper()
	_, err := st.SyncIssue(context.Background(), store.IssueInput{
		Ticket:    model.Ticket{ID: ticketID, Title: "票 " + ticketID, State: "open", RepoURL: repoURL},
		Source:    "file",
		Status:    status,
		ProjectID: projectID,
	})
	if err != nil {
		t.Fatalf("落库工单失败：%v", err)
	}
}

func projectByID(t *testing.T, body map[string]any, id string) map[string]any {
	t.Helper()
	items, ok := body["projects"].([]any)
	if !ok {
		t.Fatalf("响应缺少 projects 数组：%#v", body)
	}
	for _, it := range items {
		m := it.(map[string]any)
		if m["id"] == id {
			return m
		}
	}
	t.Fatalf("列表找不到项目 %s：%#v", id, items)
	return nil
}

func TestProjectListOverHTTPAggregates(t *testing.T) {
	ts, st := newIssueServer(t)
	seedProject(t, st, "museloop", "主项目", 10, "https://github.com/musey168/museloop")
	seedProject(t, st, "musey-work", "工作项目", 5, "https://github.com/musey168/musey-work")
	seedProjectIssue(t, st, "1", "museloop", "running", "")
	seedProjectIssue(t, st, "2", "musey-work", "todo", "")
	// runs 表已由迁移 009 建好（#91）：在跑数按运行统计，造一条在跑运行对应 running 票。
	if _, err := st.StartRun(context.Background(), store.Run{IssueID: "file:1", ProjectID: "museloop", Status: store.RunRunning}); err != nil {
		t.Fatalf("造在跑运行失败：%v", err)
	}

	status, body := getJSON(t, ts.URL+"/api/v1/projects")
	if status != http.StatusOK {
		t.Fatalf("项目列表状态码 = %d，期望 200", status)
	}
	p1 := projectByID(t, body, "museloop")
	if p1["running_count"].(float64) != 1 || p1["issue_count"].(float64) != 1 {
		t.Errorf("museloop 在跑/工单数应为 1/1：%#v", p1)
	}
	if p1["cost_today_usd"].(float64) != 0 || p1["budget_remaining_usd"].(float64) != 10 {
		t.Errorf("museloop 今日成本/预算余量应为 0/10：%#v", p1)
	}
	p2 := projectByID(t, body, "musey-work")
	if p2["running_count"].(float64) != 0 || p2["budget_remaining_usd"].(float64) != 5 {
		t.Errorf("musey-work 聚合不对：%#v", p2)
	}
}

func TestProjectArchiveOverHTTP(t *testing.T) {
	ts, st := newIssueServer(t)
	seedProject(t, st, "museloop", "主项目", 0, "https://github.com/musey168/museloop")
	seedProject(t, st, "musey-work", "工作项目", 0, "https://github.com/musey168/musey-work")
	seedProjectIssue(t, st, "1", "museloop", "done", "")

	resp, err := http.Post(ts.URL+"/api/v1/projects/museloop/archive", "application/json", nil)
	if err != nil {
		t.Fatalf("归档请求失败：%v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("归档状态码 = %d，期望 200", resp.StatusCode)
	}
	var archived map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&archived)
	if archived["state"] != "archived" {
		t.Errorf("归档后状态应为 archived：%#v", archived)
	}

	// 默认列表只剩未归档项目。
	_, body := getJSON(t, ts.URL+"/api/v1/projects")
	if items := body["projects"].([]any); len(items) != 1 {
		t.Errorf("默认列表应只剩 1 个项目，得到 %d", len(items))
	}
	// 带归档能查到。
	_, all := getJSON(t, ts.URL+"/api/v1/projects?include_archived=1")
	if items := all["projects"].([]any); len(items) != 2 {
		t.Errorf("含归档应 2 个项目，得到 %d", len(items))
	}
	// 历史工单仍可按项目查。
	_, ib := getJSON(t, ts.URL+"/api/v1/issues?project=museloop")
	if items := ib["issues"].([]any); len(items) != 1 {
		t.Errorf("归档后历史工单仍应可查，得到 %d", len(items))
	}
}

// 项目详情 / 归档与列表共用同一套字段：脚本与界面只解析一种形状（#126）。
func TestProjectDetailAndListShareShape(t *testing.T) {
	ts, st := newIssueServer(t)
	seedProject(t, st, "museloop", "主项目", 10, "https://github.com/musey168/museloop")
	seedProjectIssue(t, st, "1", "museloop", "done", "")

	// 详情与列表同一套字段（在跑数、今日成本、预算余量），界面与脚本不必分两套解析。
	status, detail := getJSON(t, ts.URL+"/api/v1/projects/museloop")
	if status != http.StatusOK {
		t.Fatalf("项目详情状态码 = %d，期望 200", status)
	}
	_, list := getJSON(t, ts.URL+"/api/v1/projects")
	item := projectByID(t, list, "museloop")
	for key, want := range item {
		got, ok := detail[key]
		if !ok {
			t.Errorf("项目详情缺少列表里的字段 %q：%#v", key, detail)
			continue
		}
		if !equalJSONValue(got, want) {
			t.Errorf("项目详情字段 %q = %#v，列表为 %#v", key, got, want)
		}
	}

	// 归档返回体同样带聚合字段。
	status, archived := postJSON(t, ts.URL+"/api/v1/projects/museloop/archive", "")
	if status != http.StatusOK {
		t.Fatalf("归档状态码 = %d，期望 200", status)
	}
	for _, key := range []string{"issue_count", "running_count", "cost_today_usd", "budget_remaining_usd", "repos", "braked"} {
		if _, ok := archived[key]; !ok {
			t.Errorf("归档响应缺少字段 %q：%#v", key, archived)
		}
	}
}

// equalJSONValue 比较两个 JSON 解出来的值（数组/对象逐层比）。
func equalJSONValue(a, b any) bool {
	ab, err := json.Marshal(a)
	if err != nil {
		return false
	}
	bb, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return string(ab) == string(bb)
}

func TestProjectNotFoundOverHTTP(t *testing.T) {
	ts, _ := newIssueServer(t)
	status, body := getJSON(t, ts.URL+"/api/v1/projects/nope")
	if status != http.StatusNotFound {
		t.Fatalf("未知项目详情状态码 = %d，期望 404", status)
	}
	if e := errorField(t, body); e["code"] != "project_not_found" {
		t.Errorf("错误码 = %v，期望 project_not_found", e["code"])
	}
	resp, err := http.Post(ts.URL+"/api/v1/projects/nope/archive", "application/json", nil)
	if err != nil {
		t.Fatalf("归档未知项目请求失败：%v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("归档未知项目状态码 = %d，期望 404", resp.StatusCode)
	}
}
