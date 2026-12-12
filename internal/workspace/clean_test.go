// @requires-live 依赖节点 git：用真实仓库、真实 worktree 与真实 SQLite 验证清理与防误删闸，不用 mock。
package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/store"
)

func seedIssueStatus(t *testing.T, st *store.Store, id, status string) {
	t.Helper()
	if _, err := st.UpsertIssue(context.Background(), store.IssueInput{
		Ticket: model.Ticket{ID: id, Title: "票 " + id},
		Source: "file",
		Status: status,
	}); err != nil {
		t.Fatalf("落库工单 %s 失败：%v", id, err)
	}
}

func mustCreateWS(t *testing.T, st *store.Store, root, repo, issueID string) string {
	t.Helper()
	ws, err := Create(context.Background(), st, Params{
		Root: root, IssueID: WorkspaceKey(issueID), Title: "ws " + issueID, RepoPath: repo,
	})
	if err != nil {
		t.Fatalf("建 %s 工作区失败：%v", issueID, err)
	}
	return ws.Path
}

func skippedReason(rep CleanReport, path string) (string, bool) {
	for _, it := range rep.Skipped {
		if it.Path == path {
			return it.Reason, true
		}
	}
	return "", false
}

// TestCleanOnlyTerminalAndRunsBeforeRemove：只清终态工单的工作区，删前必须先跑 before_remove 钩子。
func TestCleanOnlyTerminalAndRunsBeforeRemove(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	st := openStore(t)
	root := t.TempDir()
	seedIssueStatus(t, st, "7", "done")    // 终态，应清
	seedIssueStatus(t, st, "8", "running") // 非终态，应留
	donePath := mustCreateWS(t, st, root, repo, "7")
	runPath := mustCreateWS(t, st, root, repo, "8")

	marker := filepath.Join(t.TempDir(), "before_remove.log")
	hooks := Hooks{BeforeRemove: "echo removed >> " + marker}

	rep, err := Clean(ctx, st, root, hooks)
	if err != nil {
		t.Fatalf("清理失败：%v", err)
	}

	if len(rep.Removed) != 1 || rep.Removed[0].Path != donePath {
		t.Fatalf("应只删终态工单 %q，实际 Removed=%+v", donePath, rep.Removed)
	}
	if _, err := os.Stat(donePath); !os.IsNotExist(err) {
		t.Fatalf("终态工作区目录应被删除：%v", err)
	}
	if _, err := os.Stat(runPath); err != nil {
		t.Fatalf("非终态工作区目录应保留：%v", err)
	}
	reason, ok := skippedReason(rep, runPath)
	if !ok || !strings.Contains(reason, "未终态") {
		t.Fatalf("非终态工作区应被跳过并说明原因，得到 ok=%v reason=%q", ok, reason)
	}

	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("before_remove 钩子应已运行并写日志：%v", err)
	}
	if !strings.Contains(string(data), "removed") {
		t.Fatalf("钩子日志内容不符：%q", string(data))
	}
	if reg, ok, _ := st.GetWorkspace(ctx, WorkspaceKey("7")); !ok || reg.State != "terminal" {
		t.Fatalf("清理后工作区状态应记为 terminal，得到 %+v ok=%v", reg, ok)
	}
}

// TestCleanAbortsWhenBeforeRemoveFails：before_remove 失败则不删，目录原样保留。
func TestCleanAbortsWhenBeforeRemoveFails(t *testing.T) {
	repo := newRepo(t)
	st := openStore(t)
	root := t.TempDir()
	seedIssueStatus(t, st, "9", "failed")
	wsPath := mustCreateWS(t, st, root, repo, "9")

	rep, err := Clean(context.Background(), st, root, Hooks{BeforeRemove: "exit 3"})
	if err != nil {
		t.Fatalf("清理返回错误：%v", err)
	}
	if len(rep.Removed) != 0 {
		t.Fatalf("钩子失败时不应删除任何目录，Removed=%+v", rep.Removed)
	}
	if _, err := os.Stat(wsPath); err != nil {
		t.Fatalf("钩子失败时目录应保留：%v", err)
	}
	reason, ok := skippedReason(rep, wsPath)
	if !ok || !strings.Contains(reason, "未删除") {
		t.Fatalf("应报告钩子失败未删除，得到 ok=%v reason=%q", ok, reason)
	}
}

