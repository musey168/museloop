//go:build e2e

// 真实端到端（#111 第一层自审）：真 codex app-server + 真 MiniMax（模型是真的，禁 mock）。
//
//	TestSelfReviewFullFlowE2E —— 真跑一张票：真 agent 干活产出改动后，跑四层验证链的第一层自审。
//	  断言：① 自审确实发生（多出第 2 个回合运行、同线程）；判定者与干活 agent 同一线程标识；
//	  引擎记录的结论与 agent 自己写的判定文件一致。② 证据里是本次 diff 与命令输出原文（非摘要）。
//	  ④ 判定者/结论/耗时在运行历史（run_events）里能查到。
//	TestSelfReviewSoftFailContinuesE2E —— 构造一个明显有问题的提交（answer.txt=3，任务要求 5）+ 真实
//	  失败命令输出，真 agent 自审判不通过；断言 ③ 自审软失败不阻断（仍跑到第三层命令门禁），
//	  而第三层门禁硬失败即阻断人工层（#114 接线后只剩 3 条结果），且跑链本身不把票置为 failed。
//
// 运行：go test -tags e2e ./internal/scheduler/ -run 'TestSelfReview' -v -timeout 30m
// 真实 MiniMax：凭据取 .secrets/minimax.env（缺 key 显式 skip）。
package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/verify"
	"github.com/musey168/museloop/internal/workspace"
)

// newLocalRepo 建一个 TMPDIR 内的简单 git 仓库（一次初始提交、配好提交身份）。
// 自审 e2e 只验证「评审改动」，不涉及链接 worktree 的沙箱提交边界，故放 TMPDIR 即可。
func newLocalRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "e2e@example.com")
	runGit(t, dir, "config", "user.name", "e2e")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-q", "-m", "init")
	return dir
}

// startRealDriver 造真 codex + 真 MiniMax（模型是真的），并按生产路径给仓库工作区配好私有 CODEX_HOME
// （config.toml 里 sandbox_mode=workspace-write + network_access），这样评审回合才能把判定文件写进工作区。
func startRealDriver(t *testing.T, st *store.Store, repo string) (harness.Driver, string) {
	t.Helper()
	secrets := loadMinimaxEnv(t)
	provider := workspace.CodexProvider{
		Name:    "minimax",
		BaseURL: secrets["MINIMAX_BASE_URL"],
		Model:   secrets["MINIMAX_MODEL"],
		WireAPI: secrets["MINIMAX_WIRE_API"],
		EnvKey:  "MINIMAX_API_KEY",
	}
	home, err := workspace.CreateCodexHome(repo, provider)
	if err != nil {
		t.Fatalf("建私有 CODEX_HOME 失败：%v", err)
	}
	drv, modelName := minimaxDriver(t, st, home)
	return drv, modelName
}

// runFirstWorkTurn 在真线程上跑一个真回合（agent 真干活），落一行 turn_seq=1 的运行记录并收敛为 ok。
func runFirstWorkTurn(t *testing.T, ctx context.Context, st *store.Store, drv harness.Driver, d store.IssueDetail, repo, prompt, modelName string) (harness.Thread, string) {
	t.Helper()
	thread, err := drv.OpenThread(ctx, harness.OpenThreadParams{IssueID: d.ID, WorkspacePath: repo})
	if err != nil {
		t.Fatalf("开线程失败：%v", err)
	}
	runID, err := st.StartRun(ctx, store.Run{IssueID: d.ID, Attempt: d.Attempt, Model: modelName})
	if err != nil {
		t.Fatalf("建首回合运行失败：%v", err)
	}
	if err := st.SetRunThread(ctx, runID, thread.ID, modelName); err != nil {
		t.Fatalf("记录首回合线程失败：%v", err)
	}
	turnCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	res, err := drv.RunTurn(turnCtx, thread, harness.RunTurnParams{Prompt: prompt, OnEvent: func(harness.Event) {}})
	cancel()
	if err != nil || res.ExitReason != harness.ExitCompleted {
		t.Fatalf("首回合应正常完成：err=%v exit=%q", err, res.ExitReason)
	}
	if err := st.FinishRun(ctx, runID, store.RunFinish{Status: store.RunOK, Model: modelName, Workspace: repo}); err != nil {
		t.Fatalf("收敛首回合失败：%v", err)
	}
	return thread, runID
}

