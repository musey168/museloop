//go:build e2e

// 真实端到端（#113 第二层独立评审）：真 codex app-server + 真 MiniMax（模型是真的，禁 mock）。
//
//	TestReviewIndependentSessionE2E —— 真跑一张票：真 agent 干活产出改动后跑第二层独立评审。
//	  断言 ① 评审由另一个角色（roles/reviewer.yaml）在独立会话完成，评审线程标识 ≠ 干活线程；
//	  ② 需求达成与质量达标两轴都有明确判断并写进本次运行记录；④ 评审证据原文在运行历史可查、非摘要。
//	TestReviewFailFeedsBackSecondCommitE2E —— 构造明显没满足需求的提交（answer.txt=3，票面要求 5）：
//	  断言 ③ 评审判不通过 → 评审原始输出整体回灌 → agent 在原线程续跑重试 → PR 分支上出现第二个提交。
//
// 运行：go test -tags e2e ./internal/scheduler/ -run 'TestReviewIndependentSessionE2E|TestReviewFailFeedsBackSecondCommitE2E' -v -timeout 40m
// 真实 MiniMax：凭据取 .secrets/minimax.env（缺 key 显式 skip）。
// PR 侧用真实的裸远端分支承载提交（PR 跟着分支走），只伪造 gh 平台返回 PR 号，不伪造模型。
package scheduler

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/role"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/verify"
	"github.com/musey168/museloop/internal/workspace"
)

// loadReviewerRole 读仓库层真实角色文件 roles/reviewer.yaml，证明「另一个角色」来自角色配置而非硬编码。
func loadReviewerRole(t *testing.T) role.Role {
	t.Helper()
	roles, err := role.LoadDir(filepath.Join("..", "..", "roles"), role.LayerRepo)
	if err != nil {
		t.Fatalf("加载仓库层角色失败：%v", err)
	}
	for _, r := range roles {
		if r.Name == "reviewer" {
			return r
		}
	}
	t.Fatalf("roles/ 里应有 reviewer 角色，实际 %+v", roles)
	return role.Role{}
}

// setupReviewRepo 建 off-TMPDIR 的 checkout + TMPDIR 内裸远端，并开一条 PR 分支。
// checkout 放沙箱外才能验证「链接 worktree 的 git 目录需 writable_roots 才能提交/推送」。
func setupReviewRepo(t *testing.T, branch string) (repoDir, remote string) {
	t.Helper()
	repoDir, remote = setupOffTmpRepo(t)
	runGit(t, repoDir, "checkout", "-q", "-b", branch)
	runGit(t, repoDir, "push", "-q", "-u", "origin", branch)
	return repoDir, remote
}

// remoteCommitCount 数远端分支上的真实提交数（PR 就是这条分支，提交进 PR 靠它落地）。
func remoteCommitCount(t *testing.T, remote, branch string) int {
	t.Helper()
	out := runGit(t, remote, "rev-list", "--count", branch)
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		t.Fatalf("解析远端提交数 %q 失败：%v", out, err)
	}
	return n
}