// TestCleanSkipsUnanchoredDir：工作区根下没有登记行的目录只提示，绝不删除。
func TestCleanSkipsUnanchoredDir(t *testing.T) {
	repo := newRepo(t)
	st := openStore(t)
	root := t.TempDir()
	seedIssueStatus(t, st, "10", "closed")
	wsPath := mustCreateWS(t, st, root, repo, "10")
	orphan := filepath.Join(root, "orphan-no-anchor")
	if err := os.MkdirAll(orphan, 0o755); err != nil {
		t.Fatal(err)
	}

	rep, err := Clean(context.Background(), st, root, Hooks{})
	if err != nil {
		t.Fatalf("清理失败：%v", err)
	}
	if len(rep.Removed) != 1 || rep.Removed[0].Path != wsPath {
		t.Fatalf("登记在册的终态工作区应被清掉，Removed=%+v", rep.Removed)
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatalf("无锚点目录必须原样保留：%v", err)
	}
	found := false
	for _, p := range rep.Unanchored {
		if p == orphan {
			found = true
		}
	}
	if !found {
		t.Fatalf("无锚点目录应出现在提示列表中，Unanchored=%+v", rep.Unanchored)
	}
}

// TestCleanSkipsPathOutsideRoot：登记路径不在工作区根内时，即便工单终态也不删（防误删闸二）。
func TestCleanSkipsPathOutsideRoot(t *testing.T) {
	st := openStore(t)
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedIssueStatus(t, st, "11", "done")
	if err := st.SaveWorkspace(context.Background(), store.Workspace{
		IssueID: WorkspaceKey("11"), Path: outside, RepoPath: t.TempDir(), Branch: "feat-11",
		State: "active", CreatedAt: "2026-12-12T00:00:00Z", LastUsedAt: "2026-12-12T00:00:00Z",
	}); err != nil {
		t.Fatalf("登记越界工作区失败：%v", err)
	}

	rep, err := Clean(context.Background(), st, root, Hooks{})
	if err != nil {
		t.Fatalf("清理失败：%v", err)
	}
	if len(rep.Removed) != 0 {
		t.Fatalf("路径在根外的工作区不应被删，Removed=%+v", rep.Removed)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep.txt")); err != nil {
		t.Fatalf("根外目录必须原样保留：%v", err)
	}
	reason, ok := skippedReason(rep, outside)
	if !ok || !strings.Contains(reason, "不在工作区根内") {
		t.Fatalf("应报告路径越界跳过，得到 ok=%v reason=%q", ok, reason)
	}
}

// TestCleanSkipsNoIssueAnchor：登记行找不到对应工单时（缺锚点）不删。
func TestCleanSkipsNoIssueAnchor(t *testing.T) {
	st := openStore(t)
	root := t.TempDir()
	dir := filepath.Join(root, "77")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveWorkspace(context.Background(), store.Workspace{
		IssueID: "77", Path: dir, RepoPath: t.TempDir(), Branch: "feat-77",
		State: "active", CreatedAt: "2026-12-12T00:00:00Z", LastUsedAt: "2026-12-12T00:00:00Z",
	}); err != nil {
		t.Fatalf("登记失败：%v", err)
	}

	rep, err := Clean(context.Background(), st, root, Hooks{})
	if err != nil {
		t.Fatalf("清理失败：%v", err)
	}
	if len(rep.Removed) != 0 {
		t.Fatalf("无对应工单时不应删除，Removed=%+v", rep.Removed)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("缺锚点目录必须保留：%v", err)
	}
	reason, ok := skippedReason(rep, dir)
	if !ok || !strings.Contains(reason, "缺锚点") {
		t.Fatalf("应报告缺锚点跳过，得到 ok=%v reason=%q", ok, reason)
	}
}
