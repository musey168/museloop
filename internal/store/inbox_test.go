package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/musey168/museloop/internal/model"
)

func seedInboxIssue(t *testing.T, st *Store, id, title string) {
	t.Helper()
	if _, err := st.UpsertIssue(context.Background(), IssueInput{
		Ticket: model.Ticket{ID: strings.TrimPrefix(id, "file:"), Title: title, State: "todo", Labels: []string{}, Extra: map[string]any{}},
		Source: "file",
	}); err != nil {
		t.Fatalf("造工单失败：%v", err)
	}
}

func TestEnqueueInboxRoundTrip(t *testing.T) {
	st := openMigrated(t, t.TempDir()+"/musey.db")
	ctx := context.Background()
	seedInboxIssue(t, st, "file:119", "待确认收件箱票")
	if err := st.MarkWaitingHuman(ctx, "file:119"); err != nil {
		t.Fatalf("推进到待确认失败：%v", err)
	}

	id, err := st.EnqueueInbox(ctx, InboxEntry{
		IssueID:  "file:119",
		Kind:     InboxKindVerifyFinal,
		Prompt:   "PR #7 已就绪，四层验证已过前三层，请做最终人工验收",
		Evidence: map[string]any{"run_id": "run-1", "pr": 7, "gates": []string{"go test ./...", "go vet ./..."}},
	})
	if err != nil {
		t.Fatalf("入收件箱失败：%v", err)
	}

	items, err := st.ListInbox(ctx, InboxPending)
	if err != nil {
		t.Fatalf("列收件箱失败：%v", err)
	}
	if len(items) != 1 {
		t.Fatalf("应有 1 条待处理，得到 %d", len(items))
	}
	it := items[0]
	if it.ID != id || it.IssueID != "file:119" || it.Kind != InboxKindVerifyFinal || it.State != InboxPending {
		t.Fatalf("条目字段不对：%+v", it)
	}
	if it.Prompt == "" || it.CreatedAt == "" {
		t.Fatalf("条目缺问题或创建时间：%+v", it)
	}
	if it.Evidence["run_id"] != "run-1" {
		t.Fatalf("证据丢失：%+v", it.Evidence)
	}
	if len(it.Options) != 3 {
		t.Fatalf("可选动作应有 3 个（批准/驳回/补充上下文重跑），得到 %v", it.Options)
	}
	t.Logf("入收件箱：%s 工单=%s 门=%s 问题=%s 证据=%v 动作=%v", it.ID, it.IssueID, it.Kind, it.Prompt, it.Evidence, it.Options)
}

// 入队条件：只有停在人工门（waiting_human）的票能入收件箱；
// todo / running / done / failed（门禁没过或被挡下）一律拒绝，票不会出现在收件箱。
func TestEnqueueInboxOnlyWhenWaitingHuman(t *testing.T) {
	st := openMigrated(t, t.TempDir()+"/musey.db")
	ctx := context.Background()
	for _, status := range []string{"todo", "running", "done", "failed"} {
		id := "file:" + status
		if _, err := st.UpsertIssue(ctx, IssueInput{
			Ticket: model.Ticket{ID: status, Title: "状态票", State: "todo", Labels: []string{}, Extra: map[string]any{}},
			Source: "file", Status: status,
		}); err != nil {
			t.Fatalf("造 %s 工单失败：%v", status, err)
		}
		_, err := st.EnqueueInbox(ctx, InboxEntry{IssueID: id, Kind: InboxKindHumanGate, Prompt: "需要人确认"})
		if err == nil || !strings.Contains(err.Error(), "人工门") {
			t.Fatalf("状态 %s 应拒绝入收件箱，得到 err=%v", status, err)
		}
	}
	items, err := st.ListInbox(ctx, "")
	if err != nil {
		t.Fatalf("列收件箱失败：%v", err)
	}
	if len(items) != 0 {
		t.Fatalf("未过人工门的票不应出现在收件箱，得到 %d 条", len(items))
	}
	t.Log("todo / running / done / failed 全部拒绝入收件箱，收件箱为空")
}

