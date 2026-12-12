package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/workspace"
)

func TestWorkspaceListOverHTTP(t *testing.T) {
	ts, st := newIssueServer(t)
	seedIssue(t, st, "92", "工作区管理", "", "done", nil)
	if err := st.SaveWorkspace(context.Background(), store.Workspace{
		IssueID: "92", Path: "/ws/92", RepoPath: "/repo", Branch: "feat-92",
		State: "active", CreatedAt: "2026-12-12T00:00:00Z", LastUsedAt: "2026-12-12T00:00:00Z",
	}); err != nil {
		t.Fatalf("登记工作区失败：%v", err)
	}

	status, body := getJSON(t, ts.URL+"/api/v1/workspaces")
	if status != http.StatusOK {
		t.Fatalf("工作区列表状态码 = %d，期望 200", status)
	}
	items, ok := body["workspaces"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("应返回 1 个工作区，得到 %#v", body["workspaces"])
	}
	m := items[0].(map[string]any)
	if m["issue_id"] != "92" || m["branch"] != "feat-92" || m["path"] != "/ws/92" {
		t.Errorf("工作区字段不符：%#v", m)
	}
	if m["issue_status"] != "done" || m["title"] != "工作区管理" {
		t.Errorf("应把工作区映射回工单状态与标题：%#v", m)
	}
}

func TestWorkspaceCleanUnavailableWhenNotWired(t *testing.T) {
	ts, _ := newIssueServer(t)
	resp, err := http.Post(ts.URL+"/api/v1/workspaces/clean", "application/json", nil)
	if err != nil {
		t.Fatalf("请求失败：%v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("未接入清理能力时应返回 503，得到 %d", resp.StatusCode)
	}
}

// 空工作区列表必须是 []，不是 null：脚本可直接遍历（#126）。
func TestWorkspaceListEmptyIsArray(t *testing.T) {
	ts, _ := newIssueServer(t)
	status, body := getJSON(t, ts.URL+"/api/v1/workspaces")
	if status != http.StatusOK {
		t.Fatalf("工作区列表状态码 = %d，期望 200", status)
	}
	items, ok := body["workspaces"].([]any)
	if !ok || len(items) != 0 {
		t.Fatalf("空工作区应返回 []：%#v", body["workspaces"])
	}
}

func TestWorkspaceCleanCallsInjectedCleaner(t *testing.T) {
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "musey.db"))
	if err != nil {
		t.Fatalf("打开存储失败：%v", err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	eng := NewEngine("test")
	eng.SetStore(st)
	eng.SetWorkspaceCleaner(func(context.Context) (workspace.CleanReport, error) {
		return workspace.CleanReport{
			Root:       "/ws",
			Removed:    []workspace.CleanItem{{IssueID: "92", Path: "/ws/92"}},
			Unanchored: []string{"/ws/orphan"},
		}, nil
	})
	ts := httptest.NewServer(eng.Handler())
	t.Cleanup(ts.Close)

	resp, err := http.Post(ts.URL+"/api/v1/workspaces/clean", "application/json", nil)
	if err != nil {
		t.Fatalf("请求失败：%v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("清理接口状态码 = %d，期望 200", resp.StatusCode)
	}
	var rep workspace.CleanReport
	if err := json.NewDecoder(resp.Body).Decode(&rep); err != nil {
		t.Fatalf("响应不是合法 JSON：%v", err)
	}
	if rep.Root != "/ws" || len(rep.Removed) != 1 || rep.Removed[0].IssueID != "92" {
		t.Fatalf("清理报告不符：%+v", rep)
	}
}
