// @requires-live 依赖节点 git：用真实仓库验证 worktree 隔离，不用 mock。
package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/musey168/museloop/internal/store"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v 失败：%v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRepo 建一个带一次提交的真实 git 仓库，作为节点已有的 checkout。
func newRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "t@example.com")
	runGit(t, dir, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-q", "-m", "init")
	return dir
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "musey.db"))
	if err != nil {
		t.Fatalf("打开存储失败：%v", err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	return st
}

func TestBranchName(t *testing.T) {
	cases := []struct {
		issue, title, want string
	}{
		{"102", "Brand batch2", "feat-102-brand-batch2"},
		{"71", "Workspace isolation", "feat-71-workspace-isolation"},
		{"5", "!!!", "feat-5"}, // 标题无可用 ASCII 时退化为 feat-<工单号>
		{"7", "10 工作区隔离：每张票一个目录", "feat-7-10"},
	}
	for _, c := range cases {
		if got := BranchName(c.issue, c.title); got != c.want {
			t.Errorf("BranchName(%q,%q)=%q，期望 %q", c.issue, c.title, got, c.want)
		}
	}
	// 空/全非 ASCII 标题不产生尾随分隔符或超长分支名。
	if got := BranchName("9", "   "); got != "feat-9" {
		t.Errorf("空白标题应退化为 feat-9，得到 %q", got)
	}
	long := strings.Repeat("a", 60)
	if slug := Slug(long); len(slug) > 40 {
		t.Errorf("slug 应截断到 40 以内，得到长度 %d", len(slug))
	}
}

// TestWorkspaceKey 校验工作区键的清洗规则：把工单号压成可作为目录名与 git 分支名的一段。
func TestWorkspaceKey(t *testing.T) {
	cases := []struct{ in, want string }{
		{"76", "76"},
		{"file:76", "file-76"},
		{"github:musey168/museloop#3", "github-musey168-museloop-3"},
		{"a b~c", "a-b-c"},
		{"..", "task"},
	}
	for _, c := range cases {
		if got := WorkspaceKey(c.in); got != c.want {
			t.Errorf("WorkspaceKey(%q)=%q，期望 %q", c.in, got, c.want)
		}
	}
}

func TestCreateMakesWorktreeAndRegisters(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	beforeBranch := runGit(t, repo, "rev-parse", "--abbrev-ref", "HEAD")
	root := t.TempDir()
	st := openStore(t)

	ws, err := Create(ctx, st, Params{
		Root: root, IssueID: "71", Title: "Workspace isolation", RepoPath: repo,
	})
	if err != nil {
		t.Fatalf("创建工作区失败：%v", err)
	}

	wantPath := filepath.Join(root, "71")
	if ws.Path != wantPath {
		t.Fatalf("工作区路径应为 %q，得到 %q", wantPath, ws.Path)
	}
	if _, err := os.Stat(filepath.Join(ws.Path, ".git")); err != nil {
		t.Fatalf("工作区应是可用的 git worktree：%v", err)
	}
	if got := runGit(t, ws.Path, "rev-parse", "--abbrev-ref", "HEAD"); got != ws.Branch {
		t.Fatalf("工作区分支应为 %q，得到 %q", ws.Branch, got)
	}
	if ws.Branch != "feat-71-workspace-isolation" {
		t.Fatalf("分支名不符，得到 %q", ws.Branch)
	}

	// 登记落库，字段齐全且状态 active。
	reg, ok, err := st.GetWorkspace(ctx, "71")
	if err != nil || !ok {
		t.Fatalf("应能读回登记：ok=%v err=%v", ok, err)
	}
	if reg != ws {
		t.Fatalf("登记行应等于返回值：%+v vs %+v", reg, ws)
	}
	if reg.State != "active" || reg.RepoPath != repo || reg.Branch != ws.Branch {
		t.Fatalf("登记字段不完整：%+v", reg)
	}

	// 引擎不碰源 checkout：分支没被切走，工作树没被改动。
	if after := runGit(t, repo, "rev-parse", "--abbrev-ref", "HEAD"); after != beforeBranch {
		t.Fatalf("源 checkout 分支不应被切走：前 %q 后 %q", beforeBranch, after)
	}
	if status := runGit(t, repo, "status", "--porcelain"); status != "" {
		t.Fatalf("源 checkout 工作树不应被改动，得到：%q", status)
	}
}

func TestTwoTicketsIsolated(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	root := t.TempDir()
	st := openStore(t)

	a, err := Create(ctx, st, Params{Root: root, IssueID: "101", Title: "alpha", RepoPath: repo})
	if err != nil {
		t.Fatalf("建 101 失败：%v", err)
	}
	b, err := Create(ctx, st, Params{Root: root, IssueID: "102", Title: "beta", RepoPath: repo})
	if err != nil {
		t.Fatalf("建 102 失败：%v", err)
	}
	if a.Path == b.Path {
		t.Fatalf("两票目录不应相同：%q", a.Path)
	}

	// 在一个工作区写文件，另一个工作区与源 checkout 都看不到。
	if err := os.WriteFile(filepath.Join(a.Path, "only-a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(b.Path, "only-a.txt")); !os.IsNotExist(err) {
		t.Fatalf("101 的未提交文件不应出现在 102 的工作区")
	}
	if _, err := os.Stat(filepath.Join(repo, "only-a.txt")); !os.IsNotExist(err) {
		t.Fatalf("101 的未提交文件不应出现在源 checkout")
	}

	// 源仓库能看到两个 linked worktree。
	list := runGit(t, repo, "worktree", "list", "--porcelain")
	if !strings.Contains(list, a.Path) || !strings.Contains(list, b.Path) {
		t.Fatalf("源仓库应挂两个 worktree，实际：\n%s", list)
	}

	// 两张票都登记在库、分支各不同。
	ra, oka, _ := st.GetWorkspace(ctx, "101")
	rb, okb, _ := st.GetWorkspace(ctx, "102")
	if !oka || !okb {
		t.Fatalf("两票都应登记：oka=%v okb=%v", oka, okb)
	}
	if ra.Branch == rb.Branch || ra.Path == rb.Path {
		t.Fatalf("两票分支与目录都应不同：%+v %+v", ra, rb)
	}
}
