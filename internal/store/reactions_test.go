package store

import (
	"context"
	"testing"
	"time"
)

// 一票一类只有一行：反复登记不新增、不清掉已记的触发次数。
func TestEnsureReactionIdempotent(t *testing.T) {
	ctx := context.Background()
	st := newIssueStore(t)
	now := time.Now().UTC()

	if _, err := st.EnsureReaction(ctx, "github:o/r#1", "ci_failure", true, now); err != nil {
		t.Fatalf("首次登记反应失败：%v", err)
	}
	if err := st.MarkReactionFired(ctx, "github:o/r#1", "ci_failure", ReactionFire{
		At: now, Attempts: 2, Fingerprint: "sha-1", Payload: `{"logs":"红"}`,
		CooldownUntil: now.Add(5 * time.Minute), NextCheckAt: now.Add(time.Minute),
	}); err != nil {
		t.Fatalf("记一次触发失败：%v", err)
	}
	if _, err := st.EnsureReaction(ctx, "github:o/r#1", "ci_failure", true, now); err != nil {
		t.Fatalf("重复登记反应失败：%v", err)
	}

	got, ok, err := st.GetReaction(ctx, "github:o/r#1", "ci_failure")
	if err != nil || !ok {
		t.Fatalf("应能读到反应：ok=%v err=%v", ok, err)
	}
	if got.State != ReactionFired || got.Attempts != 2 {
		t.Fatalf("重复登记应保留 state=fired、attempts=2，得到 %+v", got)
	}
	if !got.NextCheckAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("重复登记应保留 next_check_at，得到 %s", got.NextCheckAt)
	}
}

// 到期查询按类各查各的：一类没到期不影响另一类；关停、已用尽、已升级的行都不再被选中。
func TestListDueReactionsPerKind(t *testing.T) {
	ctx := context.Background()
	st := newIssueStore(t)
	now := time.Now().UTC()

	for _, issueID := range []string{"github:o/r#1", "github:o/r#2"} {
		for _, kind := range []string{"ci_failure", "review_comments"} {
			if _, err := st.EnsureReaction(ctx, issueID, kind, true, now); err != nil {
				t.Fatalf("登记 %s/%s 失败：%v", issueID, kind, err)
			}
		}
	}
	// 评审类推到很远：这一类本刻不该有任何行到期。
	if err := st.NoteReactionCheck(ctx, "github:o/r#1", "review_comments", now, now.Add(time.Hour), 1); err != nil {
		t.Fatalf("推迟评审类失败：%v", err)
	}
	if err := st.NoteReactionCheck(ctx, "github:o/r#2", "review_comments", now, now.Add(time.Hour), 1); err != nil {
		t.Fatalf("推迟评审类失败：%v", err)
	}

	ci, err := st.ListDueReactions(ctx, "ci_failure", now, 0)
	if err != nil {
		t.Fatalf("查 CI 类到期失败：%v", err)
	}
	if len(ci) != 2 {
		t.Fatalf("CI 类应有 2 张到期，得到 %d", len(ci))
	}
	review, err := st.ListDueReactions(ctx, "review_comments", now, 0)
	if err != nil {
		t.Fatalf("查评审类到期失败：%v", err)
	}
	if len(review) != 0 {
		t.Fatalf("评审类周期未到，应 0 张到期，得到 %d", len(review))
	}

	// 关掉 #1 的 CI 类：只有 #1 不再被 CI 探测。
	if err := st.SetReactionEnabled(ctx, "github:o/r#1", "ci_failure", false); err != nil {
		t.Fatalf("关停失败：%v", err)
	}
	// #2 的 CI 类走到已用尽：也不再被探测。
	if err := st.SetReactionState(ctx, "github:o/r#2", "ci_failure", ReactionExhausted, "次数用尽"); err != nil {
		t.Fatalf("置用尽失败：%v", err)
	}
	ci, err = st.ListDueReactions(ctx, "ci_failure", now, 0)
	if err != nil {
		t.Fatalf("再查 CI 类到期失败：%v", err)
	}
	if len(ci) != 0 {
		t.Fatalf("关停与用尽的行都不该到期，得到 %d 条：%+v", len(ci), ci)
	}
	// #1 的评审类不受关停影响，到期后仍能查到。
	review, err = st.ListDueReactions(ctx, "review_comments", now.Add(2*time.Hour), 0)
	if err != nil {
		t.Fatalf("查评审类到期失败：%v", err)
	}
	if len(review) != 2 {
		t.Fatalf("关掉 CI 类不应影响评审类，应 2 张到期，得到 %d", len(review))
	}
}

