//go:build e2e

// 真实端到端（#110）：真 codex app-server + 真 MiniMax。
//
//	TestContinueTurnTurnSeqResumeE2E —— 真跑首回合产生真实 rollout，再用通用续跑入口 continueTurn 续跑第二回合，
//	  断言续跑接回同一线程（无新线程），且两个回合各一行 runs、turn_seq 依次 1、2。
//	TestContinueTurnContextLostE2E —— 真跑首回合后删掉该线程的 rollout 并重启 app-server 再续跑，
//	  断言判上下文丢失（failed/resume_lost）、会话标 lost、留 context_lost 记录、票不推进 done、不新开线程。
//
// 运行：go test -tags e2e ./internal/scheduler/ -run 'TestContinueTurn' -v -timeout 20m
// 真实 MiniMax：凭据取 .secrets/minimax.env（缺 key 显式 skip）。
package scheduler

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/codex"
	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/workspace"
)

const continueE2EIssue = "file:110e2e"

// minimaxDriver 用私有 CODEX_HOME 起一个真 codex app-server driver（真 MiniMax），返回 driver 与模型名。
func minimaxDriver(t *testing.T, st *store.Store, codexHome string) (*codex.Driver, string) {
	t.Helper()
	secrets := loadMinimaxEnv(t)
	baseURL, modelName, wireAPI := secrets["MINIMAX_BASE_URL"], secrets["MINIMAX_MODEL"], secrets["MINIMAX_WIRE_API"]
	if baseURL == "" || modelName == "" || wireAPI == "" {
		t.Fatalf("凭据文件缺 base_url/model/wire_api")
	}
	codexPath := os.Getenv("MUSELOOP_CODEX")
	if codexPath == "" {
		p, err := exec.LookPath("codex")
		if err != nil {
			t.Skip("PATH 里没有 codex，跳过真实 e2e")
		}
		codexPath = p
	}
	providerCfg := `model_providers.minimax={name="minimax",base_url="` + baseURL +
		`",wire_api="` + wireAPI + `",env_key="MINIMAX_API_KEY"}`
	drv := codex.New(codex.Options{
		Path:      codexPath,
		CodexHome: codexHome,
		Args: []string{
			"-c", `model_provider="minimax"`,
			"-c", `model="` + modelName + `"`,
			"-c", providerCfg,
		},
		Env:      []string{"MINIMAX_API_KEY=" + secrets["MINIMAX_API_KEY"]},
		Attempt:  1,
		Sessions: st,
	})
	startCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := drv.Start(startCtx); err != nil {
		t.Fatalf("启动 codex app-server 失败：%v", err)
	}
	return drv, modelName
}

// seedIssueTurn1 建一张真工单并认领，开真线程跑真首回合（产生 rollout），落一行 turn_seq=1 的 runs。
func seedIssueTurn1(t *testing.T, ctx context.Context, st *store.Store, drv *codex.Driver, modelName, prompt string) (store.IssueDetail, harness.Thread, string, string) {
	t.Helper()
	if _, err := st.SyncIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: "110e2e", Title: "续跑回合基础", Body: "验证续跑与原线程", State: "todo"},
		Source: "file", WorkType: "code",
	}); err != nil {
		t.Fatalf("建工单失败：%v", err)
	}
	if _, err := st.ClaimIssue(ctx, continueE2EIssue, "e2e", time.Minute); err != nil {
		t.Fatalf("认领工单失败：%v", err)
	}
	d, err := st.GetIssue(ctx, continueE2EIssue)
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	wsPath := t.TempDir()
	thread, err := drv.OpenThread(ctx, harness.OpenThreadParams{IssueID: d.ID, WorkspacePath: wsPath})
	if err != nil {
		t.Fatalf("开线程失败：%v", err)
	}
	run1, err := st.StartRun(ctx, store.Run{IssueID: d.ID, Attempt: d.Attempt, Model: modelName})
	if err != nil {
		t.Fatalf("建首回合运行失败：%v", err)
	}
	if err := st.SetRunThread(ctx, run1, thread.ID, modelName); err != nil {
		t.Fatalf("记录首回合线程失败：%v", err)
	}
	turnCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	res, err := drv.RunTurn(turnCtx, thread, harness.RunTurnParams{Prompt: prompt, OnEvent: func(harness.Event) {}})
	cancel()
	if err != nil || res.ExitReason != harness.ExitCompleted {
		t.Fatalf("首回合应完成以产生 rollout：err=%v exit=%q", err, res.ExitReason)
	}
	if err := st.FinishRun(ctx, run1, store.RunFinish{Status: store.RunOK, Model: modelName, Workspace: wsPath}); err != nil {
		t.Fatalf("收敛首回合运行失败：%v", err)
	}
	return d, thread, wsPath, run1
}