func TestSelfReviewFullFlowE2E(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	repo := newLocalRepo(t)
	drv, modelName := startRealDriver(t, st, repo)
	defer drv.Close(context.Background()) //nolint:errcheck // 收尾关闭

	baseRef := runGit(t, repo, "rev-parse", "HEAD")
	d := seedVerifyIssue(t, st, "sr-e2e-pass", "在仓库根目录创建 answer.txt，内容为单独一行数字 5（不要其它字符），不要改动其它文件。")

	// ① 真 agent 干活产出改动（创建 answer.txt）。
	thread, firstRun := runFirstWorkTurn(t, ctx, st, drv, d, repo,
		"在仓库根目录创建 answer.txt，文件内容为单独一行：5。不要改动其它任何文件。", modelName)
	t.Logf("干活完成：工单=%s 线程=%s 首回合运行=%s", d.ID, thread.ID, firstRun)
	if got, rerr := os.ReadFile(filepath.Join(repo, "answer.txt")); rerr != nil {
		t.Fatalf("agent 应在工作区创建 answer.txt：%v", rerr)
	} else {
		t.Logf("agent 产出的 answer.txt=%q", strings.TrimSpace(string(got)))
	}

	cfg := RunOneConfig{
		Store:        st,
		Provider:     workspace.CodexProvider{Name: "minimax", Model: modelName},
		GateCommands: []string{"cat answer.txt"},
	}
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	results, err := cfg.runVerifyChain(runCtx, drv, d, repo, baseRef, firstRun, thread)
	if err != nil {
		t.Fatalf("跑四层验证链失败：%v", err)
	}
	if len(results) != 4 {
		t.Fatalf("四层骨架应跑出 4 条结果，得到 %d", len(results))
	}
	srRes := results[0]
	t.Logf("自审结果：verdict=%s judge=%s turn=%d run=%s duration=%s msg=%q",
		srRes.Verdict, srRes.Judge, srRes.TurnSeq, srRes.RunID, srRes.Duration, srRes.Message)

	// ① 自审确实发生：新增了第 2 个回合运行、且与原线程同标识；判定者==干活线程。
	if srRes.Layer != verify.LayerSelfReview {
		t.Fatalf("第一层应是自审，得到 %s", srRes.Layer)
	}
	if srRes.RunID == "" || srRes.RunID == firstRun {
		t.Fatalf("自审应在独立的第 2 回合运行上发生，首回合=%s 自审回合=%s", firstRun, srRes.RunID)
	}
	if srRes.TurnSeq != 2 {
		t.Fatalf("自审应是第 2 个回合，得到 turn_seq=%d", srRes.TurnSeq)
	}
	if srRes.Judge != thread.ID {
		t.Fatalf("判定者应与干活 agent 同一线程 %q，得到 %q", thread.ID, srRes.Judge)
	}
	reviewRun, err := st.GetRun(ctx, srRes.RunID)
	if err != nil {
		t.Fatalf("查自审回合运行失败：%v", err)
	}
	if reviewRun.ThreadID != thread.ID {
		t.Fatalf("自审回合运行应记在原线程 %q，得到 %q", thread.ID, reviewRun.ThreadID)
	}

	// ① 引擎记录结论与 agent 自己写的判定文件一致。
	rawVerdict, rerr := os.ReadFile(filepath.Join(repo, verify.VerdictFileRel))
	if rerr != nil {
		t.Fatalf("agent 应写出判定文件 %s：%v", verify.VerdictFileRel, rerr)
	}
	agentVerdict, agentMsg, perr := verify.ParseSelfReviewVerdict(rawVerdict)
	if perr != nil {
		t.Fatalf("agent 判定文件应合法：%v（原文：%q）", perr, string(rawVerdict))
	}
	if srRes.Verdict != agentVerdict {
		t.Fatalf("引擎记录结论 %q 应与 agent 判定 %q 一致", srRes.Verdict, agentVerdict)
	}
	t.Logf("agent 判定文件：verdict=%s message=%q（与引擎记录一致）", agentVerdict, agentMsg)

	// ② 证据是本次 diff 与命令输出原文，不是二次摘要。
	arts, err := st.ListArtifactsByRun(ctx, srRes.RunID)
	if err != nil {
		t.Fatalf("列证据失败：%v", err)
	}
	var ev *store.Artifact
	for i := range arts {
		if arts[i].Kind == verify.ArtifactSelfReview {
			ev = &arts[i]
		}
	}
	if ev == nil {
		t.Fatal("自审回合应有一条 kind=self_review 的证据产物")
	}
	for _, want := range []string{"answer.txt", "diff --git", "$ cat answer.txt", "5"} {
		if !strings.Contains(ev.Stdout, want) {
			t.Fatalf("证据 stdout 应原样含 %q（diff 与命令输出原文），实际：\n%s", want, ev.Stdout)
		}
	}
	if !strings.Contains(ev.Stderr, string(rawVerdict)) && !strings.Contains(ev.Stderr, srRes.Verdict.String()) {
		t.Fatalf("证据 stderr 应含 agent 判定原文/结论，实际：\n%s", ev.Stderr)
	}
	t.Logf("证据含 diff 与命令输出原文（%d 字节）", len(ev.Stdout))
	t.Logf("证据 stdout 原文：\n%s", ev.Stdout)

	// ④ 判定者/结论/耗时在运行历史可查。
	events, err := st.ListRunEvents(ctx, d.ID)
	if err != nil {
		t.Fatalf("列运行事件失败：%v", err)
	}
	var sre *store.RunEvent
	for i := range events {
		if events[i].Kind == verify.RunEventSelfReview {
			sre = &events[i]
		}
	}
	if sre == nil {
		t.Fatal("运行历史应含 self_review 事件")
	}
	if !strings.Contains(sre.Data, `"judge"`) || !strings.Contains(sre.Data, `"verdict"`) || !strings.Contains(sre.Data, `"duration_ms"`) {
		t.Fatalf("自审事件应含 judge/verdict/duration_ms，实际 data=%s", sre.Data)
	}
	t.Logf("运行历史事件：%s data=%s", sre.Message, sre.Data)
}