// 四态分布：每类各查各的，四态恒在（没有行计 0），触发次数按行独立可查。
func TestReactionStateCountsFourStates(t *testing.T) {
	ctx := context.Background()
	st := newIssueStore(t)
	now := time.Now().UTC()

	want := map[string]string{
		"github:o/r#1": ReactionPending,
		"github:o/r#2": ReactionFired,
		"github:o/r#3": ReactionExhausted,
		"github:o/r#4": ReactionEscalated,
	}
	for issueID, state := range want {
		if _, err := st.EnsureReaction(ctx, issueID, "ci_failure", true, now); err != nil {
			t.Fatalf("登记失败：%v", err)
		}
		if err := st.SetReactionState(ctx, issueID, "ci_failure", state, "测试"); err != nil {
			t.Fatalf("置状态 %s 失败：%v", state, err)
		}
	}
	// 另一类只放一行，验证按类统计互不串。
	if _, err := st.EnsureReaction(ctx, "github:o/r#1", "auto_merge", true, now); err != nil {
		t.Fatalf("登记 auto_merge 失败：%v", err)
	}

	counts, err := st.ReactionStateCounts(ctx, "ci_failure")
	if err != nil {
		t.Fatalf("查状态分布失败：%v", err)
	}
	for _, state := range ReactionStates {
		if counts[state] != 1 {
			t.Fatalf("CI 类状态 %s 应 1 条，得到 %d（全量 %v）", state, counts[state], counts)
		}
	}
	auto, err := st.ReactionStateCounts(ctx, "auto_merge")
	if err != nil {
		t.Fatalf("查 auto_merge 状态分布失败：%v", err)
	}
	if auto[ReactionPending] != 1 || auto[ReactionFired] != 0 || auto[ReactionExhausted] != 0 || auto[ReactionEscalated] != 0 {
		t.Fatalf("auto_merge 应只有 1 条待处理，得到 %v", auto)
	}

	// 触发次数独立可查：只有 fired 那张记了 3 次。
	if err := st.MarkReactionFired(ctx, "github:o/r#2", "ci_failure", ReactionFire{
		At: now, Attempts: 3, Fingerprint: "sha-9", NextCheckAt: now.Add(time.Minute),
	}); err != nil {
		t.Fatalf("记触发失败：%v", err)
	}
	got, ok, err := st.GetReaction(ctx, "github:o/r#2", "ci_failure")
	if err != nil || !ok {
		t.Fatalf("读反应失败：ok=%v err=%v", ok, err)
	}
	if got.Attempts != 3 {
		t.Fatalf("触发次数应为 3，得到 %d", got.Attempts)
	}
	other, _, err := st.GetReaction(ctx, "github:o/r#1", "ci_failure")
	if err != nil {
		t.Fatalf("读另一张票失败：%v", err)
	}
	if other.Attempts != 0 {
		t.Fatalf("另一张票触发次数应为 0，得到 %d", other.Attempts)
	}
}

// 登记只在首次生效：返回是否新建，enabled 只作用于新行；非法状态与不存在的行明确报错。
func TestEnsureReactionReportsCreateAndRejectsBadInput(t *testing.T) {
	ctx := context.Background()
	st := newIssueStore(t)
	now := time.Now().UTC()

	created, err := st.EnsureReaction(ctx, "github:o/r#9", "ci_failure", false, now)
	if err != nil || !created {
		t.Fatalf("首次登记应新建：created=%v err=%v", created, err)
	}
	rec, _, err := st.GetReaction(ctx, "github:o/r#9", "ci_failure")
	if err != nil {
		t.Fatalf("读反应失败：%v", err)
	}
	if rec.Enabled {
		t.Fatal("首次登记传 false 应落成关停")
	}
	created, err = st.EnsureReaction(ctx, "github:o/r#9", "ci_failure", true, now)
	if err != nil {
		t.Fatalf("重复登记失败：%v", err)
	}
	if created {
		t.Fatal("重复登记不该报新建")
	}
	rec, _, _ = st.GetReaction(ctx, "github:o/r#9", "ci_failure")
	if rec.Enabled {
		t.Fatal("重复登记不该改已有行的开关")
	}

	if err := st.SetReactionState(ctx, "github:o/r#9", "ci_failure", "sleeping", "非法"); err == nil {
		t.Fatal("非法状态应报错，不让状态分布出现第五态")
	}
	if err := st.SetReactionEnabled(ctx, "github:o/r#404", "ci_failure", false); err == nil {
		t.Fatal("改不存在的反应应报错")
	}
	if _, err := st.EnsureReaction(ctx, "", "ci_failure", true, now); err == nil {
		t.Fatal("缺工单号应报错")
	}
	if err := st.NoteReactionCheck(ctx, "github:o/r#9", "ci_failure", now, now, -1); err == nil {
		t.Fatal("负的探测失败次数应报错")
	}
}