func TestReviewIndependentSessionE2E(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const branch = "feat/113-review-pass"
	repo, remote := setupReviewRepo(t, branch)
	drv, modelName := startRealDriver(t, st, repo)
	defer drv.Close(context.Background()) //nolint:errcheck // 收尾关闭

	baseRef := runGit(t, repo, "rev-parse", "HEAD")
	d := seedVerifyIssue(t, st, "rv-e2e-pass", "在仓库根目录创建 answer.txt，内容为单独一行数字 5（不要其它字符），不要改动其它文件。")
	reviewer := loadReviewerRole(t)
	t.Logf("评审角色来自 %s（层级 %s）", reviewer.Path, reviewer.Layer)

	// 真 agent 干活：产出 answer.txt=5 并真提交、真推送到 PR 分支。
	thread, firstRun := runFirstWorkTurn(t, ctx, st, drv, d, repo,
		"在仓库根目录创建 answer.txt，文件内容为单独一行：5。不要改动其它任何文件。"+
			"然后提交并推送当前分支：git add -A && git -c user.name=museloop-agent -c user.email=agent@museloop.local commit -m \"museloop: answer=5\" && git push origin HEAD",
		modelName)
	t.Logf("干活完成：工单=%s 干活线程=%s 首回合运行=%s", d.ID, thread.ID, firstRun)
	if got, rerr := os.ReadFile(filepath.Join(repo, "answer.txt")); rerr != nil {
		t.Fatalf("agent 应产出 answer.txt：%v", rerr)
	} else {
		t.Logf("agent 产出的 answer.txt=%q", strings.TrimSpace(string(got)))
	}
	beforeCommits := remoteCommitCount(t, remote, branch)

	cfg := RunOneConfig{
		Store:        st,
		Provider:     workspace.CodexProvider{Name: "minimax", Model: modelName},
		GateCommands: []string{"cat answer.txt"},
	}
	// 评审输入与自审同源：工单需求 + 真实 diff 原文 + 真实命令输出原文。
	// #114 起 buildVerifyInput 显式收关键命令清单（采证与门禁判定同一份），这里传本例配的那条。
	in := cfg.buildVerifyInput(ctx, d, repo, baseRef, firstRun, thread, cfg.GateCommands)
	layer := cfg.buildReviewLayer(drv, d, repo, thread, reviewer.Name, reviewer.Prompt)

	runCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	// 复用 verify.Chain 跑第二层（不改 verify_flow.go，串联接线归 #114）。
	results, err := verify.NewChain(layer).Run(runCtx, in)
	if err != nil {
		t.Fatalf("跑独立评审层失败：%v", err)
	}
	if len(results) != 1 {
		t.Fatalf("应跑出 1 条评审结果，得到 %d", len(results))
	}
	res := results[0]
	t.Logf("评审结果：verdict=%s judge=%s turn=%d run=%s duration=%s msg=%q",
		res.Verdict, res.Judge, res.TurnSeq, res.RunID, res.Duration, res.Message)

	// ① 评审在独立会话：评审线程 ≠ 干活线程，且评审回合单独一行 runs、角色是 reviewer。
	if res.Layer != verify.LayerReview {
		t.Fatalf("应是第二层评审，得到 %s", res.Layer)
	}
	if res.Judge == "" || res.Judge == thread.ID {
		t.Fatalf("① 评审线程必须与干活线程 %q 不同，得到 %q", thread.ID, res.Judge)
	}
	if res.RunID == "" || res.RunID == firstRun {
		t.Fatalf("① 评审应单独一行运行，首回合=%s 评审=%s", firstRun, res.RunID)
	}
	reviewRun, err := st.GetRun(ctx, res.RunID)
	if err != nil {
		t.Fatalf("查评审运行失败：%v", err)
	}
	if reviewRun.Role != reviewer.Name {
		t.Fatalf("① 评审运行行角色应为 %s（另一个角色），得到 %q", reviewer.Name, reviewRun.Role)
	}
	if reviewRun.ThreadID != res.Judge || reviewRun.ThreadID == thread.ID {
		t.Fatalf("① 评审运行行应记评审线程 %q，得到 %q", res.Judge, reviewRun.ThreadID)
	}
	workRun, err := st.GetRun(ctx, firstRun)
	if err != nil {
		t.Fatalf("查干活运行失败：%v", err)
	}
	if workRun.ThreadID == reviewRun.ThreadID {
		t.Fatalf("① 干活与评审不能是同一线程，都是 %q", workRun.ThreadID)
	}
	t.Logf("验收①：评审角色=%s 评审线程=%s ≠ 干活线程=%s（评审回合 turn_seq=%d）",
		reviewRun.Role, reviewRun.ThreadID, workRun.ThreadID, reviewRun.TurnSeq)

	// ② 两轴都有明确判断，并写进本次运行记录。
	events, err := st.ListRunEvents(ctx, d.ID)
	if err != nil {
		t.Fatalf("列运行事件失败：%v", err)
	}
	var reviewEvent *store.RunEvent
	for i := range events {
		if events[i].Kind == verify.RunEventReview {
			reviewEvent = &events[i]
		}
	}
	if reviewEvent == nil {
		t.Fatal("② 运行历史应含 review 事件")
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(reviewEvent.Data), &data); err != nil {
		t.Fatalf("② review 事件 data 非合法 JSON：%v", err)
	}
	reqMet, reqOK := data["requirements_met"].(bool)
	qualMet, qualOK := data["quality_ok"].(bool)
	if !reqOK || !qualOK {
		t.Fatalf("② 两轴都必须是明确的布尔判断，实际 data=%s", reviewEvent.Data)
	}
	if data["independent"] != true {
		t.Fatalf("② 事件应标 independent=true，实际 %v", data["independent"])
	}
	if data["judge"] != reviewRun.ThreadID || data["work_thread"] != thread.ID {
		t.Fatalf("② 事件应分别记评审线程与干活线程，实际 data=%s", reviewEvent.Data)
	}
	t.Logf("验收②：需求达成=%t（依据 %v）；质量达标=%t（依据 %v）；结论=%v",
		reqMet, data["requirements_reason"], qualMet, data["quality_reason"], data["verdict"])

	// ④ 评审证据原文可查、非摘要：diff 原文、命令输出原文、评审 agent 原始输出、结论文件原文。
	arts, err := st.ListArtifactsByRun(ctx, res.RunID)
	if err != nil {
		t.Fatalf("列证据失败：%v", err)
	}
	var ev *store.Artifact
	for i := range arts {
		if arts[i].Kind == verify.ArtifactReview {
			ev = &arts[i]
		}
	}
	if ev == nil {
		t.Fatal("④ 评审回合应有 kind=review 的证据产物")
	}
	for _, want := range []string{"answer.txt", "diff --git", "$ cat answer.txt"} {
		if !strings.Contains(ev.Stdout, want) {
			t.Fatalf("④ 证据 stdout 应原样含 %q（diff 与命令输出原文），实际：\n%s", want, ev.Stdout)
		}
	}
	rawVerdict, rerr := os.ReadFile(filepath.Join(repo, verify.ReviewVerdictFileRel))
	if rerr != nil {
		t.Fatalf("④ 评审 agent 应写出结论文件：%v", rerr)
	}
	if !strings.Contains(ev.Stderr, string(rawVerdict)) {
		t.Fatalf("④ 证据应含结论文件原文（未被摘要替换），实际：\n%s", ev.Stderr)
	}
	if !strings.Contains(ev.Stderr, "== REVIEW RAW OUTPUT ==") {
		t.Fatalf("④ 证据应含评审 agent 原始输出段，实际：\n%s", ev.Stderr)
	}
	// 引擎记录的结论必须与评审 agent 自己写的两轴一致。
	agentVerdict, perr := verify.ParseReviewVerdict(rawVerdict)
	if perr != nil {
		t.Fatalf("④ 评审结论文件应合法：%v（原文 %q）", perr, string(rawVerdict))
	}
	if reqMet != agentVerdict.RequirementsMet || qualMet != agentVerdict.QualityOK {
		t.Fatalf("④ 引擎记录两轴应与 agent 结论一致：引擎 %t/%t，agent %t/%t",
			reqMet, qualMet, agentVerdict.RequirementsMet, agentVerdict.QualityOK)
	}
	t.Logf("验收④：证据 %d 字节，含 diff/命令/评审原文；结论文件原文=%s", len(ev.Stdout)+len(ev.Stderr), strings.TrimSpace(string(rawVerdict)))
	t.Logf("证据 stderr 原文：\n%s", ev.Stderr)

	// 评审只读不改：通过场景不应产生回灌，也不应多出提交。
	if afterCommits := remoteCommitCount(t, remote, branch); afterCommits != beforeCommits {
		t.Fatalf("评审通过的回合不应改动 PR 分支提交数：前 %d 后 %d", beforeCommits, afterCommits)
	}
	for _, e := range events {
		if e.Kind == verify.RunEventReviewRetry {
			t.Fatalf("评审通过不应回灌重试：%s", e.Message)
		}
	}
}

