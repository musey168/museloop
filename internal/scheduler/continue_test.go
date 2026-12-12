// @requires-live 依赖节点 git：用真实仓库与真实存储跑「门禁重试走续跑入口」「续跑丢上下文留可处理状态」。
// 这里用假 driver 脚本化回合（不 mock 存储与命令执行）；真实 codex 的续跑/丢上下文见 continue_e2e_test.go。
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/codex"
	"github.com/musey168/museloop/internal/harness/harnesstest"
	"github.com/musey168/museloop/internal/repo"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/workspace"
)

// TestGateRetryRecordsTurnSeqPerTurn：门禁失败→续跑重试时，每个回合独立一行 runs，turn_seq 依次递增，
// 且各回合线程 ID 相同（续跑在原线程、没有新开线程）。
// #114 起第 1 回合干活、第 2 回合自审、第 3 回合是门禁回灌续跑。
func TestGateRetryRecordsTurnSeqPerTurn(t *testing.T) {
	ctx := context.Background()
	st, turn, run := gateSetup(t, "checks:\n  - \"test -f FIXED\"\n", 2, func(ws string, n int) error {
		if n >= 3 {
			if err := os.WriteFile(filepath.Join(ws, "FIXED"), []byte("ok\n"), 0o644); err != nil {
				return err
			}
		}
		return writeGateHandoff(t, ws, gateRemote)
	})

	if _, err := run(); err != nil {
		t.Fatalf("重试修好后应通过，得到错误：%v", err)
	}
	if *turn != 3 {
		t.Fatalf("应共跑 3 个回合（干活 + 自审 + 门禁回灌），实际 %d", *turn)
	}

	runs, err := st.ListRuns(ctx, store.RunFilter{IssueID: "file:77"})
	if err != nil {
		t.Fatalf("列运行失败：%v", err)
	}
	if len(runs) != 3 {
		t.Fatalf("三个回合应各留一行 runs，得到 %d 行：%+v", len(runs), runs)
	}
	bySeq := map[int]store.Run{}
	for _, r := range runs {
		bySeq[r.TurnSeq] = r
	}
	first, ok1 := bySeq[1]
	last, ok3 := bySeq[3]
	if !ok1 || !ok3 {
		t.Fatalf("回合序号应依次为 1、2、3，实际：%+v", bySeq)
	}
	if first.Status != store.RunOK || last.Status != store.RunOK {
		t.Errorf("各回合都正常完成应为 ok，得到 first=%s last=%s", first.Status, last.Status)
	}
	if first.ThreadID == "" || first.ThreadID != last.ThreadID {
		t.Errorf("续跑应在原线程：首回合线程 %q，续跑线程 %q", first.ThreadID, last.ThreadID)
	}
	t.Logf("回合序号 1→3，线程均 %s（无新线程）", first.ThreadID)
}

// lostResumeDriver 复刻真 codex 的上下文丢失：OpenThread 落会话映射，Resume 时把线程标 lost 并返回
// 包装 codex.ErrContextLost 的错误（真 codex 在 codex.go 的 markContextLost 里做同样的事）。
type lostResumeDriver struct {
	*harnesstest.Fake
	st          *store.Store
	openCalls   int
	resumeCalls int
}

func (d *lostResumeDriver) OpenThread(ctx context.Context, p harness.OpenThreadParams) (harness.Thread, error) {
	d.openCalls++
	th, err := d.Fake.OpenThread(ctx, p)
	if err == nil {
		_ = d.st.SaveSession(ctx, store.Session{ThreadID: th.ID, IssueID: p.IssueID})
	}
	return th, err
}

func (d *lostResumeDriver) Resume(ctx context.Context, threadID string) (harness.Thread, error) {
	d.resumeCalls++
	if err := d.st.MarkSessionLost(ctx, threadID); err != nil {
		return harness.Thread{}, err
	}
	return harness.Thread{}, fmt.Errorf("%w：线程 %s 的 rollout 已删除", codex.ErrContextLost, threadID)
}

