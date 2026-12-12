package reaction

import (
	"context"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/store"
)

// 主循环挂接点：Pass 一次调用就把「登记在盯的票 → 各类按自己节奏探测」跑完，
// 调用方只需在每跳末尾调它一次，不必知道内部有几类、各自周期多长。
func TestPassWatchesAndTicks(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	iss := seedReactionIssue(t, st, "o/r#80", "code")

	det := &fakeDetector{kind: KindCIFailure}
	rt, err := New(Config{
		Store: st, Now: clk.Now,
		Policies: map[Kind]Policy{KindCIFailure: {Interval: time.Minute}},
	})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	if err := rt.Register(det); err != nil {
		t.Fatalf("注册探测器失败：%v", err)
	}

	// 不先手工 Watch：Pass 自己按状态捞出该盯的票。
	if _, err := rt.Pass(ctx); err != nil {
		t.Fatalf("首次 Pass 失败：%v", err)
	}
	if got := len(det.callsFor(iss.ID)); got != 1 {
		t.Fatalf("Pass 应登记并探测该票 1 次，得到 %d", got)
	}
	clk.Advance(time.Minute)
	if _, err := rt.Pass(ctx); err != nil {
		t.Fatalf("第二次 Pass 失败：%v", err)
	}
	if got := len(det.callsFor(iss.ID)); got != 2 {
		t.Fatalf("第二次 Pass 应再探测 1 次，共 2 次，得到 %d", got)
	}
}

// 已收尾的票不进反应集：Pass 不给它建行，也不探测。
func TestPassSkipsTerminalIssues(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	live := seedReactionIssue(t, st, "o/r#81", "code")
	if _, err := st.UpsertIssue(ctx, store.IssueInput{
		Ticket: ticketFor("o/r#82"), Source: "github", Status: "done",
	}); err != nil {
		t.Fatalf("落已收尾票失败：%v", err)
	}

	det := &fakeDetector{kind: KindCIFailure}
	rt, err := New(Config{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	if err := rt.Register(det); err != nil {
		t.Fatalf("注册探测器失败：%v", err)
	}
	if _, err := rt.Pass(ctx); err != nil {
		t.Fatalf("Pass 失败：%v", err)
	}
	if got := len(det.callsFor(live.ID)); got != 1 {
		t.Fatalf("在盯的票应被探测 1 次，得到 %d", got)
	}
	if got := len(det.callsFor("github:o/r#82")); got != 0 {
		t.Fatalf("已收尾票不该被探测，得到 %d", got)
	}
	recs, err := st.ListReactions(ctx, store.ReactionFilter{IssueID: "github:o/r#82"})
	if err != nil {
		t.Fatalf("查反应失败：%v", err)
	}
	if len(recs) != 0 {
		t.Fatalf("已收尾票不该建反应行，得到 %d 行", len(recs))
	}
}