func TestEnqueueInboxRejectsBadInput(t *testing.T) {
	st := openMigrated(t, t.TempDir()+"/musey.db")
	ctx := context.Background()
	seedInboxIssue(t, st, "file:119", "待确认票")
	if err := st.MarkWaitingHuman(ctx, "file:119"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		in   InboxEntry
		want string
	}{
		{"缺工单", InboxEntry{Kind: InboxKindHumanGate, Prompt: "问题"}, "工单"},
		{"未知门类型", InboxEntry{IssueID: "file:119", Kind: "whatever", Prompt: "问题"}, "类型"},
		{"缺问题", InboxEntry{IssueID: "file:119", Kind: InboxKindHumanGate}, "问题"},
		{"工单不存在", InboxEntry{IssueID: "file:nope", Kind: InboxKindHumanGate, Prompt: "问题"}, "不存在"},
	}
	for _, c := range cases {
		if _, err := st.EnqueueInbox(ctx, c.in); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s：应报错含 %q，得到 %v", c.name, c.want, err)
		}
	}
}

// 批准：条目变已处理并留痕（decision / decided_at / note），票按批准继续往下走（done）。
func TestDecideInboxApproveMovesIssueDone(t *testing.T) {
	st := openMigrated(t, t.TempDir()+"/musey.db")
	ctx := context.Background()
	seedInboxIssue(t, st, "file:119", "批准票")
	if err := st.MarkWaitingHuman(ctx, "file:119"); err != nil {
		t.Fatal(err)
	}
	id, err := st.EnqueueInbox(ctx, InboxEntry{IssueID: "file:119", Kind: InboxKindVerifyFinal, Prompt: "请最终验收", Evidence: map[string]any{"run_id": "run-9"}})
	if err != nil {
		t.Fatal(err)
	}

	got, err := st.DecideInbox(ctx, id, InboxApprove, "验收通过")
	if err != nil {
		t.Fatalf("批准失败：%v", err)
	}
	if got.State != InboxApproved || got.Decision != InboxApprove || got.DecidedAt == "" || got.Note != "验收通过" {
		t.Fatalf("批准后条目留痕不对：%+v", got)
	}
	iss, err := st.GetIssue(ctx, "file:119")
	if err != nil {
		t.Fatal(err)
	}
	if iss.Status != "done" {
		t.Fatalf("批准后票应 done（继续往下走），得到 %s", iss.Status)
	}
	assertInboxDecisionEvent(t, st, "file:119", id, InboxApprove, "done")
	t.Logf("批准：条目=%s state=%s note=%s，票状态=%s", got.ID, got.State, got.Note, iss.Status)
}

// 驳回：条目变已处理，票按驳回去向走（failed=打回上游重做）并留下记录。
func TestDecideInboxRejectMovesIssueFailed(t *testing.T) {
	st := openMigrated(t, t.TempDir()+"/musey.db")
	ctx := context.Background()
	seedInboxIssue(t, st, "file:119", "驳回票")
	if err := st.MarkWaitingHuman(ctx, "file:119"); err != nil {
		t.Fatal(err)
	}
	id, err := st.EnqueueInbox(ctx, InboxEntry{IssueID: "file:119", Kind: InboxKindHumanGate, Prompt: "这个方案行不行？"})
	if err != nil {
		t.Fatal(err)
	}

	got, err := st.DecideInbox(ctx, id, InboxReject, "方案不行，打回重做")
	if err != nil {
		t.Fatalf("驳回失败：%v", err)
	}
	if got.State != InboxRejected || got.Decision != InboxReject || got.DecidedAt == "" {
		t.Fatalf("驳回后条目留痕不对：%+v", got)
	}
	iss, err := st.GetIssue(ctx, "file:119")
	if err != nil {
		t.Fatal(err)
	}
	if iss.Status != "failed" {
		t.Fatalf("驳回后票应 failed（打回上游），得到 %s", iss.Status)
	}
	assertInboxDecisionEvent(t, st, "file:119", id, InboxReject, "failed")
	t.Logf("驳回：条目=%s state=%s，票状态=%s，理由=%s", got.ID, got.State, iss.Status, got.Note)
}

