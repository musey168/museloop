package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/client"
	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/harnesstest"
	"github.com/musey168/museloop/internal/repo"
	"github.com/musey168/museloop/internal/scheduler"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/workspace"
)

func newDispatchTestServer(t *testing.T, e *Engine) (*client.Client, func()) {
	t.Helper()
	ts := httptest.NewServer(e.Handler())
	c := client.New(strings.TrimPrefix(ts.URL, "http://"))
	return c, ts.Close
}

// TestDispatchEndpointContract：HTTP 契约——dry-run 传参、真派工产出、错误映射、方法/可用性。
func TestDispatchEndpointContract(t *testing.T) {
	ctx := context.Background()
	canned := scheduler.DispatchReport{
		Mode: scheduler.DispatchManual, DryRun: true,
		Plan: scheduler.DispatchPlan{IssueID: "file:76", Mode: "manual", RepoPath: "/r", WorkspacePath: "/ws/76", Branch: "feat-76-x", Harness: "codex", Model: "m", Steps: []string{"认领工单 file:76"}},
	}

	t.Run("dry-run", func(t *testing.T) {
		e := NewEngine("test")
		e.SetDispatcher(func(_ context.Context, id string, dryRun bool) (scheduler.DispatchReport, error) {
			rep := canned
			rep.DryRun = dryRun
			return rep, nil
		})
		c, closeFn := newDispatchTestServer(t, e)
		defer closeFn()
		rep, err := c.DispatchIssue(ctx, "file:76", true)
		if err != nil {
			t.Fatalf("派工请求失败：%v", err)
		}
		if !rep.DryRun || rep.Plan.IssueID != "file:76" || rep.Plan.WorkspacePath != "/ws/76" {
			t.Errorf("dry-run 响应不对：%+v", rep)
		}
	})

	t.Run("real", func(t *testing.T) {
		e := NewEngine("test")
		e.SetDispatcher(func(_ context.Context, id string, dryRun bool) (scheduler.DispatchReport, error) {
			return scheduler.DispatchReport{
				Mode: scheduler.DispatchManual, DryRun: dryRun,
				Plan:   scheduler.DispatchPlan{IssueID: id, Mode: "manual"},
				Result: &scheduler.DispatchOutcome{IssueID: id, Branch: "feat-76-x", ThreadID: "t1", PRNumber: 76},
			}, nil
		})
		c, closeFn := newDispatchTestServer(t, e)
		defer closeFn()
		rep, err := c.DispatchIssue(ctx, "file:76", false)
		if err != nil {
			t.Fatalf("派工请求失败：%v", err)
		}
		if rep.Result == nil || rep.Result.IssueID != "file:76" || rep.Result.Branch != "feat-76-x" {
			t.Errorf("真派工响应缺产出：%+v", rep)
		}
	})

	t.Run("not-found", func(t *testing.T) {
		e := NewEngine("test")
		e.SetDispatcher(func(_ context.Context, _ string, _ bool) (scheduler.DispatchReport, error) {
			return scheduler.DispatchReport{}, store.ErrIssueNotFound
		})
		c, closeFn := newDispatchTestServer(t, e)
		defer closeFn()
		_, err := c.DispatchIssue(ctx, "file:999", true)
		var ae *client.APIError
		if !errors.As(err, &ae) || ae.Status != 404 || ae.Code != "issue_not_found" {
			t.Fatalf("未知工单应映射 404 issue_not_found，得到 %v", err)
		}
	})

	t.Run("already-claimed", func(t *testing.T) {
		e := NewEngine("test")
		e.SetDispatcher(func(_ context.Context, _ string, _ bool) (scheduler.DispatchReport, error) {
			return scheduler.DispatchReport{}, &store.ClaimConflict{Holder: "engine:1"}
		})
		c, closeFn := newDispatchTestServer(t, e)
		defer closeFn()
		_, err := c.DispatchIssue(ctx, "file:76", false)
		var ae *client.APIError
		if !errors.As(err, &ae) || ae.Status != 409 || ae.Code != "issue_already_claimed" {
			t.Fatalf("已被认领应映射 409，得到 %v", err)
		}
	})

	t.Run("unavailable", func(t *testing.T) {
		e := NewEngine("test") // 未注入 dispatcher
		c, closeFn := newDispatchTestServer(t, e)
		defer closeFn()
		_, err := c.DispatchIssue(ctx, "file:76", true)
		var ae *client.APIError
		if !errors.As(err, &ae) || ae.Status != 503 {
			t.Fatalf("未注入派工能力应 503，得到 %v", err)
		}
	})

	t.Run("method-not-allowed", func(t *testing.T) {
		e := NewEngine("test")
		e.SetDispatcher(func(_ context.Context, _ string, _ bool) (scheduler.DispatchReport, error) {
			return scheduler.DispatchReport{}, nil
		})
		ts := httptest.NewServer(e.Handler())
		defer ts.Close()
		resp, err := http.Get(ts.URL + "/api/v1/issues/file:76/dispatch")
		if err != nil {
			t.Fatalf("请求失败：%v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("GET 派工应 405，得到 %d", resp.StatusCode)
		}
	})
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v 失败：%v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestDispatchEndpointEndToEnd：真派一张——客户端经真实 HTTP 打到引擎，引擎调 scheduler.Dispatch
// 在真实 git 工作区里用假 driver 跑通到待确认（真 codex 可选，这里用假 driver 证明流程）。
func TestDispatchEndpointEndToEnd(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "musey.db"))
	if err != nil {
		t.Fatalf("打开存储失败：%v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}

	const remote = "https://example.com/museloop/e2e.git"
	repoDir := t.TempDir()
	gitIn(t, repoDir, "init", "-q")
	gitIn(t, repoDir, "config", "user.email", "t@example.com")
	gitIn(t, repoDir, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repoDir, "add", ".")
	gitIn(t, repoDir, "commit", "-q", "-m", "init")
	gitIn(t, repoDir, "remote", "add", "origin", remote)

	tasksDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tasksDir, "76.yaml"),
		[]byte("title: 实现登录\nrepo: "+remote+"\nstate: todo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	loc, err := repo.Load(ctx, []repo.Spec{{Path: repoDir}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}
	wsRoot := filepath.Join(t.TempDir(), "ws")
	rc := scheduler.RunOneConfig{
		Store: st, Locator: loc, TasksDir: tasksDir, WorkspaceRoot: wsRoot,
		Provider: workspace.CodexProvider{Name: "minimax", BaseURL: "https://api.minimaxi.com/v1", Model: "MiniMax-M2.7-highspeed", WireAPI: "responses", EnvKey: "MINIMAX_API_KEY"},
		Holder:   "cli-dispatch:test",
		LeaseTTL: time.Minute,
		NewDriver: func(_ string, _ int) harness.Driver {
			// 派工含两个回合（干活 + 第一层自审，#114）：干活脚本只在第 1 回合跑，
			// 否则自审回合会再提交一次（无改动可提交）而报错。
			turn := 0
			f := harnesstest.New()
			f.OnTurn = func(wsPath string) error {
				turn++
				if turn > 1 {
					return nil
				}
				if err := os.WriteFile(filepath.Join(wsPath, "AGENT.md"), []byte("agent\n"), 0o644); err != nil {
					return err
				}
				gitIn(t, wsPath, "add", "AGENT.md")
				gitIn(t, wsPath, "-c", "user.email=a@b.c", "-c", "user.name=agent", "commit", "-q", "-m", "museloop: agent 提交")
				branch := gitIn(t, wsPath, "rev-parse", "--abbrev-ref", "HEAD")
				if err := os.MkdirAll(filepath.Join(wsPath, ".museloop"), 0o755); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(wsPath, ".museloop", "handoff.json"),
					[]byte(`{"pr_number":76,"repo":"`+remote+`","branch":"`+branch+`"}`), 0o644)
			}
			return f
		},
	}
	e := NewEngine("test")
	e.SetStore(st)
	e.SetDispatcher(func(ctx context.Context, id string, dryRun bool) (scheduler.DispatchReport, error) {
		return scheduler.Dispatch(ctx, rc, scheduler.DispatchOptions{Mode: scheduler.DispatchManual, IssueID: id, DryRun: dryRun})
	})
	c, closeFn := newDispatchTestServer(t, e)
	defer closeFn()

	// 先演练：只出计划、无副作用。
	dry, err := c.DispatchIssue(ctx, "file:76", true)
	if err != nil {
		t.Fatalf("演练失败：%v", err)
	}
	if dry.Plan.RepoPath != repoDir || dry.Plan.Model != "MiniMax-M2.7-highspeed" {
		t.Errorf("演练计划不对：%+v", dry.Plan)
	}
	if _, err := os.Stat(dry.Plan.WorkspacePath); !os.IsNotExist(err) {
		t.Errorf("演练后不应建工作区目录：%v", err)
	}
	t.Logf("HTTP 演练：工单=%s checkout=%s 工作区=%s 分支=%s 模型=%s",
		dry.Plan.IssueID, dry.Plan.RepoPath, dry.Plan.WorkspacePath, dry.Plan.Branch, dry.Plan.Model)

	// 再真派：跑到待确认。
	rep, err := c.DispatchIssue(ctx, "file:76", false)
	if err != nil {
		t.Fatalf("真派工失败：%v", err)
	}
	if rep.Result == nil || rep.Result.IssueID != "file:76" {
		t.Fatalf("真派工应返回产出：%+v", rep)
	}
	t.Logf("HTTP 真派工：工单=%s 工作区=%s 分支=%s 线程=%s PR=#%v",
		rep.Result.IssueID, rep.Result.WorkspacePath, rep.Result.Branch, rep.Result.ThreadID, rep.Result.PRNumber)

	gi, err := st.GetIssue(ctx, "file:76")
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	if gi.Status != "waiting_human" {
		t.Errorf("票应推进到 waiting_human，得到 %q", gi.Status)
	}
}
