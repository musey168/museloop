package store

import (
	"context"
	"strings"
	"testing"
)

// 每个回合一行 runs、turn_seq 按工单逐次自增；不同工单各自从 1 起（#110）。
func TestStartRunTurnSeqIncrementsPerIssue(t *testing.T) {
	st := newIssueStore(t)
	ctx := context.Background()

	seqs := make([]int, 0, 3)
	for i := 0; i < 3; i++ {
		id, err := st.StartRun(ctx, Run{IssueID: "file:110", Attempt: 1})
		if err != nil {
			t.Fatalf("建运行失败：%v", err)
		}
		got, err := st.GetRun(ctx, id)
		if err != nil {
			t.Fatalf("查运行失败：%v", err)
		}
		seqs = append(seqs, got.TurnSeq)
	}
	if want := []int{1, 2, 3}; seqs[0] != want[0] || seqs[1] != want[1] || seqs[2] != want[2] {
		t.Fatalf("同一工单的回合序号应依次为 %v，实际 %v", want, seqs)
	}

	// 另一张工单从 1 重新起算，互不影响。
	otherID, err := st.StartRun(ctx, Run{IssueID: "file:other"})
	if err != nil {
		t.Fatalf("建运行失败：%v", err)
	}
	other, err := st.GetRun(ctx, otherID)
	if err != nil {
		t.Fatalf("查运行失败：%v", err)
	}
	if other.TurnSeq != 1 {
		t.Fatalf("不同工单的回合序号应从 1 起，得到 %d", other.TurnSeq)
	}
}

// 回合事件把回合序号写进 data.turn（不新增事件列）；工单级事件（无 run_id）不写。
func TestRunEventCarriesTurnInData(t *testing.T) {
	st := newIssueStore(t)
	ctx := context.Background()

	if _, err := st.StartRun(ctx, Run{IssueID: "file:110"}); err != nil {
		t.Fatalf("建首个运行失败：%v", err)
	}
	secondID, err := st.StartRun(ctx, Run{IssueID: "file:110"})
	if err != nil {
		t.Fatalf("建第二个运行失败：%v", err)
	}
	if err := st.AppendRunEventForRun(ctx, secondID, "file:110", RunEventText, "第二回合输出", nil); err != nil {
		t.Fatalf("写回合事件失败：%v", err)
	}

	events, err := st.ListRunEventsByRun(ctx, secondID, 0)
	if err != nil {
		t.Fatalf("列回合事件失败：%v", err)
	}
	if len(events) != 1 || !strings.Contains(events[0].Data, `"turn":2`) {
		t.Fatalf("回合事件 data 应含 turn=2，实际 %+v", events)
	}

	// 工单级事件不带 turn。
	if err := st.AppendRunEvent(ctx, "file:110", RunEventFailed, "工单级失败", nil); err != nil {
		t.Fatalf("写工单级事件失败：%v", err)
	}
	all, err := st.ListRunEvents(ctx, "file:110")
	if err != nil {
		t.Fatalf("列工单事件失败：%v", err)
	}
	for _, e := range all {
		if e.Kind == RunEventFailed && strings.Contains(e.Data, `"turn"`) {
			t.Fatalf("工单级事件不应带 turn，实际 %q", e.Data)
		}
	}
}
