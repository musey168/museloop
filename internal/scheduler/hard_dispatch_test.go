// @requires-live 依赖节点 git：用真实仓库、真实 SQLite 与假 driver 验证生产派工闸、
// 起回合失败上限与资源探针缓存，不用 mock 兜底。
package scheduler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/harnesstest"
	"github.com/musey168/museloop/internal/store"
)

// 手动派工没有槽位时必须拒绝并给出可见原因，且不认领、不起回合。
func TestDispatchManualRejectedWhenAdmissionFull(t *testing.T) {
	built := false
	fx := newDispatchFixture(t, func() harness.Driver {
		built = true
		return harnesstest.New()
	})
	limiter := NewLimiter(LimiterConfig{GlobalMax: 1})
	limiter.Reserve("auto:occupied", slot{host: localHost, state: "todo"})
	fx.cfg.Limiter = limiter

	_, err := Dispatch(context.Background(), fx.cfg, DispatchOptions{
		Mode: DispatchManual, IssueID: "file:76",
	})
	var blocked *AdmissionBlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("槽位已满时手动派工应返回 AdmissionBlockedError，得到 %v", err)
	}
	if !strings.Contains(err.Error(), "并发或资源不足") || !strings.Contains(err.Error(), "全局槽位已满") {
		t.Fatalf("拒绝原因应明确写出并发不足与具体层，得到 %q", err.Error())
	}
	if built {
		t.Fatal("准入被拒后不应构造 driver")
	}
	gi, gerr := fx.st.GetIssue(context.Background(), "file:76")
	if gerr != nil {
		t.Fatalf("查工单失败：%v", gerr)
	}
	if gi.Status != "todo" || gi.ClaimedBy != "" {
		t.Fatalf("准入被拒后票应保持 todo 且无人认领，得到 status=%q holder=%q", gi.Status, gi.ClaimedBy)
	}
}

// 自动循环与手动派工共用同一个 Limiter：自动占满全局槽位后，手动派工不得再加一张。
func TestManualDispatchSharesAutomaticAdmission(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const remote = "https://example.com/museloop/shared-admission.git"
	tasksDir := t.TempDir()
	writeTask(t, tasksDir, "1", "自动票", remote)
	writeTask(t, tasksDir, "2", "手动票", remote)
	wsRoot := filepath.Join(t.TempDir(), "ws")

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	releaseTurn := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseTurn()

	cfg := loopTestConfig(t, st, remote, tasksDir, wsRoot, func(string) error {
		startOnce.Do(func() { close(started) })
		<-release
		return nil
	})
	limiter := NewLimiter(LimiterConfig{GlobalMax: 1})
	cfg.Limiter = limiter
	loop, err := NewLoop(LoopConfig{RunOne: cfg, Interval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewLoop 失败：%v", err)
	}

	loop.Tick(ctx)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("自动派工未在 2s 内开始回合")
	}

	_, err = Dispatch(ctx, cfg, DispatchOptions{Mode: DispatchManual, IssueID: "file:2"})
	var blocked *AdmissionBlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("自动占满全局槽位时手动派工应被拒，得到 %v", err)
	}
	if !strings.Contains(blocked.Reason, "全局槽位已满") {
		t.Fatalf("拒绝原因应指出全局槽位已满，得到 %q", blocked.Reason)
	}
	gi, err := st.GetIssue(ctx, "file:2")
	if err != nil {
		t.Fatalf("查手动票失败：%v", err)
	}
	if gi.Status != "todo" || gi.ClaimedBy != "" {
		t.Fatalf("手动票应仍在 todo，得到 status=%q holder=%q", gi.Status, gi.ClaimedBy)
	}

	releaseTurn()
	done := make(chan struct{})
	go func() {
		loop.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("释放回合后自动派工未收尾")
	}
	if got := limiter.Running(); got != 0 {
		t.Fatalf("自动派工收尾后槽位应释放，仍有 %d 个占用", got)
	}
}

