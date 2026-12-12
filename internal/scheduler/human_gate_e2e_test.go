//go:build e2e

// 真实端到端（#120 人工门）：真 codex app-server + 真 MiniMax（模型是真的，禁 mock）。
//
//	TestHumanGateRerunNoteQuotedE2E —— 真跑首回合 → 流程停在人工门（票 waiting_human、收件箱可见）→
//	  人经 DecideInbox 选「补充上下文重跑」写说明 → flow.Runner 消费 inbox_rerun_note，
//	  经 continueTurn 在 agent 原线程续跑下一回合 → 断言：说明原样进提示词、agent 回复真实引用到
//	  说明里的口令、续跑同线程且 turn_seq 递增、重跑后同门重新入箱、再批准流程走完。
//
// 运行：go test -tags e2e ./internal/scheduler/ -run TestHumanGateRerunNoteQuotedE2E -v -timeout 20m
// 真实 MiniMax：凭据取 .secrets/minimax.env（缺 key 显式 skip）。
package scheduler

import (
	"context"
	"strings"
	"testing"

	"github.com/musey168/museloop/internal/flow"
	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/workspace"
)

const gateE2EIssue = "file:120e2e"

// gateE2EMarker 是人写说明里的口令：agent 只有真读到说明才可能引用它。
const gateE2EMarker = "紫罗兰口令-7391"

func TestHumanGateRerunNoteQuotedE2E(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	codexHome := t.TempDir()
	drv, modelName := minimaxDriver(t, st, codexHome)
	defer drv.Close(context.Background()) //nolint:errcheck // 收尾关闭

	// 真首回合：产生真实 rollout，供续跑接回原线程。
	d, thread, wsPath, run1 := seedIssueTurn1For(t, ctx, st, drv, modelName, gateE2EIssue,
		"记住你在为一张票工作。只回答一个字：好。")
	t.Logf("首回合完成：线程 %s，运行 %s", thread.ID, run1)

	cfg := RunOneConfig{
		Store:    st,
		Provider: workspace.CodexProvider{Name: "minimax", Model: modelName},
	}

	// 流程：干活 → 人工门 → 收尾（收尾也是 agent，但本用例批准后由注入件真跑一个短回合）。
	f := flow.Flow{ID: "gate-e2e", Nodes: []flow.Node{
		{ID: "work", Kind: flow.NodeAgent},
		{ID: "review", Kind: flow.NodeHumanGate, Prompt: "请确认产出可发布"},
	}}
	r, err := flow.NewRunner(f, st)
	if err != nil {
		t.Fatalf("建流程失败：%v", err)
	}
	// 首回合已由既有主干真跑完成：Execute 直接返回既有产出（不重跑）。
	r.Execute = func(context.Context, string, flow.Node, string) (flow.AgentResult, error) {
		return flow.AgentResult{RunID: run1, ThreadID: thread.ID}, nil
	}

	// 验收①：走到人工门就停，票 waiting_human，收件箱可见。
	s, err := r.Advance(ctx, gateE2EIssue)
	if err != nil {
		t.Fatalf("推进到门失败：%v", err)
	}
	if s.Phase != flow.PhaseWaiting {
		t.Fatalf("应停在人工门：%+v", s)
	}
	d2, err := st.GetIssue(ctx, gateE2EIssue)
	if err != nil {
		t.Fatal(err)
	}
	if d2.Status != "waiting_human" {
		t.Fatalf("票应 waiting_human，得到 %s", d2.Status)
	}
	items, err := st.ListInbox(ctx, store.InboxPending)
	if err != nil || len(items) != 1 || items[0].Kind != store.InboxKindHumanGate {
		t.Fatalf("收件箱应有 1 条 human_gate：%+v err=%v", items, err)
	}
	t.Logf("验收①：票=%s，收件箱 %s：%s", d2.Status, items[0].ID, items[0].Prompt)

	// 人答复：补充上下文重跑，说明含口令与多行原文。
	note := "补充上下文：发布前必须核对口令 " + gateE2EMarker + "。\n请在回复里原样复述这个口令，并说明你已收到这份补充说明。"
	if _, err := st.DecideInbox(ctx, s.InboxID, store.InboxRerun, note); err != nil {
		t.Fatalf("答复重跑失败：%v", err)
	}

	// 续跑注入件：接 #110 continueTurn（原线程）。同时捕获 agent 本回合的文本输出。
	var agentText strings.Builder
	wire := cfg.buildGateRerunner(&captureDriver{Driver: drv, onText: func(s string) { agentText.WriteString(s) }},
		d, wsPath, thread)
	r.Rerun = wire

	// 验收③：说明原样进下一回合并被 agent 引用；重跑后同门重新入箱。
	s, err = r.Decide(ctx, gateE2EIssue, s.InboxID)
	if err != nil {
		t.Fatalf("按重跑答复推进失败：%v", err)
	}
	reply := agentText.String()
	if !strings.Contains(reply, gateE2EMarker) {
		t.Fatalf("agent 回复应引用说明里的口令 %q，实际回复：\n%s", gateE2EMarker, reply)
	}
	if s.Phase != flow.PhaseWaiting || s.Current != 1 {
		t.Fatalf("重跑后应重新停在同一道门：%+v", s)
	}
	d3, _ := st.GetIssue(ctx, gateE2EIssue)
	if d3.Status != "waiting_human" {
		t.Fatalf("重跑后票应回 waiting_human，得到 %s", d3.Status)
	}
	pending, _ := st.ListInbox(ctx, store.InboxPending)
	if len(pending) != 1 || pending[0].ID == items[0].ID || pending[0].ID != s.InboxID {
		t.Fatalf("重跑后应新建待处理条目（旧条目已处理）：%+v", pending)
	}

	// 续跑走的是原线程、回合序号递增：runs 应有第二行，thread_id 不变。
	runs, err := st.ListRuns(ctx, store.RunFilter{IssueID: gateE2EIssue})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("首回合 + 续跑应各一行 runs，得到 %d：%+v", len(runs), runs)
	}
	bySeq := map[int]store.Run{}
	for _, run := range runs {
		bySeq[run.TurnSeq] = run
	}
	if bySeq[1].ThreadID != thread.ID || bySeq[2].ThreadID != thread.ID {
		t.Fatalf("续跑应在原线程 %s：%+v", thread.ID, bySeq)
	}
	if bySeq[2].Status != store.RunOK {
		t.Fatalf("续跑回合应 ok，得到 %s", bySeq[2].Status)
	}
	// 提示词原样：续跑回合的说明事件与 inbox_rerun_note 原文一致（不被摘要/改写）。
	events, _ := st.ListRunEvents(ctx, gateE2EIssue)
	var sawNote bool
	for _, e := range events {
		if e.Kind == store.RunEventInboxRerunNote && e.Message == note {
			sawNote = true
		}
	}
	if !sawNote {
		t.Fatal("inbox_rerun_note 应保留人的说明原文")
	}
	t.Logf("验收③：agent 真引用口令 %q；续跑同线程 %s，turn_seq 1→2；回复：\n%s", gateE2EMarker, thread.ID, reply)

	// 验收②：新一轮批准 → 流程走完，票不再停在门。
	if _, err := st.DecideInbox(ctx, s.InboxID, store.InboxApprove, ""); err != nil {
		t.Fatalf("答复批准失败：%v", err)
	}
	s, err = r.Decide(ctx, gateE2EIssue, s.InboxID)
	if err != nil {
		t.Fatalf("批准后推进失败：%v", err)
	}
	if s.Phase != flow.PhaseDone {
		t.Fatalf("批准后流程应 done：%+v", s)
	}
	d4, _ := st.GetIssue(ctx, gateE2EIssue)
	if d4.Status != "done" {
		t.Fatalf("批准后票应 done，得到 %s", d4.Status)
	}
	t.Logf("验收②：批准后流程=%s 票=%s", s.Phase, d4.Status)
}

