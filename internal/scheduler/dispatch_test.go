// @requires-live 依赖本机 git：用真实仓库与真实存储跑「演练只出计划 / 真派一张到待确认」，不用 mock。
package scheduler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/harnesstest"
	"github.com/musey168/museloop/internal/repo"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/workspace"
)

// dispatchFixture 是一套真实环境：真实 store + 真实 checkout + 一张 76.yaml。
type dispatchFixture struct {
	cfg     RunOneConfig
	st      *store.Store
	repoDir string
	wsRoot  string
}

// newDispatchFixture 建真实仓库与存储；driverFactory 决定回合怎么跑（记录是否被造过）。
func newDispatchFixture(t *testing.T, driverFactory func() harness.Driver) dispatchFixture {
	t.Helper()
	ctx := context.Background()
	st := openStore(t)
	const remote = "https://example.com/museloop/e2e.git"
	repoDir := newRepoWithRemote(t, remote)
	tasksDir := t.TempDir()
	writeTask(t, tasksDir, "76", "实现登录", remote)
	wsRoot := filepath.Join(t.TempDir(), "ws")

	loc, err := repo.Load(ctx, []repo.Spec{{Path: repoDir}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}
	cfg := RunOneConfig{
		Store:         st,
		Locator:       loc,
		TasksDir:      tasksDir,
		WorkspaceRoot: wsRoot,
		Provider: workspace.CodexProvider{
			Name: "minimax", BaseURL: "https://api.minimaxi.com/v1",
			Model: "MiniMax-M2.7-highspeed", WireAPI: "responses", EnvKey: "MINIMAX_API_KEY",
		},
		Holder:   "test",
		LeaseTTL: time.Minute,
		NewDriver: func(codexHome string, attempt int) harness.Driver {
			return driverFactory()
		},
	}
	return dispatchFixture{cfg: cfg, st: st, repoDir: repoDir, wsRoot: wsRoot}
}

// TestDispatchDryRunManualNoSideEffects：手动演练只输出真实计划，不认领、不建目录、不造 driver。
func TestDispatchDryRunManualNoSideEffects(t *testing.T) {
	built := false
	fx := newDispatchFixture(t, func() harness.Driver {
		built = true
		return harnesstest.New()
	})
	ctx := context.Background()

	rep, err := Dispatch(ctx, fx.cfg, DispatchOptions{Mode: DispatchManual, IssueID: "file:76", DryRun: true})
	if err != nil {
		t.Fatalf("dry-run 失败：%v", err)
	}
	if !rep.DryRun || rep.Result != nil {
		t.Errorf("演练不应有产出：dryRun=%v result=%+v", rep.DryRun, rep.Result)
	}
	p := rep.Plan
	if p.IssueID != "file:76" || p.Mode != "manual" {
		t.Errorf("计划工单/模式不对：%+v", p)
	}
	if p.RepoPath != fx.repoDir {
		t.Errorf("定位的 checkout 应为 %s，得到 %s", fx.repoDir, p.RepoPath)
	}
	if want := filepath.Join(fx.wsRoot, "76"); p.WorkspacePath != want {
		t.Errorf("工作区路径应为 %s，得到 %s", want, p.WorkspacePath)
	}
	if !strings.HasPrefix(p.Branch, "feat-76") {
		t.Errorf("分支名应以 feat-76 开头，得到 %q", p.Branch)
	}
	if p.Model != "MiniMax-M2.7-highspeed" || len(p.Steps) == 0 {
		t.Errorf("计划应带模型与步骤：model=%q steps=%v", p.Model, p.Steps)
	}
	t.Logf("演练计划：checkout=%s 工作区=%s 分支=%s 模型=%s 步骤=%d 条",
		p.RepoPath, p.WorkspacePath, p.Branch, p.Model, len(p.Steps))

	// 零副作用：票没进库、工作区目录没建、driver 没被造。
	if _, err := fx.st.GetIssue(ctx, "file:76"); !errors.Is(err, store.ErrIssueNotFound) {
		t.Errorf("演练后票不应进库，得到 err=%v", err)
	}
	if _, err := os.Stat(p.WorkspacePath); !os.IsNotExist(err) {
		t.Errorf("演练后不应建工作区目录，stat err=%v", err)
	}
	if built {
		t.Error("演练不应构造 harness driver")
	}
}

// TestDispatchManualClosedLoop：手动真派一张票，用假 driver 跑完整闭环到待确认。
func TestDispatchManualClosedLoop(t *testing.T) {
	const remote = "https://example.com/museloop/e2e.git"
	var sawWS string
	fx := newDispatchFixture(t, func() harness.Driver {
		return newTurnScriptDriver(func(wsPath string) error {
			sawWS = wsPath
			if err := os.WriteFile(filepath.Join(wsPath, "AGENT.md"), []byte("agent\n"), 0o644); err != nil {
				return err
			}
			runGit(t, wsPath, "add", "AGENT.md")
			runGit(t, wsPath, "-c", "user.email=a@b.c", "-c", "user.name=agent", "commit", "-q", "-m", "museloop: agent 提交")
			branch := runGit(t, wsPath, "rev-parse", "--abbrev-ref", "HEAD")
			if err := os.MkdirAll(filepath.Join(wsPath, ".museloop"), 0o755); err != nil {
				return err
			}
			handoff := `{"pr_number":76,"repo":"` + remote + `","branch":"` + branch + `"}`
			return os.WriteFile(filepath.Join(wsPath, ".museloop", "handoff.json"), []byte(handoff), 0o644)
		})
	})
	ctx := context.Background()

	rep, err := Dispatch(ctx, fx.cfg, DispatchOptions{Mode: DispatchManual, IssueID: "file:76"})
	if err != nil {
		t.Fatalf("真派工失败：%v", err)
	}
	if rep.DryRun || rep.Result == nil {
		t.Fatalf("真派工应带产出：%+v", rep)
	}
	if rep.Result.IssueID != "file:76" {
		t.Errorf("产出工单应为 file:76，得到 %q", rep.Result.IssueID)
	}
	if rep.Result.WorkspacePath != sawWS {
		t.Errorf("产出工作区 %q 与回合内 %q 不符", rep.Result.WorkspacePath, sawWS)
	}
	if strings.Contains(rep.Result.Branch, ":") || strings.Contains(rep.Result.Branch, "/") {
		t.Errorf("分支名含非法字符：%q", rep.Result.Branch)
	}
	if rep.Plan.IssueID != "file:76" || rep.Plan.RepoPath != fx.repoDir {
		t.Errorf("真派工后也应带计划：%+v", rep.Plan)
	}
	t.Logf("真派工产出：工单=%s 工作区=%s 分支=%s 线程=%s PR=#%v",
		rep.Result.IssueID, rep.Result.WorkspacePath, rep.Result.Branch, rep.Result.ThreadID, rep.Result.PRNumber)

	gi, err := fx.st.GetIssue(ctx, "file:76")
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	if gi.Status != "waiting_human" {
		t.Errorf("票应推进到 waiting_human，得到 %q", gi.Status)
	}
	if log := runGit(t, fx.repoDir, "log", "--oneline", rep.Result.Branch); !strings.Contains(log, "museloop: agent 提交") {
		t.Errorf("分支 %s 上应有 agent 提交，实际：\n%s", rep.Result.Branch, log)
	}
}

// TestDispatchAutoDryRun：auto 模式（同一编排函数）也能基于真实库出计划，证明 manual/auto 只差选票方式。
func TestDispatchAutoDryRun(t *testing.T) {
	fx := newDispatchFixture(t, func() harness.Driver { return harnesstest.New() })
	ctx := context.Background()

	// auto 从库里挑 todo，先把文件票同步进库。
	if err := syncFileTasks(ctx, fx.st, fx.cfg.TasksDir); err != nil {
		t.Fatalf("同步文件票失败：%v", err)
	}
	rep, err := Dispatch(ctx, fx.cfg, DispatchOptions{Mode: DispatchAuto, DryRun: true})
	if err != nil {
		t.Fatalf("auto 演练失败：%v", err)
	}
	if rep.Plan.IssueID != "file:76" || rep.Plan.Mode != "auto" {
		t.Errorf("auto 计划不对：%+v", rep.Plan)
	}
	t.Logf("auto 演练计划：工单=%s 分支=%s", rep.Plan.IssueID, rep.Plan.Branch)
}

// TestDispatchManualUnknownIssue：手动派一张库里和 tasks 里都没有的票，要点名不存在而不是静默。
func TestDispatchManualUnknownIssue(t *testing.T) {
	fx := newDispatchFixture(t, func() harness.Driver { return harnesstest.New() })
	ctx := context.Background()
	_, err := Dispatch(ctx, fx.cfg, DispatchOptions{Mode: DispatchManual, IssueID: "file:999", DryRun: true})
	if !errors.Is(err, store.ErrIssueNotFound) {
		t.Fatalf("未知工单应返回 ErrIssueNotFound，得到 %v", err)
	}
}

// TestDispatchPlanWorkTypeAndReactions：演练计划带交付类型与默认反应；
// research/ops 默认只剩标签派单，code 全开。这是「按类型开关反应」接缝的可见出口。
func TestDispatchPlanWorkTypeAndReactions(t *testing.T) {
	ctx := context.Background()
	const remote = "https://example.com/museloop/e2e.git"
	repoDir := newRepoWithRemote(t, remote)
	loc, err := repo.Load(ctx, []repo.Spec{{Path: repoDir}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}
	cfg := RunOneConfig{
		Locator:       loc,
		WorkspaceRoot: t.TempDir(),
		Provider:      workspace.CodexProvider{Model: "m"},
	}
	mk := func(id, wt string) store.IssueDetail {
		return store.IssueDetail{Issue: store.Issue{ID: "file:" + id, Identifier: id, Title: "t" + id, WorkType: wt, RepoURL: remote}}
	}

	for _, wt := range []string{"research", "ops"} {
		plan, err := planDispatch(cfg, DispatchManual, mk("1", wt))
		if err != nil {
			t.Fatalf("%s 出计划失败：%v", wt, err)
		}
		if plan.WorkType != wt {
			t.Errorf("计划 WorkType=%q 期望 %q", plan.WorkType, wt)
		}
		if len(plan.Reactions) != 1 || plan.Reactions[0] != string(ReactionLabelCommand) {
			t.Errorf("%s 默认反应应只剩 [label_commands]，得到 %v", wt, plan.Reactions)
		}
		t.Logf("%s 演练：交付类型=%s 默认反应=%v", wt, plan.WorkType, plan.Reactions)
	}

	plan, err := planDispatch(cfg, DispatchManual, mk("2", "code"))
	if err != nil {
		t.Fatalf("code 出计划失败：%v", err)
	}
	if len(plan.Reactions) != len(allReactionKinds) {
		t.Errorf("code 默认反应应全开（%d 类），得到 %v", len(allReactionKinds), plan.Reactions)
	}
	t.Logf("code 演练：默认反应=%v", plan.Reactions)
}