func TestReviewFailFeedsBackSecondCommitE2E(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const branch = "feat/113-review-fail"
	repo, remote := setupReviewRepo(t, branch)
	drv, modelName := startRealDriver(t, st, repo)
	defer drv.Close(context.Background()) //nolint:errcheck // 收尾关闭

	baseRef := runGit(t, repo, "rev-parse", "HEAD")
	// 构造明显没满足需求的提交：answer.txt=3，而票面要求 5。真提交、真推送到 PR 分支。
	if err := os.WriteFile(filepath.Join(repo, "answer.txt"), []byte("3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "answer.txt")
	runGit(t, repo, "commit", "-q", "-m", "错误的提交：answer=3")
	runGit(t, repo, "push", "-q", "origin", branch)
	beforeCommits := remoteCommitCount(t, remote, branch)
	t.Logf("问题提交已进 PR 分支 %s：远端提交数=%d，answer.txt=%q",
		branch, beforeCommits, strings.TrimSpace(runGit(t, remote, "show", branch+":answer.txt")))

	d := seedVerifyIssue(t, st, "rv-e2e-fail", "answer.txt 里必须是一行数字 5。")
	reviewer := loadReviewerRole(t)

	// 先用一个真回合建立线程历史（续跑要能接回原线程）。
	thread, firstRun := runFirstWorkTurn(t, ctx, st, drv, d, repo, "用一句话回答：你好。", modelName)
	t.Logf("干活线程=%s 首回合运行=%s", thread.ID, firstRun)

	// 关键命令真跑：answer.txt≠5 就退出码 1，输出原文交给评审。
	failCmd := `sh -c 'want=5; got=$(cat answer.txt); if [ "$got" != "$want" ]; then echo "expected $want, got $got"; exit 1; fi'`
	cfg := RunOneConfig{
		Store:        st,
		Provider:     workspace.CodexProvider{Name: "minimax", Model: modelName},
		GateCommands: []string{failCmd},
	}
	in := cfg.buildVerifyInput(ctx, d, repo, baseRef, firstRun, thread, cfg.GateCommands)
	layer := cfg.buildReviewLayer(drv, d, repo, thread, reviewer.Name, reviewer.Prompt)

	runCtx, cancel := context.WithTimeout(ctx, 25*time.Minute)
	defer cancel()
	results, err := verify.NewChain(layer).Run(runCtx, in)
	if err != nil {
		t.Fatalf("评审不通过不应让跑链报错：%v", err)
	}
	res := results[0]
	t.Logf("评审结果（问题提交）：verdict=%s judge=%s msg=%q", res.Verdict, res.Judge, res.Message)

	// ③ 评审真判不通过，且评审仍在独立线程。
	if res.Verdict != verify.VerdictFail {
		t.Fatalf("③ 明显没满足需求的提交应判 fail，得到 %q（msg=%q）", res.Verdict, res.Message)
	}
	if res.Judge == thread.ID {
		t.Fatalf("① 评审线程仍应不同于干活线程 %q，得到 %q", thread.ID, res.Judge)
	}

	// ③ 评审原始输出整体回灌：回灌证据里必须含评审 agent 的原文全文。
	arts, err := st.ListArtifactsByRun(ctx, res.RunID)
	if err != nil {
		t.Fatalf("列证据失败：%v", err)
	}
	var reviewArt, feedbackArt *store.Artifact
	for i := range arts {
		switch arts[i].Kind {
		case verify.ArtifactReview:
			reviewArt = &arts[i]
		case verify.ArtifactReviewFeedback:
			feedbackArt = &arts[i]
		}
	}
	if reviewArt == nil || feedbackArt == nil {
		t.Fatalf("③ 应同时有评审证据与回灌证据，实际 kinds=%+v", arts)
	}
	rawOutput := extractSection(reviewArt.Stderr, "== REVIEW RAW OUTPUT ==\n", "== VERDICT FILE RAW ==")
	if strings.TrimSpace(rawOutput) == "" {
		t.Fatalf("③ 评审证据里应有 agent 原始输出，实际：\n%s", reviewArt.Stderr)
	}
	if !strings.Contains(feedbackArt.Stdout, rawOutput) {
		t.Fatalf("③ 回灌内容必须整体含评审原始输出（未摘要）。\n评审原文：%s\n回灌内容：%s", rawOutput, feedbackArt.Stdout)
	}
	t.Logf("验收③：评审原文 %d 字节已整体回灌给干活 agent", len(rawOutput))
	t.Logf("回灌提示词原文：\n%s", feedbackArt.Stdout)

	// ③ agent 在原线程续跑重试（不新开线程），回合序号递增。
	events, err := st.ListRunEvents(ctx, d.ID)
	if err != nil {
		t.Fatalf("列运行事件失败：%v", err)
	}
	var retryEvent *store.RunEvent
	for i := range events {
		if events[i].Kind == verify.RunEventReviewRetry {
			retryEvent = &events[i]
		}
	}
	if retryEvent == nil {
		t.Fatal("③ 应落 review_retry 事件")
	}
	var retryData map[string]any
	if err := json.Unmarshal([]byte(retryEvent.Data), &retryData); err != nil {
		t.Fatalf("③ 重试事件 data 非合法 JSON：%v", err)
	}
	if retryData["retry_thread"] != thread.ID {
		t.Fatalf("③ 重试必须在干活原线程 %q，得到 %v", thread.ID, retryData["retry_thread"])
	}
	retryRunID, _ := retryData["retry_run_id"].(string)
	if retryRunID == "" {
		t.Fatalf("③ 重试事件应带重试回合运行 ID，实际 %s", retryEvent.Data)
	}
	retryRun, err := st.GetRun(ctx, retryRunID)
	if err != nil {
		t.Fatalf("③ 查重试回合失败：%v", err)
	}
	if retryRun.ThreadID != thread.ID {
		t.Fatalf("③ 重试回合应记原线程 %q，得到 %q", thread.ID, retryRun.ThreadID)
	}
	if retryRun.Status != store.RunOK {
		t.Fatalf("③ 重试回合应正常完成，得到 status=%s exit_reason=%s", retryRun.Status, retryRun.ExitReason)
	}
	if retryRun.TurnSeq <= res.TurnSeq {
		t.Fatalf("③ 重试回合应在评审之后，评审 turn=%d 重试 turn=%d", res.TurnSeq, retryRun.TurnSeq)
	}
	t.Logf("验收③：原线程 %s 续跑重试，turn_seq %d→%d，运行=%s",
		thread.ID, res.TurnSeq, retryRun.TurnSeq, retryRunID)

	// ③ PR 分支上真的出现第二个提交，且内容已按评审整改。
	afterCommits := remoteCommitCount(t, remote, branch)
	if afterCommits != beforeCommits+1 {
		t.Fatalf("③ PR 分支应多出第二个提交：前 %d 后 %d\n远端日志：\n%s",
			beforeCommits, afterCommits, runGit(t, remote, "log", "--oneline", branch))
	}
	gotAnswer := strings.TrimSpace(runGit(t, remote, "show", branch+":answer.txt"))
	if gotAnswer != "5" {
		t.Fatalf("③ 整改后远端 answer.txt 应为 5，得到 %q\n远端日志：\n%s",
			gotAnswer, runGit(t, remote, "log", "--oneline", branch))
	}
	t.Logf("验收③：PR 分支 %s 提交数 %d→%d，远端 answer.txt=%q\n远端提交日志：\n%s",
		branch, beforeCommits, afterCommits, gotAnswer, runGit(t, remote, "log", "--oneline", branch))

	// 事故拦阻：整改只能落在原来那条 PR 分支上。若 agent 另开分支/另建 PR，
	// 原 PR 永远停在错误提交上，而流程看起来「重试成功」——必须当场抓出来。
	if branches := runGit(t, remote, "branch", "--list"); strings.TrimSpace(branches) != "* "+branch &&
		strings.TrimSpace(branches) != branch {
		t.Fatalf("③ 整改不应另开分支（原 PR 会停在错误提交上），远端分支实际：\n%s", branches)
	}
	if head := runGit(t, repo, "rev-parse", "--abbrev-ref", "HEAD"); head != branch {
		t.Fatalf("③ 重试应留在原分支 %q，实际 HEAD=%q", branch, head)
	}
}

// extractSection 从证据文本里截出两个标记之间的原文段（用于核对回灌确实是评审原文整体）。
func extractSection(body, startMark, endMark string) string {
	start := strings.Index(body, startMark)
	if start < 0 {
		return ""
	}
	rest := body[start+len(startMark):]
	if end := strings.Index(rest, endMark); end >= 0 {
		return rest[:end]
	}
	return rest
}
