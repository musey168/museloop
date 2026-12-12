// @requires-live 依赖节点 git：用真实 SQLite 与真实仓库验证主循环的优雅停机与 drain 上限。
package scheduler

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// 收到停机信号后主循环应停止收新活并尽快返回。
func TestLoopRunStopsOnContextCancel(t *testing.T) {
	st := openStore(t)
	const remote = "https://example.com/museloop/lifecycle.git"
	loop, err := NewLoop(LoopConfig{
		RunOne:          loopTestConfig(t, st, remote, t.TempDir(), filepath.Join(t.TempDir(), "ws"), nil),
		Interval:        time.Hour,
		ShutdownTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewLoop 失败：%v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { loop.Run(ctx); close(done) }()

	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("主循环在停机后 5s 内未返回")
	}
}

// 派工 goroutine 迟迟不收尾时，drain 仍应按 ShutdownTimeout 上限返回，不能永久阻塞停机。
func TestLoopDrainHonorsTimeout(t *testing.T) {
	st := openStore(t)
	const remote = "https://example.com/museloop/drain.git"
	loop, err := NewLoop(LoopConfig{
		RunOne:          loopTestConfig(t, st, remote, t.TempDir(), filepath.Join(t.TempDir(), "ws"), nil),
		ShutdownTimeout: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewLoop 失败：%v", err)
	}

	release := make(chan struct{})
	loop.wg.Add(1)
	go func() { defer loop.wg.Done(); <-release }()

	start := time.Now()
	loop.drain()
	elapsed := time.Since(start)
	close(release)

	if elapsed < 80*time.Millisecond {
		t.Fatalf("drain 过早返回（%s），未等待在飞派工", elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("drain 未按 ShutdownTimeout 上限返回，实际 %s", elapsed)
	}
}