func TestSelfReviewSoftFailContinuesE2E(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	repo := newLocalRepo(t)
	drv, modelName := startRealDriver(t, st, repo)
	defer drv.Close(context.Background()) //nolint:errcheck // 收尾关闭

	baseRef := runGit(t, repo, "rev-parse", "HEAD")
	// 构造一个明显有问题的提交：answer.txt 写成 3，而任务要求是 5。
	if err := os.WriteFile(filepath.Join(repo, "answer.txt"), []byte("3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "answer.txt")
	runGit(t, repo, "commit", "-q", "-m", "错误的提交：answer=3")

	d := seedVerifyIssue(t, st, "sr-e2e-fail", "answer.txt 里必须是一行数字 5。")

	// 先用一个真回合建立线程历史（续跑需能接回原线程）。
	thread, firstRun := runFirstWorkTurn(t, ctx, st, drv, d, repo, "用一句话回答：你好。", modelName)

	// 关键命令真跑：看到 answer.txt=3 不等于 5 就以退出码 1 失败，输出原文交给自审。
	failCmd := `sh -c 'want=5; got=$(cat answer.txt); if [ "$got" != "$want" ]; then echo "expected $want, got $got"; exit 1; fi'`
	cfg := RunOneConfig{
		Store:        st,
		Provider:     workspace.CodexProvider{Name: "minimax", Model: modelName},
		GateCommands: []string{failCmd},
	}
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	results, err := cfg.runVerifyChain(runCtx, drv, d, repo, baseRef, firstRun, thread)
	if err != nil {
		t.Fatalf("自审判不通过不应让跑链报错：%v", err)
	}
	srRes := results[0]
	t.Logf("自审结果（问题提交）：verdict=%s judge=%s turn=%d msg=%q", srRes.Verdict, srRes.Judge, srRes.TurnSeq, srRes.Message)

	// ③ 真让 agent 自审判不通过（非 pass）。
	if srRes.Verdict == verify.VerdictPass {
		t.Fatalf("明显有问题的提交不应判 pass，agent 判定 message=%q", srRes.Message)
	}
	// ① 判定者仍是干活线程。
	if srRes.Judge != thread.ID {
		t.Fatalf("判定者应与干活线程一致 %q，得到 %q", thread.ID, srRes.Judge)
	}
	// ③ 自审软失败不阻断：继续跑到第三层命令门禁；门禁硬失败后人工层不再执行（#114）。
	if len(results) != 3 {
		t.Fatalf("自审不通过应继续跑到门禁层并被门禁硬失败阻断（共 3 条结果），得到 %d", len(results))
	}
	if results[2].Layer != verify.LayerGate || results[2].Verdict != verify.VerdictFail || !results[2].Blocking {
		t.Fatalf("第三条应是门禁硬失败且阻断，得到 layer=%s verdict=%s blocking=%v",
			results[2].Layer, results[2].Verdict, results[2].Blocking)
	}
	// ③ 状态不因此变成 failed。
	gi, err := st.GetIssue(ctx, d.ID)
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	if gi.Status == "failed" {
		t.Fatalf("跑验证链本身不应把票置为 failed（标失败由派工主流程负责），实际 %q", gi.Status)
	}
	t.Logf("验收③：自审判不通过（verdict=%s）仍继续跑到门禁；门禁硬失败阻断人工层，结果数=%d，工单状态=%q（未 failed）",
		srRes.Verdict, len(results), gi.Status)
}
