// @requires-live 依赖节点 git：用真实仓库与真实 storage 跑「认领→工作区→回合→交接产出」闭环，不用 mock。
package harness_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/harnesstest"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/workspace"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v 失败：%v\n%s", args, err, out)
	}
}

// newRepo 建一个带一次提交的真实 git 仓库，作为节点已有 checkout。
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

// TestFakeDriverClosedLoop 用假 driver 驱动一张票从认领走到交接产出，不需要真 Codex。
// 交接文件的严格字段校验归 #78，这里只验证「文件被产出并读到」这一段接通。
func TestFakeDriverClosedLoop(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)

	id, err := st.CreateBoardIssue(ctx, "实现登录", "")
	if err != nil {
		t.Fatalf("建票失败：%v", err)
	}
	if _, err := st.ClaimIssue(ctx, id, "test-holder", store.DefaultLeaseTTL); err != nil {
		t.Fatalf("认领失败：%v", err)
	}

	w, err := workspace.Create(ctx, st, workspace.Params{
		Root: t.TempDir(),
		// 工作区目录名/分支名用不含来源前缀的编号；来源前缀与目录映射归 #71/#76。
		IssueID:  strings.SplitN(id, ":", 2)[1],
		Title:    "实现登录",
		RepoPath: newRepo(t),
	})
	if err != nil {
		t.Fatalf("建工作区失败：%v", err)
	}

	drv := harnesstest.New()
	drv.Events = []harness.Event{{Type: harness.EventText, Text: "开始干活"}}
	drv.OnTurn = func(wsPath string) error {
		dir := filepath.Join(wsPath, ".museloop")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		handoff := map[string]any{"kind": "code", "pr_number": 42, "repo": "o/r", "branch": w.Branch}
		b, _ := json.Marshal(handoff)
		return os.WriteFile(filepath.Join(dir, "handoff.json"), b, 0o644)
	}

	if err := drv.Start(ctx); err != nil {
		t.Fatalf("Start 失败：%v", err)
	}
	defer drv.Close(ctx)

	th, err := drv.OpenThread(ctx, harness.OpenThreadParams{IssueID: id, WorkspacePath: w.Path})
	if err != nil {
		t.Fatalf("开线程失败：%v", err)
	}

	var events []harness.Event
	res, err := drv.RunTurn(ctx, th, harness.RunTurnParams{
		Prompt:  "请实现登录并提 PR",
		OnEvent: func(e harness.Event) { events = append(events, e) },
	})
	if err != nil {
		t.Fatalf("跑回合失败：%v", err)
	}
	if res.ExitReason != harness.ExitCompleted {
		t.Fatalf("回合退出原因=%q，期望 completed", res.ExitReason)
	}
	if len(events) != 1 {
		t.Fatalf("应收到 1 条回合事件，得到 %d", len(events))
	}

	raw, err := os.ReadFile(filepath.Join(w.Path, ".museloop", "handoff.json"))
	if err != nil {
		t.Fatalf("读交接文件失败（回合应产出交接）：%v", err)
	}
	var handoff map[string]any
	if err := json.Unmarshal(raw, &handoff); err != nil {
		t.Fatalf("交接文件不是合法 JSON：%v", err)
	}
	if handoff["kind"] != "code" || handoff["pr_number"] != float64(42) {
		t.Errorf("交接内容不符：%v", handoff)
	}
	if !strings.HasPrefix(w.Branch, "feat-") {
		t.Errorf("工作区分支名应形如 feat-<工单号>-<slug>，得到 %q", w.Branch)
	}
}