// 补充上下文重跑：人的说明原样落进运行事件（下一回合的输入），票回 todo 重新可派。
func TestDecideInboxRerunKeepsNoteAndRequeues(t *testing.T) {
	st := openMigrated(t, t.TempDir()+"/musey.db")
	ctx := context.Background()
	seedInboxIssue(t, st, "file:119", "重跑票")
	if err := st.MarkWaitingHuman(ctx, "file:119"); err != nil {
		t.Fatal(err)
	}
	id, err := st.EnqueueInbox(ctx, InboxEntry{IssueID: "file:119", Kind: InboxKindEscalation, Prompt: "重试到顶，需要人"})
	if err != nil {
		t.Fatal(err)
	}

	note := "先跑 go test ./internal/store/ 再改迁移，注意别动 014"
	got, err := st.DecideInbox(ctx, id, InboxRerun, note)
	if err != nil {
		t.Fatalf("重跑失败：%v", err)
	}
	if got.State != InboxRerun || got.Decision != InboxRerun || got.Note != note {
		t.Fatalf("重跑后条目留痕不对：%+v", got)
	}
	iss, err := st.GetIssue(ctx, "file:119")
	if err != nil {
		t.Fatal(err)
	}
	if iss.Status != "todo" {
		t.Fatalf("重跑后票应回 todo（重新可派），得到 %s", iss.Status)
	}
	events, err := st.ListRunEvents(ctx, "file:119")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range events {
		if e.Kind == RunEventInboxRerunNote && strings.Contains(e.Message, note) {
			found = true
		}
	}
	if !found {
		t.Fatalf("补充上下文应原样落进运行事件，events=%+v", events)
	}
	assertInboxDecisionEvent(t, st, "file:119", id, InboxRerun, "todo")
	t.Logf("重跑：条目=%s state=%s，票状态=%s，说明已落事件", got.ID, got.State, iss.Status)
}

