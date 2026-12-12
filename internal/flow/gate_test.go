// @requires-live 真 SQLite 存储跑 #120 人工门五条验收的可单测部分：
// 停在门（waiting_human + 收件箱）、批准放行、补充上下文重跑（说明原样进下一回合提示词）、
// 打回上游（重置下游）、全程不等待输入（推进是同步函数，人只经收件箱介入）。
// agent 回合用脚本化注入件（不 mock 存储）；真 codex + MiniMax 的「说明被 agent 引用」见 scheduler 包 e2e。
package flow

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/store"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "musey.db"))
	if err != nil {
		t.Fatalf("打开存储失败：%v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	return st
}

func seedIssue(t *testing.T, st *store.Store, id string) {
	t.Helper()
	if _, err := st.UpsertIssue(context.Background(), store.IssueInput{
		Ticket: model.Ticket{ID: strings.TrimPrefix(id, "file:"), Title: "人工门票", State: "todo", Labels: []string{}, Extra: map[string]any{}},
		Source: "file",
	}); err != nil {
		t.Fatalf("造工单失败：%v", err)
	}
}

// gateFlow 是一条最小三段流程：干活 → 人工门 → 收尾。
func gateFlow() Flow {
	return Flow{ID: "gate-demo", Nodes: []Node{
		{ID: "work", Kind: NodeAgent},
		{ID: "review", Kind: NodeHumanGate, Prompt: "请检查产出"},
		{ID: "ship", Kind: NodeAgent},
	}}
}

// recorder 记录注入件的调用，充当脚本化 agent 回合。
type recorder struct {
	executed []string
	reruns   []string
	redos    []string
}

func (rec *recorder) execute(_ context.Context, issueID string, node Node, redo string) (AgentResult, error) {
	rec.executed = append(rec.executed, node.ID)
	rec.redos = append(rec.redos, redo)
	return AgentResult{RunID: "run-" + node.ID, ThreadID: "th-" + node.ID}, nil
}

func (rec *recorder) rerun(_ context.Context, issueID string, node Node, prompt string) (AgentResult, error) {
	rec.reruns = append(rec.reruns, prompt)
	return AgentResult{RunID: "run-rerun", ThreadID: "th-" + node.ID}, nil
}

func newRunner(t *testing.T, st *store.Store, f Flow, rec *recorder) *Runner {
	t.Helper()
	r, err := NewRunner(f, st)
	if err != nil {
		t.Fatalf("建 Runner 失败：%v", err)
	}
	r.Execute = rec.execute
	r.Rerun = rec.rerun
	return r
}

// 验收①：走到人工门就停——票 waiting_human，收件箱能看到对应条目；重复推进幂等（同门一条）。
func TestAdvanceStopsAtHumanGate(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	seedIssue(t, st, "file:120")
	rec := &recorder{}
	r := newRunner(t, st, gateFlow(), rec)

	s, err := r.Advance(ctx, "file:120")
	if err != nil {
		t.Fatalf("推进失败：%v", err)
	}
	if s.Phase != PhaseWaiting || s.Current != 1 {
		t.Fatalf("应停在人工门（下标 1、waiting_human），得到 %+v", s)
	}
	if len(rec.executed) != 1 || rec.executed[0] != "work" {
		t.Fatalf("应只执行了门前 agent 节点 work，得到 %v", rec.executed)
	}
	d, err := st.GetIssue(ctx, "file:120")
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != "waiting_human" {
		t.Fatalf("票应停在 waiting_human，得到 %s", d.Status)
	}
	items, err := st.ListInbox(ctx, store.InboxPending)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Kind != store.InboxKindHumanGate || items[0].IssueID != "file:120" {
		t.Fatalf("收件箱应有 1 条 human_gate：%+v", items)
	}
	if items[0].ID != s.InboxID {
		t.Fatalf("快照里的收件箱 id 应与条目一致：%s vs %s", s.InboxID, items[0].ID)
	}
	if !strings.Contains(items[0].Prompt, "「work」已完成") || !strings.Contains(items[0].Prompt, "确认后继续「ship」") ||
		!strings.Contains(items[0].Prompt, "打回可退回「work」") || !strings.Contains(items[0].Prompt, "确认要求：请检查产出") {
		t.Fatalf("给人看的确认说明不完整：%s", items[0].Prompt)
	}

	// 重复推进幂等：不重复执行、不重复入队。
	s2, err := r.Advance(ctx, "file:120")
	if err != nil {
		t.Fatalf("重复推进失败：%v", err)
	}
	if s2.InboxID != s.InboxID || len(rec.executed) != 1 {
		t.Fatalf("重复推进应幂等：%+v，执行 %v", s2, rec.executed)
	}
	items, _ = st.ListInbox(ctx, store.InboxPending)
	if len(items) != 1 {
		t.Fatalf("同门应只有一条待处理，得到 %d", len(items))
	}
	t.Logf("停在门：票=%s 收件箱=%s 说明=%s", d.Status, s.InboxID, items[0].Prompt)
}

// decide 是「人在命令行答复 → 引擎按答复推进」的完整路径：先 DecideInbox 落库，再 Decide 路由。
func decide(t *testing.T, st *store.Store, r *Runner, inboxID, decision, note string) State {
	t.Helper()
	ctx := context.Background()
	if _, err := st.DecideInbox(ctx, inboxID, decision, note); err != nil {
		t.Fatalf("答复收件箱失败：%v", err)
	}
	s, err := r.Decide(ctx, "file:120", inboxID)
	if err != nil {
		t.Fatalf("按答复推进失败：%v", err)
	}
	return s
}

// 验收②：批准→流程继续往后走（ship 执行），票不再停在门，流程终态 done。
func TestApproveContinuesPastGate(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	seedIssue(t, st, "file:120")
	rec := &recorder{}
	r := newRunner(t, st, gateFlow(), rec)
	s, err := r.Advance(ctx, "file:120")
	if err != nil {
		t.Fatal(err)
	}

	s = decide(t, st, r, s.InboxID, store.InboxApprove, "")
	if s.Phase != PhaseDone {
		t.Fatalf("批准后流程应走完（done），得到 %+v", s)
	}
	if len(rec.executed) != 2 || rec.executed[1] != "ship" {
		t.Fatalf("批准后应继续执行 ship，得到 %v", rec.executed)
	}
	d, err := st.GetIssue(ctx, "file:120")
	if err != nil {
		t.Fatal(err)
	}
	if d.Status == "waiting_human" {
		t.Fatalf("批准后票不应再停在门，得到 %s", d.Status)
	}
	if d.Status != "done" {
		t.Fatalf("末节点完成后票应 done，得到 %s", d.Status)
	}
	for _, id := range []string{"work", "review", "ship"} {
		got, err := r.NodeStatus(s, id)
		if err != nil {
			t.Fatal(err)
		}
		if got != NodeDone {
			t.Fatalf("终态后节点 %s 应 done，得到 %s", id, got)
		}
	}
	pending, _ := st.ListInbox(ctx, store.InboxPending)
	if len(pending) != 0 {
		t.Fatalf("批准后收件箱不应再有待处理：%+v", pending)
	}
	t.Logf("批准放行：执行序列=%v 票=%s 流程=%s", rec.executed, d.Status, s.Phase)
}

// 验收③（单测部分）：补充上下文重跑——人写的说明原样出现在续跑提示词里（含多行与特殊字符），
// 经 Rerun 注入件在原线程续跑；重跑后同门重新入收件箱，票仍 waiting_human，流程不越过门。
func TestRerunFeedsNoteVerbatimAndRewaits(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	seedIssue(t, st, "file:120")
	rec := &recorder{}
	r := newRunner(t, st, gateFlow(), rec)
	s, err := r.Advance(ctx, "file:120")
	if err != nil {
		t.Fatal(err)
	}

	note := "补充上下文：预算上限改成 42 美元。\n第二行：保留 \"引号\" 与 100% 原样。"
	s = decide(t, st, r, s.InboxID, store.InboxRerun, note)
	if len(rec.reruns) != 1 {
		t.Fatalf("应续跑一个回合，得到 %d", len(rec.reruns))
	}
	if !strings.Contains(rec.reruns[0], note) {
		t.Fatalf("人的说明必须原样进下一回合提示词：\n%s", rec.reruns[0])
	}
	if len(rec.executed) != 1 {
		t.Fatalf("重跑不是重新派工，不应再执行 agent 节点：%v", rec.executed)
	}
	if s.Phase != PhaseWaiting || s.Current != 1 {
		t.Fatalf("重跑后应重新停在同一道门，得到 %+v", s)
	}
	d, _ := st.GetIssue(ctx, "file:120")
	if d.Status != "waiting_human" {
		t.Fatalf("重跑后票应回 waiting_human，得到 %s", d.Status)
	}
	pending, _ := st.ListInbox(ctx, store.InboxPending)
	if len(pending) != 1 || pending[0].ID == s.InboxID {
		// 新条目 id 应不同于旧条目（旧的已处理），且快照指向新条目。
		if len(pending) == 1 && pending[0].ID != s.InboxID {
			t.Fatalf("快照应指向新待处理条目：%+v vs %s", pending[0], s.InboxID)
		}
	}
	if len(pending) != 1 {
		t.Fatalf("重跑后同门应重新入箱一条，得到 %d", len(pending))
	}
	if pending[0].ID != s.InboxID {
		t.Fatalf("快照应指向新条目：%s vs %s", s.InboxID, pending[0].ID)
	}
	// 消费的是 inbox_rerun_note 事件原文。
	events, _ := st.ListRunEvents(ctx, "file:120")
	var found bool
	for _, e := range events {
		if e.Kind == store.RunEventInboxRerunNote && e.Message == note {
			found = true
		}
	}
	if !found {
		t.Fatal("run_events 里应有原样的 inbox_rerun_note")
	}
	t.Logf("重跑提示词（含原文）：\n%s", rec.reruns[0])

	// 新一轮批准仍能放行。
	s = decide(t, st, r, s.InboxID, store.InboxApprove, "")
	if s.Phase != PhaseDone {
		t.Fatalf("重跑后批准应走完流程，得到 %+v", s)
	}
}

// 验收④：打回上游→退回指定上游节点重做，该节点及其下游状态重置；重做后走回人工门再次等人。
func TestRejectResetsDownstreamAndRedoes(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	seedIssue(t, st, "file:120")
	rec := &recorder{}
	f := Flow{ID: "gate-long", Nodes: []Node{
		{ID: "plan", Kind: NodeAgent},
		{ID: "build", Kind: NodeAgent},
		{ID: "review", Kind: NodeHumanGate, RejectTo: "plan"},
		{ID: "ship", Kind: NodeAgent},
	}}
	r := newRunner(t, st, f, rec)
	s, err := r.Advance(ctx, "file:120")
	if err != nil {
		t.Fatal(err)
	}
	if s.Current != 2 {
		t.Fatalf("应停在 review（下标 2），得到 %+v", s)
	}

	s = decide(t, st, r, s.InboxID, store.InboxReject, "方案不对，按 B 方案重来")
	if s.Current != 2 || s.Phase != PhaseWaiting {
		t.Fatalf("重做后应走回人工门，得到 %+v", s)
	}
	// plan、build 都重做了（打回目标及其到门之间的节点全部重置重跑）。
	want := []string{"plan", "build", "plan", "build"}
	if fmt.Sprint(rec.executed) != fmt.Sprint(want) {
		t.Fatalf("重做序列应为 %v，得到 %v", want, rec.executed)
	}
	if rec.redos[2] != "方案不对，按 B 方案重来" {
		t.Fatalf("打回说明应原样交给重做回合，得到 %q", rec.redos[2])
	}
	// ship（门下游）从未执行且状态 pending：重置后不残留 done。
	got, err := r.NodeStatus(s, "ship")
	if err != nil {
		t.Fatal(err)
	}
	if got != NodePending {
		t.Fatalf("下游 ship 应重置为 pending，得到 %s", got)
	}
	// 重置留痕：事件里有打回与重置说明。
	events, _ := st.ListRunEvents(ctx, "file:120")
	var sawReset bool
	for _, e := range events {
		if e.Kind == RunEventFlowState && strings.Contains(e.Message, "打回") && strings.Contains(e.Message, "重置") {
			sawReset = true
		}
	}
	if !sawReset {
		t.Fatal("run_events 应留下打回重置事件")
	}
	pending, _ := st.ListInbox(ctx, store.InboxPending)
	if len(pending) != 1 || pending[0].ID != s.InboxID {
		t.Fatalf("重做后应重新入箱等确认：%+v", pending)
	}
	t.Logf("打回重做：执行序列=%v，ship=%s，新条目=%s", rec.executed, got, s.InboxID)
}

// 打回缺省目标：未配置 RejectTo 时退回最近的上游 agent 节点。
func TestRejectDefaultsToNearestUpstream(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	seedIssue(t, st, "file:120")
	rec := &recorder{}
	f := Flow{ID: "gate-default", Nodes: []Node{
		{ID: "plan", Kind: NodeAgent},
		{ID: "build", Kind: NodeAgent},
		{ID: "review", Kind: NodeHumanGate},
	}}
	r := newRunner(t, st, f, rec)
	s, err := r.Advance(ctx, "file:120")
	if err != nil {
		t.Fatal(err)
	}
	s = decide(t, st, r, s.InboxID, store.InboxReject, "")
	want := []string{"plan", "build", "build"}
	if fmt.Sprint(rec.executed) != fmt.Sprint(want) {
		t.Fatalf("缺省应只重做最近上游 build：%v，得到 %v", want, rec.executed)
	}
	if s.Phase != PhaseWaiting {
		t.Fatalf("重做后应回门等人，得到 %+v", s)
	}
}

// 验收⑤（流程侧）：agent 节点执行不等待人——Advance 一次调用即推进到门；
// 人未答复前流程绝不越过门（重复 Advance 不执行门后节点）；未答复条目不能推进。
func TestAgentNeverWaitsForHumanInput(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	seedIssue(t, st, "file:120")
	rec := &recorder{}
	r := newRunner(t, st, gateFlow(), rec)
	s, err := r.Advance(ctx, "file:120")
	if err != nil {
		t.Fatal(err)
	}
	// 未答复就推进：报错且不执行任何节点。
	if _, err := r.Decide(ctx, "file:120", s.InboxID); err == nil || !strings.Contains(err.Error(), "还没答复") {
		t.Fatalf("未答复应拒绝推进，得到 %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := r.Advance(ctx, "file:120"); err != nil {
			t.Fatal(err)
		}
	}
	if len(rec.executed) != 1 {
		t.Fatalf("人未批准前不得执行门后节点：%v", rec.executed)
	}
	// 不是当前条目的旧答复不能重复推进。
	s2 := decide(t, st, r, s.InboxID, store.InboxApprove, "")
	if s2.Phase != PhaseDone {
		t.Fatalf("批准后应 done：%+v", s2)
	}
	if _, err := r.Decide(ctx, "file:120", s.InboxID); !errors.Is(err, ErrNotWaiting) {
		t.Fatalf("流程已终态，重复答复应报 ErrNotWaiting，得到 %v", err)
	}
	t.Log("agent 不等待输入：门后节点只在人批准后执行；重复推进/旧条目均被拒绝")
}

// 续跑失败：释放认领、票回 todo 可再处理、流程落 failed 快照，不静默吞错。
func TestRerunFailureReleasesIssue(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	seedIssue(t, st, "file:120")
	rec := &recorder{}
	r := newRunner(t, st, gateFlow(), rec)
	r.Rerun = func(context.Context, string, Node, string) (AgentResult, error) {
		return AgentResult{}, errors.New("上下文丢失")
	}
	s, err := r.Advance(ctx, "file:120")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DecideInbox(ctx, s.InboxID, store.InboxRerun, "换个思路"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Decide(ctx, "file:120", s.InboxID); err == nil || !strings.Contains(err.Error(), "上下文丢失") {
		t.Fatalf("续跑失败应显式报错，得到 %v", err)
	}
	d, _ := st.GetIssue(ctx, "file:120")
	if d.Status != "todo" {
		t.Fatalf("续跑失败后票应回 todo 可再处理，得到 %s", d.Status)
	}
	loaded, err := r.Load(ctx, "file:120")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Phase != PhaseFailed {
		t.Fatalf("流程应落 failed 快照，得到 %+v", loaded)
	}
}

// 未注入 Rerun 时选重跑：显式报错，绝不静默丢说明。
func TestRerunWithoutFuncFails(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	seedIssue(t, st, "file:120")
	rec := &recorder{}
	r := newRunner(t, st, gateFlow(), rec)
	r.Rerun = nil
	s, err := r.Advance(ctx, "file:120")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DecideInbox(ctx, s.InboxID, store.InboxRerun, "说明"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Decide(ctx, "file:120", s.InboxID); err == nil || !strings.Contains(err.Error(), "未注入续跑入口") {
		t.Fatalf("缺续跑入口应报错，得到 %v", err)
	}
}

// 流程定义校验：首节点必须 agent、打回目标必须是前面的 agent 节点、类型与 ID 合法。
func TestFlowValidation(t *testing.T) {
	st := openStore(t)
	bad := []Flow{
		{ID: "", Nodes: []Node{{ID: "a", Kind: NodeAgent}}},
		{ID: "f", Nodes: nil},
		{ID: "f", Nodes: []Node{{ID: "g", Kind: NodeHumanGate}}},
		{ID: "f", Nodes: []Node{{ID: "a", Kind: NodeAgent}, {ID: "a", Kind: NodeAgent}}},
		{ID: "f", Nodes: []Node{{ID: "a", Kind: "branch"}}},
		{ID: "f", Nodes: []Node{{ID: "a", Kind: NodeAgent}, {ID: "g", Kind: NodeHumanGate, RejectTo: "missing"}}},
		{ID: "f", Nodes: []Node{{ID: "a", Kind: NodeAgent}, {ID: "g", Kind: NodeHumanGate, RejectTo: "g"}}},
	}
	for i, f := range bad {
		if _, err := NewRunner(f, st); err == nil {
			t.Errorf("第 %d 个非法定义应被拒绝：%+v", i, f)
		}
	}
}

// 状态持久化：流程状态只落 run_events——关掉存储重开（等价引擎重启），
// 新 Runner 仍能读回「停在门上」的状态并继续按答复推进，不丢门。
func TestStateSurvivesStoreReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "musey.db")
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	seedIssue(t, st, "file:120")
	rec := &recorder{}
	r := newRunner(t, st, gateFlow(), rec)
	s, err := r.Advance(ctx, "file:120")
	if err != nil {
		t.Fatal(err)
	}
	inboxID := s.InboxID
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st2, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	rec2 := &recorder{}
	r2 := newRunner(t, st2, gateFlow(), rec2)
	loaded, err := r2.Load(ctx, "file:120")
	if err != nil {
		t.Fatalf("重启后读流程状态失败：%v", err)
	}
	if loaded.Phase != PhaseWaiting || loaded.InboxID != inboxID || loaded.Current != 1 {
		t.Fatalf("重启后应仍停在门上：%+v（原 %+v）", loaded, s)
	}
	// 重启后批准照常放行（旧 Runner 的内存态不参与）。
	if _, err := st2.DecideInbox(ctx, inboxID, store.InboxApprove, ""); err != nil {
		t.Fatal(err)
	}
	s2, err := r2.Decide(ctx, "file:120", inboxID)
	if err != nil {
		t.Fatalf("重启后批准推进失败：%v", err)
	}
	if s2.Phase != PhaseDone || len(rec2.executed) != 1 || rec2.executed[0] != "ship" {
		t.Fatalf("重启后应只补跑门后节点并 done：%+v %v", s2, rec2.executed)
	}
	t.Logf("重启恢复：门=%s 批准后执行=%v 流程=%s", inboxID, rec2.executed, s2.Phase)
}