// 起工作区失败必须落 failed 并留下可见原因，不能把票挂在 claimed 等 30 分钟租约。
func TestDispatchStartFailureFailsWithReason(t *testing.T) {
	fx := newDispatchFixture(t, func() harness.Driver { return harnesstest.New() })
	rootFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(rootFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fx.cfg.WorkspaceRoot = rootFile
	fx.cfg.DispatchRetryLimit = 1
	ctx := context.Background()

	_, err := Dispatch(ctx, fx.cfg, DispatchOptions{Mode: DispatchManual, IssueID: "file:76"})
	if err == nil || !strings.Contains(err.Error(), "起回合失败") || !strings.Contains(err.Error(), "重试上限") {
		t.Fatalf("起工作区失败应报起回合失败且达到上限，得到 %v", err)
	}
	gi, gerr := fx.st.GetIssue(ctx, "file:76")
	if gerr != nil {
		t.Fatalf("查工单失败：%v", gerr)
	}
	if gi.Status != "failed" {
		t.Fatalf("起工作区失败后票应为 failed，得到 %q", gi.Status)
	}
	events, lerr := fx.st.ListRunEvents(ctx, "file:76")
	if lerr != nil {
		t.Fatalf("查运行事件失败：%v", lerr)
	}
	if !anyEventContains(events, "工作区") || !anyEventContains(events, "起回合失败") {
		t.Fatalf("failed 运行事件应含起回合失败与工作区原因，得到 %+v", events)
	}
}

// 未达上限时按退避重试；到达上限后失败并退出候选集，坏票不会无限循环。
func TestDispatchStartFailureBacksOffThenStopsAtLimit(t *testing.T) {
	fx := newDispatchFixture(t, func() harness.Driver { return harnesstest.New() })
	rootFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(rootFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fx.cfg.WorkspaceRoot = rootFile
	fx.cfg.DispatchRetryLimit = 2
	fx.cfg.DispatchRetryBackoff = time.Second
	ctx := context.Background()

	if _, err := Dispatch(ctx, fx.cfg, DispatchOptions{Mode: DispatchManual, IssueID: "file:76"}); err == nil ||
		!strings.Contains(err.Error(), "后重试") {
		t.Fatalf("第一次失败应安排退避重试，得到 %v", err)
	}
	gi, err := fx.st.GetIssue(ctx, "file:76")
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	if gi.Status != "claimed" {
		t.Fatalf("退避期间票应保持 claimed，得到 %q", gi.Status)
	}
	events, err := fx.st.ListRunEvents(ctx, "file:76")
	if err != nil {
		t.Fatalf("查运行事件失败：%v", err)
	}
	if !anyEventKind(events, runEventDispatchRetry) {
		t.Fatalf("应记录可见的退避重试事件，得到 %+v", events)
	}

	if _, err := fx.st.ReclaimExpired(ctx, time.Now().Add(2*time.Second)); err != nil {
		t.Fatalf("推进到退避到期失败：%v", err)
	}
	gi, err = fx.st.GetIssue(ctx, "file:76")
	if err != nil {
		t.Fatalf("查回收后的工单失败：%v", err)
	}
	if gi.Status != "todo" {
		t.Fatalf("退避到期后票应回 todo，得到 %q", gi.Status)
	}

	_, err = Dispatch(ctx, fx.cfg, DispatchOptions{Mode: DispatchManual, IssueID: "file:76"})
	if err == nil || !strings.Contains(err.Error(), "已达重试上限 2 次") {
		t.Fatalf("第二次失败应达到上限并报明，得到 %v", err)
	}
	gi, err = fx.st.GetIssue(ctx, "file:76")
	if err != nil {
		t.Fatalf("查最终工单失败：%v", err)
	}
	if gi.Status != "failed" {
		t.Fatalf("达到重试上限后票应为 failed，得到 %q", gi.Status)
	}
	candidates, err := Candidates(ctx, fx.st, fx.cfg.Filter, store.IssueFilter{Source: fileSource})
	if err != nil {
		t.Fatalf("列候选失败：%v", err)
	}
	if len(candidates) != 0 {
		t.Fatalf("failed 票不应继续进候选，得到 %+v", candidates)
	}
}

func anyEventKind(events []store.RunEvent, kind string) bool {
	for _, e := range events {
		if e.Kind == kind {
			return true
		}
	}
	return false
}

// 资源探针短 TTL 缓存：同一窗口内多次准入只真实探测一次，窗口过后再探测。
func TestCachedResourceProbeSingleProbePerWindow(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	calls := 0
	probe := newCachedResourceProbe(func() (bool, string) {
		calls++
		return true, ""
	}, 2*time.Second, func() time.Time { return now })

	for i := 0; i < 5; i++ {
		if ok, reason := probe.check(); !ok || reason != "" {
			t.Fatalf("第 %d 次探测应放行，得到 ok=%v reason=%q", i+1, ok, reason)
		}
	}
	if calls != 1 {
		t.Fatalf("同一 2s 窗口内应只真实探测 1 次，实际 %d 次", calls)
	}

	now = now.Add(2 * time.Second)
	if ok, _ := probe.check(); !ok {
		t.Fatal("窗口过后应重新探测并放行")
	}
	if calls != 2 {
		t.Fatalf("窗口过后应再探测 1 次，实际累计 %d 次", calls)
	}
}