// TestGateRetryContextLostLeavesTicketProcessable：门禁重试续跑时上下文丢失——
// 该回合 run 落 failed/resume_lost、会话标 lost、留 context_lost 记录；票不推进 done、仍可处理；不新开线程。
func TestGateRetryContextLostLeavesTicketProcessable(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const remote = "https://example.com/museloop/continue.git"
	repoDir := newRepoWithRemote(t, remote)
	tasksDir := t.TempDir()
	body := "title: 续跑丢上下文\nrepo: " + remote + "\nstate: todo\nchecks:\n  - \"exit 3\"\n"
	if err := os.WriteFile(filepath.Join(tasksDir, "110.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	loc, err := repo.Load(ctx, []repo.Spec{{Path: repoDir}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}

	var drv *lostResumeDriver
	cfg := RunOneConfig{
		Store:         st,
		Locator:       loc,
		TasksDir:      tasksDir,
		WorkspaceRoot: filepath.Join(t.TempDir(), "ws"),
		Provider: workspace.CodexProvider{
			Name: "minimax", BaseURL: "https://api.minimaxi.com/v1",
			Model: "MiniMax-M2.7-highspeed", WireAPI: "responses", EnvKey: "MINIMAX_API_KEY",
		},
		Holder:   "test",
		LeaseTTL: time.Minute,
		// -1＝未配置，沿用默认重试上限（#114 起 0 表示明确不回灌）。
		GateRetryLimit: -1,
		NewDriver: func(_ string, _ int) harness.Driver {
			f := harnesstest.New()
			f.OnTurn = func(ws string) error { return writeGateHandoff(t, ws, remote) }
			drv = &lostResumeDriver{Fake: f, st: st}
			return drv
		},
	}

	_, runErr := RunOne(ctx, cfg)
	if !errors.Is(runErr, codex.ErrContextLost) {
		t.Fatalf("续跑丢上下文应返回 ErrContextLost，得到：%v", runErr)
	}
	if drv == nil || drv.openCalls != 1 {
		t.Fatalf("不新开线程：OpenThread 应只调用 1 次，实际 %+v", drv)
	}
	if drv.resumeCalls == 0 {
		t.Fatalf("应发生过一次 resume，实际 %d", drv.resumeCalls)
	}

	// 票不推进 done，仍留在可处理（非终态）状态。
	gi, err := st.GetIssue(ctx, "file:110")
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	if gi.Status == "done" || gi.Status == "failed" || gi.Status == "closed" {
		t.Fatalf("上下文丢失不应把票推进终态/done，实际 %q", gi.Status)
	}
	t.Logf("票状态保持 %q（可处理，未推进 done）", gi.Status)

	// 每个回合各一行：首回合 ok、自审回合与门禁回灌回合 failed/resume_lost，且都在原线程上。
	// #114 起自审在主流程真跑，续跑丢上下文时自审那一轮先记 failed，门禁回灌再记一行。
	runs, err := st.ListRuns(ctx, store.RunFilter{IssueID: "file:110"})
	if err != nil {
		t.Fatalf("列运行失败：%v", err)
	}
	if len(runs) != 3 {
		t.Fatalf("应有三行 runs（首回合 + 自审 + 门禁回灌），得到 %d：%+v", len(runs), runs)
	}
	bySeq := map[int]store.Run{}
	for _, r := range runs {
		bySeq[r.TurnSeq] = r
	}
	lost, ok := bySeq[3]
	if !ok {
		t.Fatalf("门禁回灌回合应为 turn_seq=3，实际：%+v", bySeq)
	}
	if lost.Status != store.RunFailed || lost.ExitReason != "resume_lost" {
		t.Errorf("续跑回合应 failed/resume_lost，得到 status=%s exit_reason=%s", lost.Status, lost.ExitReason)
	}
	if lost.ThreadID != "" && bySeq[1].ThreadID != "" && lost.ThreadID != bySeq[1].ThreadID {
		t.Errorf("续跑仍应记在原线程：%q vs %q", lost.ThreadID, bySeq[1].ThreadID)
	}
	t.Logf("续跑回合 turn_seq=%d status=%s exit_reason=%s thread=%s",
		lost.TurnSeq, lost.Status, lost.ExitReason, lost.ThreadID)

	// 留下可查记录：context_lost 事件写明「上下文丢失」。
	events, err := st.ListRunEvents(ctx, "file:110")
	if err != nil {
		t.Fatalf("列运行事件失败：%v", err)
	}
	var found bool
	for _, e := range events {
		if e.Kind == store.RunEventContextLost && strings.Contains(e.Message, "上下文丢失") {
			found = true
		}
	}
	if !found {
		t.Fatalf("运行历史应有一条 context_lost 事件并写明「上下文丢失」，实际：%+v", events)
	}
	t.Log("运行历史留有 context_lost 记录（写明上下文丢失）")
}
