// @requires-live 依赖节点 git：真实 SQLite + 真实 worktree + 假 driver 驱动主循环，
// 验证并发四层准入在真调度下的峰值与隔离，不用 mock（docs/功能规格.md F10）。
package scheduler

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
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

// raiseMax 把 *max 提升到 n（CAS 循环），返回提升后的值。
func raiseMax(max *int32, n int32) int32 {
	for {
		old := atomic.LoadInt32(max)
		if n <= old || atomic.CompareAndSwapInt32(max, old, n) {
			return atomic.LoadInt32(max)
		}
	}
}

// 全局上限改 2、投 5 张票：同时在跑的 agent 峰值必须 ≤ 2，且 5 张最终都推进到待确认。
func TestLoopGlobalLimitPeak(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const remote = "https://example.com/museloop/peak.git"
	tasksDir := t.TempDir()
	for i := 1; i <= 5; i++ {
		writeTask(t, tasksDir, strconv.Itoa(i), fmt.Sprintf("峰值票%d", i), remote)
	}
	wsRoot := filepath.Join(t.TempDir(), "ws")

	var cur, peak int32
	meet := rendezvous(2, 30*time.Second)
	onTurn := func(string) error {
		raiseMax(&peak, atomic.AddInt32(&cur, 1))
		meet() // 等第二个 agent 进场：峰值断言不依赖机器负载下的调度快慢
		time.Sleep(40 * time.Millisecond)
		atomic.AddInt32(&cur, -1)
		return nil
	}
	loop, err := NewLoop(LoopConfig{
		RunOne:      loopTestConfig(t, st, remote, tasksDir, wsRoot, onTurn),
		Interval:    10 * time.Millisecond,
		Concurrency: LimiterConfig{GlobalMax: 2},
	})
	if err != nil {
		t.Fatalf("NewLoop 失败：%v", err)
	}

	// 等 5 张票都跑完（而不是等固定 1 秒）：固定预算在负载高时活跑不完，票停在 claimed 就误报失败。
	loopRunUntil(t, loop, 3*time.Minute, func() bool {
		return loop.Metrics().Snapshot().Dispatches >= 5 &&
			allSettled(ctx, st, "file:1", "file:2", "file:3", "file:4", "file:5")
	})

	if got := atomic.LoadInt32(&peak); got > 2 {
		t.Fatalf("全局上限 2 时在跑峰值不应超过 2，实测 %d", got)
	} else if got != 2 {
		t.Fatalf("应能同时跑满 2 个（证明上限生效而非串行），实测峰值 %d", got)
	}
	for i := 1; i <= 5; i++ {
		gi, err := st.GetIssue(ctx, "file:"+strconv.Itoa(i))
		if err != nil {
			t.Fatalf("查工单 file:%d 失败：%v", i, err)
		}
		if gi.Status != "waiting_human" {
			t.Errorf("工单 file:%d 应推进到 waiting_human，得到 %q", i, gi.Status)
		}
	}
	if snap := loop.Metrics().Snapshot(); snap.Dispatches != 5 {
		t.Errorf("应累计派工 5 张，得到 %d", snap.Dispatches)
	}
	t.Logf("全局上限 2、5 张票：峰值并发=%d，累计派工=%d", atomic.LoadInt32(&peak), loop.Metrics().Snapshot().Dispatches)
}

// 按状态分桶：状态桶 todo=1，即使全局 10，同时在跑也不超过 1。
func TestLoopStateBucketLimit(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const remote = "https://example.com/museloop/state.git"
	tasksDir := t.TempDir()
	for i := 1; i <= 3; i++ {
		writeTask(t, tasksDir, strconv.Itoa(i), fmt.Sprintf("状态桶票%d", i), remote)
	}
	wsRoot := filepath.Join(t.TempDir(), "ws")

	var cur, peak int32
	onTurn := func(string) error {
		raiseMax(&peak, atomic.AddInt32(&cur, 1))
		time.Sleep(40 * time.Millisecond)
		atomic.AddInt32(&cur, -1)
		return nil
	}
	loop, err := NewLoop(LoopConfig{
		RunOne:      loopTestConfig(t, st, remote, tasksDir, wsRoot, onTurn),
		Interval:    10 * time.Millisecond,
		Concurrency: LimiterConfig{GlobalMax: 10, PerStateMax: map[string]int{"todo": 1}},
	})
	if err != nil {
		t.Fatalf("NewLoop 失败：%v", err)
	}
	// 等 3 张票都跑完（而不是等固定 1 秒）。
	loopRunUntil(t, loop, 3*time.Minute, func() bool {
		return loop.Metrics().Snapshot().Dispatches >= 3 &&
			allSettled(ctx, st, "file:1", "file:2", "file:3")
	})

	if got := atomic.LoadInt32(&peak); got != 1 {
		t.Fatalf("状态桶 todo=1 时峰值并发应为 1，实测 %d", got)
	}
	t.Logf("状态桶 todo=1、3 张票：峰值并发=%d，累计派工=%d", peak, loop.Metrics().Snapshot().Dispatches)
}

