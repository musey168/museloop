// @requires-live 依赖节点 git：用真实仓库验证 #92 历史 root 清理、本地分支删除与防误删。
package workspace

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/musey168/museloop/internal/store"
)

func containsStr(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// TestCleanHistoricalRootAndBranch：非当前 root（历史 root，由 settings.workspace_roots 发现）里的
// 终态工作区也会被清，且清理后对应的本地 feat 分支被删掉。
func TestCleanHistoricalRootAndBranch(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	st := openStore(t)
	currentRoot := t.TempDir()
	histRoot := t.TempDir()

	seedIssueStatus(t, st, "20", "done")
	wsPath := mustCreateWS(t, st, histRoot, repo, "20") // Create 会把 histRoot 记进 workspace_roots 历史
	ws, ok, err := st.GetWorkspace(ctx, WorkspaceKey("20"))
	if err != nil || !ok {
		t.Fatalf("读工作区登记失败：ok=%v err=%v", ok, err)
	}
	if got := runGit(t, repo, "branch", "--list", ws.Branch); got == "" {
		t.Fatalf("清理前本地分支 %q 应存在", ws.Branch)
	}

	rep, err := Clean(ctx, st, currentRoot, Hooks{})
	if err != nil {
		t.Fatalf("清理失败：%v", err)
	}
	if !containsStr(rep.Roots, histRoot) {
		t.Fatalf("历史 root 应被纳入扫描，Roots=%+v", rep.Roots)
	}
	if len(rep.Removed) != 1 || rep.Removed[0].Path != wsPath {
		t.Fatalf("历史 root 里的终态工作区应被删除，Removed=%+v", rep.Removed)
	}
	if _, statErr := os.Stat(wsPath); !os.IsNotExist(statErr) {
		t.Fatalf("历史 root 工作区目录应被删除：%v", statErr)
	}
	if got := runGit(t, repo, "branch", "--list", ws.Branch); got != "" {
		t.Fatalf("清理后本地 feat 分支应被删除，仍存在：%q", got)
	}
}

// TestCleanHistoricalRootKeepsNonTerminal：历史 root 里非终态工单的工作区原样保留。
func TestCleanHistoricalRootKeepsNonTerminal(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	st := openStore(t)
	currentRoot := t.TempDir()
	histRoot := t.TempDir()

	seedIssueStatus(t, st, "21", "running")
	wsPath := mustCreateWS(t, st, histRoot, repo, "21")

	rep, err := Clean(ctx, st, currentRoot, Hooks{})
	if err != nil {
		t.Fatalf("清理失败：%v", err)
	}
	if len(rep.Removed) != 0 {
		t.Fatalf("非终态工作区不应被删，Removed=%+v", rep.Removed)
	}
	if _, statErr := os.Stat(wsPath); statErr != nil {
		t.Fatalf("非终态工作区目录应保留：%v", statErr)
	}
	reason, ok := skippedReason(rep, wsPath)
	if !ok || !strings.Contains(reason, "未终态") {
		t.Fatalf("应报告未终态跳过，得到 ok=%v reason=%q", ok, reason)
	}
}

// TestCleanDoesNotDeleteUserBranch：清理只删 feat-<工单号> 分支，仓库里无关的用户分支不动。
func TestCleanDoesNotDeleteUserBranch(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	st := openStore(t)
	root := t.TempDir()

	runGit(t, repo, "branch", "topic/user-keep")
	seedIssueStatus(t, st, "22", "closed")
	mustCreateWS(t, st, root, repo, "22")

	if _, err := Clean(ctx, st, root, Hooks{}); err != nil {
		t.Fatalf("清理失败：%v", err)
	}
	if got := runGit(t, repo, "branch", "--list", "topic/user-keep"); got == "" {
		t.Fatalf("用户分支不该被删，仍应存在")
	}
}

// TestIsToolBranch：只认 feat-<工单号> / feat-<工单号>-slug，其余（用户分支）一律不认。
func TestIsToolBranch(t *testing.T) {
	cases := []struct {
		branch, key string
		want        bool
	}{
		{"feat-20", "20", true},
		{"feat-20-ws-20", "20", true},
		{"feat-20-other", "20", true},
		{"feat-2", "20", false},
		{"feature/20", "20", false},
		{"topic/user-keep", "20", false},
		{"main", "20", false},
		{"feat-20", "", false},
	}
	for _, c := range cases {
		if got := isToolBranch(c.branch, c.key); got != c.want {
			t.Errorf("isToolBranch(%q,%q)=%v，期望 %v", c.branch, c.key, got, c.want)
		}
	}
}

// TestKnownWorkspaceRootsGathersSources：当前根 + 项目级根 + settings 历史根都要汇总去重。
func TestKnownWorkspaceRootsGathersSources(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	currentRoot := "/tmp/museloop-current"
	projRoot := "/tmp/museloop-project"
	histRoot := "/tmp/museloop-history"

	if err := st.CreateProject(ctx, store.Project{ID: "p1", Name: "p1", WorkspaceRoot: projRoot, State: "active"}); err != nil {
		t.Fatalf("建项目失败：%v", err)
	}
	if err := st.SetSetting(ctx, workspaceRootsSetting, `["`+histRoot+`","`+currentRoot+`"]`); err != nil {
		t.Fatalf("写历史根失败：%v", err)
	}

	roots, err := knownWorkspaceRoots(ctx, st, currentRoot)
	if err != nil {
		t.Fatalf("汇总根失败：%v", err)
	}
	for _, want := range []string{currentRoot, projRoot, histRoot} {
		if !containsStr(roots, want) {
			t.Errorf("根列表应含 %q，得到 %+v", want, roots)
		}
	}
	// 去重：currentRoot 同时出现在当前与历史里，只能出现一次。
	n := 0
	for _, r := range roots {
		if r == currentRoot {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("当前根重复出现 %d 次，应去重为 1，roots=%+v", n, roots)
	}
}
