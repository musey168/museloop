// @requires-live 依赖节点 git：用真实 SQLite、真实仓库与假 driver 驱动主循环，
// 验证「自动认领派工、回收读交接推进、单跳指标、单线程串行」。不用 mock。
package scheduler

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/harnesstest"
	"github.com/musey168/museloop/internal/repo"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/workspace"
)

// gitRun 在 dir 里跑 git，返回错误而不是调用 t.Fatalf（可能在派工 goroutine 里被调用）。
func gitRun(dir string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git %v 失败：%v\n%s", args, err, out)
	}
	return nil
}

// gitOut 返回 git 命令的 stdout（去空白）；失败返回空串。
func gitOut(dir string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// agentTurn 模拟 agent 在一个回合里干活：写文件、真实提交、写交接文件。
// 返回 error 供 driver 上抛；不依赖 *testing.T，可在 goroutine 里安全调用。
func agentTurn(wsPath, remote string) error {
	if err := os.WriteFile(filepath.Join(wsPath, "AGENT.md"), []byte("agent\n"), 0o644); err != nil {
		return err
	}
	if err := gitRun(wsPath, "add", "AGENT.md"); err != nil {
		return err
	}
	if err := gitRun(wsPath, "-c", "user.email=a@b.c", "-c", "user.name=agent",
		"commit", "-q", "-m", "museloop: agent 提交"); err != nil {
		return err
	}
	branch := gitOut(wsPath, "rev-parse", "--abbrev-ref", "HEAD")
	if err := os.MkdirAll(filepath.Join(wsPath, ".museloop"), 0o755); err != nil {
		return err
	}
	handoff := fmt.Sprintf(`{"pr_number":1,"repo":%q,"branch":%q}`, remote, branch)
	return os.WriteFile(filepath.Join(wsPath, ".museloop", "handoff.json"), []byte(handoff), 0o644)
}

// loopTestConfig 组一个跑主循环所需的最小真配置（真 SQLite + 真仓库 + 假 driver）。
func loopTestConfig(t *testing.T, st *store.Store, remote, tasksDir, wsRoot string, onTurn func(string) error) RunOneConfig {
	t.Helper()
	repoDir := newRepoWithRemote(t, remote)
	loc, err := repo.Load(context.Background(), []repo.Spec{{Path: repoDir}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}
	return RunOneConfig{
		Store:         st,
		Locator:       loc,
		TasksDir:      tasksDir,
		WorkspaceRoot: wsRoot,
		Provider: workspace.CodexProvider{
			Name: "minimax", BaseURL: "https://api.minimaxi.com/v1",
			Model: "MiniMax-M2.7-highspeed", WireAPI: "responses", EnvKey: "MINIMAX_API_KEY",
		},
		Holder:   "loop-test",
		LeaseTTL: time.Minute,
		NewDriver: func(codexHome string, attempt int) harness.Driver {
			f := harnesstest.New()
			f.OnTurn = func(wsPath string) error {
				if onTurn != nil {
					if err := onTurn(wsPath); err != nil {
						return err
					}
				}
				return agentTurn(wsPath, remote)
			}
			return f
		},
	}
}

// loopRunUntil 跑主循环直到 cond 成立就停：用「等条件成立」代替「等固定时长」。
//
// 为什么这么改：这些用例原来用 1 秒 / 800ms 的固定预算收尾。固定预算把「真实活」
// （建 worktree、跑门禁、算指纹、读交接）的耗时也压进预算里，机器负载高时活跑不完，
// 票还停在 claimed，用例就误报失败——已实测复现（负载下 file:2 与 file:3~5 停在 claimed）。
// 改成等条件成立后，耗时只取决于行为本身；deadline 只是兜底（条件迟迟不成立才判失败）。
func loopRunUntil(t *testing.T, loop *Loop, deadline time.Duration, cond func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		loop.Run(ctx)
	}()
	expired := time.After(deadline)
	for {
		if cond() {
			break
		}
		select {
		case <-expired:
			cancel()
			<-done
			t.Fatalf("等待主循环达成目标状态超时（%s）", deadline)
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	<-done
}

// allSettled 报告这些票是否都已走到终态（waiting_human / done / failed / closed）。
//
// 等终态而不是只等 waiting_human：票真跑挂了（failed）时也该结束等待，
// 让原来的断言照常报出真实状态（"应推进到 waiting_human，得到 failed"），
// 而不是干等到超时、报一句没头没脑的等待超时。
func allSettled(ctx context.Context, st *store.Store, ids ...string) bool {
	for _, id := range ids {
		gi, err := st.GetIssue(ctx, id)
		if err != nil {
			return false
		}
		switch gi.Status {
		case "waiting_human", "done", "failed", "closed":
		default:
			return false
		}
	}
	return true
}

// rendezvous 返回一个「等 n 个 agent 同时在跑」的会合函数：第 n 个到达时放行所有人。
//
// 用在「峰值应达到 N」的断言上：计数先加、再会合，保证第二个 agent 的计数发生在第一个
// agent 减计数之前，峰值就不再取决于机器负载下的调度快慢。上限坏掉时只有一个人会来，
// 等超时才放行，峰值断言照常报红（绝不挂死）。
func rendezvous(n int, timeout time.Duration) func() {
	var arrived int32
	release := make(chan struct{})
	var once sync.Once
	return func() {
		if int(atomic.AddInt32(&arrived, 1)) >= n {
			once.Do(func() { close(release) })
		}
		select {
		case <-release:
		case <-time.After(timeout):
		}
	}
}

// 默认每 30 秒一跳、默认全局并发上限 10（docs/功能规格.md F10）。
func TestLoopDefaults(t *testing.T) {
	cfg := RunOneConfig{
		Store: &store.Store{}, Locator: &repo.Locator{},
		TasksDir: "/tmp/tasks", WorkspaceRoot: "/tmp/ws",
		NewDriver: func(string, int) harness.Driver { return harnesstest.New() },
	}
	loop, err := NewLoop(LoopConfig{RunOne: cfg})
	if err != nil {
		t.Fatalf("NewLoop 失败：%v", err)
	}
	if loop.interval != 30*time.Second {
		t.Errorf("默认每跳间隔应为 30s，得到 %s", loop.interval)
	}
	if loop.limiter.GlobalMax() != 10 {
		t.Errorf("默认全局并发上限应为 10，得到 %d", loop.limiter.GlobalMax())
	}

	// 可配：显式给间隔与上限时按配置生效。
	loop2, err := NewLoop(LoopConfig{RunOne: cfg, Interval: 5 * time.Second, Concurrency: LimiterConfig{GlobalMax: 3}})
	if err != nil {
		t.Fatalf("NewLoop 失败：%v", err)
	}
	if loop2.interval != 5*time.Second || loop2.limiter.GlobalMax() != 3 {
		t.Errorf("可配间隔/上限未生效：interval=%s max=%d", loop2.interval, loop2.limiter.GlobalMax())
	}
}

// 一张新票不用人碰：主循环一跳认领派工、回收阶段读交接把它推进到待确认；同时记录单跳指标。
func TestLoopAutoDispatchAndMetrics(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const remote = "https://example.com/museloop/loop.git"
	tasksDir := t.TempDir()
	writeTask(t, tasksDir, "1", "自动派工", remote)
	wsRoot := filepath.Join(t.TempDir(), "ws")

	loop, err := NewLoop(LoopConfig{RunOne: loopTestConfig(t, st, remote, tasksDir, wsRoot, nil)})
	if err != nil {
		t.Fatalf("NewLoop 失败：%v", err)
	}

	// 第一跳：同步 + 认领 + 派工（回合同步跑完，交接文件落盘）。等派工 goroutine 收尾。
	loop.Tick(ctx)
	loop.wg.Wait()
	// 第二跳：回收阶段读交接，把票推进到待确认。
	loop.Tick(ctx)

	gi, err := st.GetIssue(ctx, "file:1")
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	if gi.Status != "waiting_human" {
		t.Fatalf("新票应被自动推进到 waiting_human，得到 %q", gi.Status)
	}
	if gi.ClaimedBy != "" {
		t.Errorf("推进待确认后应释放认领，得到 %q", gi.ClaimedBy)
	}

	// 单跳耗时指标可查。
	snap := loop.Metrics().Snapshot()
	if snap.Ticks != 2 {
		t.Errorf("应记录 2 跳，得到 %d", snap.Ticks)
	}
	if snap.Dispatches != 1 {
		t.Errorf("应累计派工 1 张，得到 %d", snap.Dispatches)
	}
	if snap.LastDurationMs <= 0 || snap.AvgDurationMs <= 0 {
		t.Errorf("单跳耗时应被记录且为正：last=%f avg=%f", snap.LastDurationMs, snap.AvgDurationMs)
	}
	if len(snap.Samples) != 2 {
		t.Errorf("应有 2 条耗时采样，得到 %d", len(snap.Samples))
	}
	t.Logf("指标：跳数=%d 派工=%d 末次耗时=%.3fms 平均=%.3fms",
		snap.Ticks, snap.Dispatches, snap.LastDurationMs, snap.AvgDurationMs)
}

// 回收阶段读交接：一张遗留 claimed 票（模拟回合已跑完但没来得及推进），一跳后推进到待确认。
func TestLoopReclaimAdvancesFromHandoff(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const remote = "https://example.com/museloop/reclaim.git"
	tasksDir := t.TempDir() // 空目录：本跳没有可做票，只测回收
	wsRoot := filepath.Join(t.TempDir(), "ws")

	// 造一张遗留 claimed 票 + 已有交接文件的工作区。
	writeTask(t, tasksDir, "5", "遗留票", remote)
	cfg := loopTestConfig(t, st, remote, tasksDir, wsRoot, nil)
	if err := syncFileTasks(ctx, st, tasksDir); err != nil {
		t.Fatalf("同步失败：%v", err)
	}
	if _, err := st.ClaimIssue(ctx, "file:5", "previous-run", time.Hour); err != nil {
		t.Fatalf("认领失败：%v", err)
	}
	wsPath := filepath.Join(wsRoot, workspace.WorkspaceKey("5"))
	if err := os.MkdirAll(filepath.Join(wsPath, ".museloop"), 0o755); err != nil {
		t.Fatal(err)
	}
	handoff := fmt.Sprintf(`{"pr_number":5,"repo":%q,"branch":"feat-5"}`, remote)
	if err := os.WriteFile(filepath.Join(wsPath, ".museloop", "handoff.json"), []byte(handoff), 0o644); err != nil {
		t.Fatal(err)
	}

	loop, err := NewLoop(LoopConfig{RunOne: cfg})
	if err != nil {
		t.Fatalf("NewLoop 失败：%v", err)
	}
	loop.Tick(ctx)

	gi, err := st.GetIssue(ctx, "file:5")
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	if gi.Status != "waiting_human" {
		t.Fatalf("读交接后应推进到 waiting_human，得到 %q", gi.Status)
	}
}

// 单线程串行：默认派工上限 1，两张票排队跑，任一时刻同时只有一个 agent 在干。
func TestLoopSerialDispatch(t *testing.T) {
	st := openStore(t)
	const remote = "https://example.com/museloop/serial.git"
	tasksDir := t.TempDir()
	writeTask(t, tasksDir, "1", "串行甲", remote)
	writeTask(t, tasksDir, "2", "串行乙", remote)
	wsRoot := filepath.Join(t.TempDir(), "ws")

	var cur, maxSeen int32
	onTurn := func(string) error {
		n := atomic.AddInt32(&cur, 1)
		for {
			old := atomic.LoadInt32(&maxSeen)
			if n <= old || atomic.CompareAndSwapInt32(&maxSeen, old, n) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		atomic.AddInt32(&cur, -1)
		return nil
	}

	loop, err := NewLoop(LoopConfig{
		RunOne:      loopTestConfig(t, st, remote, tasksDir, wsRoot, onTurn),
		Interval:    10 * time.Millisecond,
		Concurrency: LimiterConfig{GlobalMax: 1},
	})
	if err != nil {
		t.Fatalf("NewLoop 失败：%v", err)
	}

	// 等两张票都跑完（而不是等固定时长）：固定 800ms 预算在机器负载高时活跑不完，
	// 票还停在 claimed 就误报失败。峰值断言本身不受影响：上限 1 时同时只可能有 1 个。
	loopRunUntil(t, loop, 2*time.Minute, func() bool {
		return loop.Metrics().Snapshot().Dispatches >= 2 &&
			allSettled(context.Background(), st, "file:1", "file:2")
	})

	if got := atomic.LoadInt32(&maxSeen); got != 1 {
		t.Errorf("默认串行派工，同时最多应只有 1 个 agent，实测峰值 %d", got)
	}
	for _, id := range []string{"file:1", "file:2"} {
		gi, err := st.GetIssue(context.Background(), id)
		if err != nil {
			t.Fatalf("查工单 %s 失败：%v", id, err)
		}
		if gi.Status != "waiting_human" {
			t.Errorf("工单 %s 应推进到 waiting_human，得到 %q", id, gi.Status)
		}
	}
	snap := loop.Metrics().Snapshot()
	if snap.Dispatches != 2 {
		t.Errorf("应累计派工 2 张，得到 %d", snap.Dispatches)
	}
	t.Logf("串行：峰值并发=%d 跳数=%d 派工=%d", atomic.LoadInt32(&maxSeen), snap.Ticks, snap.Dispatches)
}