// TestContinueTurnTurnSeqResumeE2E：真续跑接回原线程、无新线程；第二回合 turn_seq=2，两回合线程一致。
func TestContinueTurnTurnSeqResumeE2E(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	codexHome := t.TempDir()
	drv, modelName := minimaxDriver(t, st, codexHome)
	defer drv.Close(context.Background()) //nolint:errcheck // 收尾关闭

	d, thread, wsPath, run1 := seedIssueTurn1(t, ctx, st, drv, modelName, "只回答一个数字：1+1等于几？")
	t.Logf("首回合完成：线程 %s，运行 %s（turn_seq=1）", thread.ID, run1)

	cfg := RunOneConfig{
		Store:    st,
		Provider: workspace.CodexProvider{Name: "minimax", Model: modelName},
	}
	run2, res, err := cfg.continueTurn(ctx, drv, d, wsPath, thread, "只回答一个数字：2+2等于几？")
	if err != nil {
		t.Fatalf("续跑应成功，得到错误：%v", err)
	}
	if res.ExitReason != harness.ExitCompleted {
		t.Fatalf("续跑回合应正常完成，得到 %q", res.ExitReason)
	}
	r2, err := st.GetRun(ctx, run2)
	if err != nil {
		t.Fatalf("查续跑运行失败：%v", err)
	}
	r1, err := st.GetRun(ctx, run1)
	if err != nil {
		t.Fatalf("查首回合运行失败：%v", err)
	}
	if r1.TurnSeq != 1 || r2.TurnSeq != 2 {
		t.Fatalf("回合序号应依次 1、2，得到 first=%d second=%d", r1.TurnSeq, r2.TurnSeq)
	}
	if r2.ThreadID != thread.ID || r1.ThreadID != thread.ID {
		t.Fatalf("续跑应在原线程：首回合 %q、续跑 %q、期望 %q", r1.ThreadID, r2.ThreadID, thread.ID)
	}
	if r2.Status != store.RunOK {
		t.Fatalf("续跑回合状态应为 ok，得到 %q", r2.Status)
	}
	sess, err := st.GetSession(ctx, thread.ID)
	if err != nil || sess.IssueID != d.ID {
		t.Fatalf("会话映射应仍指向原线程：%+v err=%v", sess, err)
	}
	t.Logf("验收①②：续跑接回同一线程 %s（无新线程），turn_seq 1→2，两次运行同线程", thread.ID)
}