// 按票 / 按类 / 按态列出反应：一张票七类各一行，按类过滤只回那一类，按态过滤只回那一态。
func TestListReactionsFilters(t *testing.T) {
	ctx := context.Background()
	st := newIssueStore(t)
	now := time.Now().UTC()

	for _, kind := range []string{"ci_failure", "review_comments", "auto_merge"} {
		if _, err := st.EnsureReaction(ctx, "github:o/r#7", kind, true, now); err != nil {
			t.Fatalf("登记 %s 失败：%v", kind, err)
		}
	}
	if _, err := st.EnsureReaction(ctx, "github:o/r#8", "ci_failure", true, now); err != nil {
		t.Fatalf("登记另一票失败：%v", err)
	}
	if err := st.SetReactionState(ctx, "github:o/r#7", "auto_merge", ReactionEscalated, "交给人"); err != nil {
		t.Fatalf("置升级失败：%v", err)
	}

	byIssue, err := st.ListReactions(ctx, ReactionFilter{IssueID: "github:o/r#7"})
	if err != nil {
		t.Fatalf("按票列出失败：%v", err)
	}
	if len(byIssue) != 3 {
		t.Fatalf("该票应有 3 类反应，得到 %d", len(byIssue))
	}
	byKind, err := st.ListReactions(ctx, ReactionFilter{Kind: "ci_failure"})
	if err != nil {
		t.Fatalf("按类列出失败：%v", err)
	}
	if len(byKind) != 2 {
		t.Fatalf("CI 类应有 2 张票，得到 %d", len(byKind))
	}
	escalated, err := st.ListReactions(ctx, ReactionFilter{IssueID: "github:o/r#7", State: ReactionEscalated})
	if err != nil {
		t.Fatalf("按态列出失败：%v", err)
	}
	if len(escalated) != 1 || escalated[0].Kind != "auto_merge" {
		t.Fatalf("已升级只应是 auto_merge，得到 %+v", escalated)
	}
}

// 重启重建用：只捞最近活动窗口内、仍需继续盯的行；窗口外与已收尾态都不重建。
func TestListActiveReactionsSince(t *testing.T) {
	ctx := context.Background()
	st := newIssueStore(t)
	now := time.Now().UTC()
	old := now.Add(-40 * 24 * time.Hour)

	for _, kind := range []string{"ci_failure", "review_comments"} {
		if _, err := st.EnsureReaction(ctx, "github:o/r# fresh", kind, true, now); err != nil {
			t.Fatalf("登记新票失败：%v", err)
		}
	}
	if _, err := st.EnsureReaction(ctx, "github:o/r#old", "ci_failure", true, old); err != nil {
		t.Fatalf("登记旧票失败：%v", err)
	}
	if err := st.SetReactionState(ctx, "github:o/r# fresh", "review_comments", ReactionEscalated, "已交人"); err != nil {
		t.Fatalf("置升级失败：%v", err)
	}

	got, err := st.ListActiveReactions(ctx, now.Add(-30*24*time.Hour))
	if err != nil {
		t.Fatalf("查活跃反应失败：%v", err)
	}
	if len(got) != 1 || got[0].IssueID != "github:o/r# fresh" || got[0].Kind != "ci_failure" {
		t.Fatalf("只应重建窗口内仍需盯的那一条，得到 %+v", got)
	}
}