// 每台主机单独上限：主机上限 1，即使全局 10，同时在跑也不超过 1。
func TestLoopPerHostLimit(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const remote = "https://example.com/museloop/host.git"
	tasksDir := t.TempDir()
	for i := 1; i <= 3; i++ {
		writeTask(t, tasksDir, strconv.Itoa(i), fmt.Sprintf("主机票%d", i), remote)
	}
	wsRoot := filepath.Join(t.TempDir(), "ws")

	var cur, peak int32
	onTurn := func(string) error {
		raiseMax(&peak, atomic.AddInt32(&cur, 1))
		time.Sleep(40 * time.Millisecond)
		atomic.AddInt32(&cur, -1)
		return nil
	}
	loop, err := NewLoop(LoopConfig{
		RunOne:      loopTestConfig(t, st, remote, tasksDir, wsRoot, onTurn),
		Interval:    10 * time.Millisecond,
		Concurrency: LimiterConfig{GlobalMax: 10, PerHostMax: 1},
	})
	if err != nil {
		t.Fatalf("NewLoop 失败：%v", err)
	}
	// 等 3 张票都跑完（而不是等固定 1 秒）。
	loopRunUntil(t, loop, 3*time.Minute, func() bool {
		return loop.Metrics().Snapshot().Dispatches >= 3 &&
			allSettled(ctx, st, "file:1", "file:2", "file:3")
	})

	if got := atomic.LoadInt32(&peak); got != 1 {
		t.Fatalf("主机上限 1 时峰值并发应为 1，实测 %d", got)
	}
	t.Logf("主机上限 1、3 张票：峰值并发=%d，累计派工=%d", peak, loop.Metrics().Snapshot().Dispatches)
}

// 两个项目各自上限 1、全局 10：一个项目用满自己槽位不阻塞另一个，两个项目能同时各跑 1 个。
func TestLoopTwoProjectIsolation(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const remoteA = "https://example.com/museloop/proj-a.git"
	const remoteB = "https://example.com/museloop/proj-b.git"
	repoDirA := newRepoWithRemote(t, remoteA)
	repoDirB := newRepoWithRemote(t, remoteB)

	if err := st.CreateProject(ctx, store.Project{ID: "proj-a", Name: "甲项目", MaxConcurrent: 1}); err != nil {
		t.Fatalf("建项目 A 失败：%v", err)
	}
	if err := st.CreateProject(ctx, store.Project{ID: "proj-b", Name: "乙项目", MaxConcurrent: 1}); err != nil {
		t.Fatalf("建项目 B 失败：%v", err)
	}
	if err := st.BindRepo(ctx, "proj-a", remoteA, repoDirA, "default"); err != nil {
		t.Fatalf("绑定 A 仓库失败：%v", err)
	}
	if err := st.BindRepo(ctx, "proj-b", remoteB, repoDirB, "default"); err != nil {
		t.Fatalf("绑定 B 仓库失败：%v", err)
	}

	loc, err := repo.Load(ctx, []repo.Spec{{Path: repoDirA}, {Path: repoDirB}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}

	tasksDir := t.TempDir()
	writeTask(t, tasksDir, "1", "甲项目票", remoteA)
	writeTask(t, tasksDir, "2", "乙项目票", remoteB)
	wsRoot := filepath.Join(t.TempDir(), "ws")

	// 工作区分目录名是清洗后的工单号：1→甲项目，2→乙项目。
	projOf := map[string]string{"1": "proj-a", "2": "proj-b"}
	var mu sync.Mutex
	cur := map[string]int{}
	perPeak := map[string]int{}
	var overall, overallPeak int32
	meet := rendezvous(2, 30*time.Second)
	onTurn := func(wsPath string) error {
		proj := projOf[filepath.Base(wsPath)]
		raiseMax(&overallPeak, atomic.AddInt32(&overall, 1))
		mu.Lock()
		cur[proj]++
		if cur[proj] > perPeak[proj] {
			perPeak[proj] = cur[proj]
		}
		mu.Unlock()
		meet() // 等另一个项目的 agent 进场：总峰值断言不依赖机器负载下的调度快慢
		time.Sleep(60 * time.Millisecond)
		mu.Lock()
		cur[proj]--
		mu.Unlock()
		atomic.AddInt32(&overall, -1)
		return nil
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
		Holder:   "iso-test",
		LeaseTTL: time.Minute,
		NewDriver: func(string, int) harness.Driver {
			f := harnesstest.New()
			f.OnTurn = func(wsPath string) error {
				if err := onTurn(wsPath); err != nil {
					return err
				}
				return agentTurn(wsPath, remoteA)
			}
			return f
		},
	}

	loop, err := NewLoop(LoopConfig{RunOne: cfg, Interval: 10 * time.Millisecond, Concurrency: LimiterConfig{GlobalMax: 10}})
	if err != nil {
		t.Fatalf("NewLoop 失败：%v", err)
	}
	// 等两张票都跑完（而不是等固定 1 秒）。
	loopRunUntil(t, loop, 3*time.Minute, func() bool {
		return loop.Metrics().Snapshot().Dispatches >= 2 &&
			allSettled(ctx, st, "file:1", "file:2")
	})

	// 工单按仓库归到各自项目。
	for id, wantProj := range map[string]string{"file:1": "proj-a", "file:2": "proj-b"} {
		gi, err := st.GetIssue(ctx, id)
		if err != nil {
			t.Fatalf("查工单 %s 失败：%v", id, err)
		}
		if gi.ProjectID == nil || *gi.ProjectID != wantProj {
			t.Fatalf("工单 %s 应归项目 %s，得到 %v", id, wantProj, gi.ProjectID)
		}
		if gi.Status != "waiting_human" {
			t.Errorf("工单 %s 应推进到 waiting_human，得到 %q", id, gi.Status)
		}
	}

	mu.Lock()
	pa, pb := perPeak["proj-a"], perPeak["proj-b"]
	mu.Unlock()
	if pa != 1 || pb != 1 {
		t.Fatalf("两个项目应各自跑到 1 个并发（各自上限 1），实测 甲=%d 乙=%d", pa, pb)
	}
	if got := atomic.LoadInt32(&overallPeak); got != 2 {
		t.Fatalf("两个项目应能同时各跑 1 个（隔离不互斥），总峰值应为 2，实测 %d", got)
	}
	t.Logf("双项目隔离：甲峰值=%d 乙峰值=%d 总峰值=%d", pa, pb, overallPeak)
}