// seedIssueTurn1For 与 seedIssueTurn1 相同，但工单号可指定（人工门 e2e 用自己的票号）。
func seedIssueTurn1For(t *testing.T, ctx context.Context, st *store.Store, drv harness.Driver, modelName, issueID, prompt string) (store.IssueDetail, harness.Thread, string, string) {
	t.Helper()
	if _, err := st.SyncIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: strings.TrimPrefix(issueID, "file:"), Title: "人工门 e2e", Body: "验证补充上下文重跑", State: "todo"},
		Source: "file", WorkType: "code",
	}); err != nil {
		t.Fatalf("建工单失败：%v", err)
	}
	if _, err := st.ClaimIssue(ctx, issueID, "e2e", 0); err != nil {
		t.Fatalf("认领工单失败：%v", err)
	}
	d, err := st.GetIssue(ctx, issueID)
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
	res, err := drv.RunTurn(ctx, thread, harness.RunTurnParams{Prompt: prompt, OnEvent: func(harness.Event) {}})
	if err != nil || res.ExitReason != harness.ExitCompleted {
		t.Fatalf("首回合应完成以产生 rollout：err=%v exit=%q", err, res.ExitReason)
	}
	if err := st.FinishRun(ctx, run1, store.RunFinish{Status: store.RunOK, Model: modelName, Workspace: wsPath}); err != nil {
		t.Fatalf("收敛首回合运行失败：%v", err)
	}
	return d, thread, wsPath, run1
}

// captureDriver 包一层真 driver：只旁观文本事件（捕获 agent 回复），其余原样转发真实现。
// 不是 mock——回合仍由真 codex + 真 MiniMax 跑。
type captureDriver struct {
	harness.Driver
	onText func(string)
}

func (c *captureDriver) RunTurn(ctx context.Context, th harness.Thread, p harness.RunTurnParams) (harness.TurnResult, error) {
	inner := p.OnEvent
	p.OnEvent = func(e harness.Event) {
		if e.Type == harness.EventText && c.onText != nil {
			c.onText(e.Text)
		}
		if inner != nil {
			inner(e)
		}
	}
	return c.Driver.RunTurn(ctx, th, p)
}