// TestContinueTurnContextLostE2E：删掉 rollout 后重启 app-server 再续跑，判上下文丢失、不静默新开线程、票不推进 done。
func TestContinueTurnContextLostE2E(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	codexHome := t.TempDir()
	drv1, modelName := minimaxDriver(t, st, codexHome)
	d, thread, wsPath, _ := seedIssueTurn1(t, ctx, st, drv1, modelName, "只回答一个数字：1+1等于几？")
	if err := drv1.Close(ctx); err != nil {
		t.Fatalf("关闭首驱动失败：%v", err)
	}

	deleteRollout(t, codexHome, thread.ID)
	drv2, _ := minimaxDriver(t, st, codexHome)
	defer drv2.Close(context.Background()) //nolint:errcheck // 收尾关闭

	cfg := RunOneConfig{
		Store:    st,
		Provider: workspace.CodexProvider{Name: "minimax", Model: modelName},
	}
	run2, _, err := cfg.continueTurn(ctx, drv2, d, wsPath, thread, "只回答一个数字：3+3等于几？")
	if !errors.Is(err, codex.ErrContextLost) {
		t.Fatalf("③ 删 rollout 后续跑应判上下文丢失，得到：%v", err)
	}
	t.Logf("验收③：续跑判上下文丢失，错误=%v", err)

	r2, err := st.GetRun(ctx, run2)
	if err != nil {
		t.Fatalf("查续跑运行失败：%v", err)
	}
	if r2.Status != store.RunFailed || r2.ExitReason != "resume_lost" {
		t.Fatalf("③ 丢失回合应 failed/resume_lost，得到 status=%s exit_reason=%s", r2.Status, r2.ExitReason)
	}
	if r2.ThreadID != thread.ID {
		t.Fatalf("丢失回合应记在原线程 %q，得到 %q", thread.ID, r2.ThreadID)
	}
	t.Logf("验收③：丢失回合 turn_seq=%d status=%s exit_reason=%s thread=%s",
		r2.TurnSeq, r2.Status, r2.ExitReason, r2.ThreadID)

	sess, err := st.GetSession(ctx, thread.ID)
	if err != nil {
		t.Fatalf("查会话失败：%v", err)
	}
	if sess.State != store.SessionLost {
		t.Fatalf("③ 会话应标 lost，得到 %q", sess.State)
	}

	events, err := st.ListRunEvents(ctx, d.ID)
	if err != nil {
		t.Fatalf("列运行事件失败：%v", err)
	}
	var lostMsg string
	for _, e := range events {
		if e.Kind == store.RunEventContextLost {
			lostMsg = e.Message
		}
	}
	if !strings.Contains(lostMsg, "上下文丢失") {
		t.Fatalf("④ 运行历史应有 context_lost 且写明「上下文丢失」，实际 %q（events=%+v）", lostMsg, events)
	}
	t.Logf("验收④：运行历史含 context_lost：%q", lostMsg)

	gi, err := st.GetIssue(ctx, continueE2EIssue)
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	if gi.Status == "done" || gi.Status == "failed" || gi.Status == "closed" {
		t.Fatalf("④ 上下文丢失不应把票推进 done/终态，实际 %q", gi.Status)
	}
	t.Logf("验收④：票仍留在可处理状态 %q（未推进 done），不静默新开线程（会话仍 %s）", gi.Status, thread.ID)
}

// deleteRollout 删掉私有 CODEX_HOME 下该线程的 rollout，作为「上下文丢失」的真实制造手法。
func deleteRollout(t *testing.T, codexHome, threadID string) {
	t.Helper()
	sessions := filepath.Join(codexHome, "sessions")
	matched := 0
	_ = filepath.Walk(sessions, func(p string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() {
			return nil
		}
		if strings.Contains(filepath.Base(p), threadID) {
			if os.Remove(p) == nil {
				matched++
			}
		}
		return nil
	})
	if matched == 0 {
		t.Logf("未按线程号匹配到 rollout 文件，兜底清空 %s", sessions)
	}
	if err := os.RemoveAll(sessions); err != nil {
		t.Fatalf("删除 rollout 目录失败：%v", err)
	}
	if _, err := os.Stat(sessions); !os.IsNotExist(err) {
		t.Fatalf("rollout 目录应已删除，stat err=%v", err)
	}
	t.Logf("已删除线程 %s 的 rollout（匹配 %d 个文件，并清空 sessions 目录）", threadID, matched)
}