// rerun 必须带补充说明；未知决策拒绝。
func TestDecideInboxValidatesInput(t *testing.T) {
	st := openMigrated(t, t.TempDir()+"/musey.db")
	ctx := context.Background()
	seedInboxIssue(t, st, "file:119", "校验票")
	if err := st.MarkWaitingHuman(ctx, "file:119"); err != nil {
		t.Fatal(err)
	}
	id, err := st.EnqueueInbox(ctx, InboxEntry{IssueID: "file:119", Kind: InboxKindHumanGate, Prompt: "确认？"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DecideInbox(ctx, id, InboxRerun, "   "); err == nil || !strings.Contains(err.Error(), "说明") {
		t.Fatalf("rerun 缺说明应报错，得到 %v", err)
	}
	if _, err := st.DecideInbox(ctx, id, "whatever", ""); err == nil || !strings.Contains(err.Error(), "决策") {
		t.Fatalf("未知决策应报错，得到 %v", err)
	}
	if _, err := st.DecideInbox(ctx, "inbox-nope", InboxApprove, ""); !errors.Is(err, ErrInboxNotFound) {
		t.Fatalf("不存在的条目应报 ErrInboxNotFound，得到 %v", err)
	}
}

// 已处理的条目不能重复答复（409 语义在 store 层用 ErrInboxDecided 表达）。
func TestDecideInboxTwiceConflicts(t *testing.T) {
	st := openMigrated(t, t.TempDir()+"/musey.db")
	ctx := context.Background()
	seedInboxIssue(t, st, "file:119", "重复答复票")
	if err := st.MarkWaitingHuman(ctx, "file:119"); err != nil {
		t.Fatal(err)
	}
	id, err := st.EnqueueInbox(ctx, InboxEntry{IssueID: "file:119", Kind: InboxKindHumanGate, Prompt: "确认？"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DecideInbox(ctx, id, InboxApprove, "同意"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DecideInbox(ctx, id, InboxReject, "又反悔"); !errors.Is(err, ErrInboxDecided) {
		t.Fatalf("重复答复应报 ErrInboxDecided，得到 %v", err)
	}
	items, err := st.ListInbox(ctx, InboxApproved)
	if err != nil || len(items) != 1 || items[0].Note != "同意" {
		t.Fatalf("首次批准的留痕应保持不变：%+v err=%v", items, err)
	}
}

// 持久化：关库重开（等价重启引擎）后，待处理与已处理条目都在，人工门收件箱永久保留。
func TestInboxSurvivesRestart(t *testing.T) {
	path := t.TempDir() + "/musey.db"
	ctx := context.Background()
	st := openMigrated(t, path)
	seedInboxIssue(t, st, "file:119", "重启票")
	seedInboxIssue(t, st, "file:120", "已处理票")
	for _, id := range []string{"file:119", "file:120"} {
		if err := st.MarkWaitingHuman(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	pendingID, err := st.EnqueueInbox(ctx, InboxEntry{IssueID: "file:119", Kind: InboxKindHumanGate, Prompt: "等人批准", Evidence: map[string]any{"pr": 12}})
	if err != nil {
		t.Fatal(err)
	}
	decidedID, err := st.EnqueueInbox(ctx, InboxEntry{IssueID: "file:120", Kind: InboxKindVerifyFinal, Prompt: "请验收"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DecideInbox(ctx, decidedID, InboxApprove, "验收通过"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st2 := openMigrated(t, path)
	pending, err := st2.ListInbox(ctx, InboxPending)
	if err != nil || len(pending) != 1 || pending[0].ID != pendingID || pending[0].Evidence["pr"] == nil {
		t.Fatalf("重启后待处理条目应还在且证据齐全：%+v err=%v", pending, err)
	}
	all, err := st2.ListInbox(ctx, "")
	if err != nil || len(all) != 2 {
		t.Fatalf("重启后全部条目（含已处理）应都在：%d err=%v", len(all), err)
	}
	for _, it := range all {
		if it.ID == decidedID && (it.State != InboxApproved || it.Note != "验收通过" || it.DecidedAt == "") {
			t.Fatalf("重启后已处理条目留痕应保留：%+v", it)
		}
	}
	t.Logf("重启后仍在：待处理 %d 条、全部 %d 条，批准留痕保留", len(pending), len(all))
}

// 同一张票同一道门同时只有一条待处理：重复入队幂等返回已有条目，不刷屏。
func TestEnqueueInboxIdempotentPerGate(t *testing.T) {
	st := openMigrated(t, t.TempDir()+"/musey.db")
	ctx := context.Background()
	seedInboxIssue(t, st, "file:119", "幂等票")
	if err := st.MarkWaitingHuman(ctx, "file:119"); err != nil {
		t.Fatal(err)
	}
	first, err := st.EnqueueInbox(ctx, InboxEntry{IssueID: "file:119", Kind: InboxKindHumanGate, Prompt: "第一次"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.EnqueueInbox(ctx, InboxEntry{IssueID: "file:119", Kind: InboxKindHumanGate, Prompt: "第二次"})
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("同门重复入队应返回同一条目：%s vs %s", first, second)
	}
	items, err := st.ListInbox(ctx, InboxPending)
	if err != nil || len(items) != 1 || items[0].Prompt != "第一次" {
		t.Fatalf("同门待处理应只有 1 条且保留首次内容：%+v err=%v", items, err)
	}
	// 答复后同门可以再入队（新一轮人工门是新条目）。
	if _, err := st.DecideInbox(ctx, first, InboxApprove, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWaitingHuman(ctx, "file:119"); err != nil {
		t.Fatal(err)
	}
	third, err := st.EnqueueInbox(ctx, InboxEntry{IssueID: "file:119", Kind: InboxKindHumanGate, Prompt: "新一轮"})
	if err != nil || third == first {
		t.Fatalf("答复后同门应能再入队新条目：%s err=%v", third, err)
	}
}

func assertInboxDecisionEvent(t *testing.T, st *Store, issueID, inboxID, decision, issueStatus string) {
	t.Helper()
	events, err := st.ListRunEvents(context.Background(), issueID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Kind == RunEventInboxDecision && strings.Contains(e.Data, inboxID) &&
			strings.Contains(e.Data, decision) && strings.Contains(e.Data, issueStatus) {
			return
		}
	}
	t.Fatalf("缺少人工门答复留痕事件（inbox=%s decision=%s status=%s）：%+v", inboxID, decision, issueStatus, events)
}
