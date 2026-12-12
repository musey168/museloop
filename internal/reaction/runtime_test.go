// 用真实 SQLite、可推进的时钟与假探测器驱动反应运行时：验证独立周期、退避、冷却、
// 按票关停与四态流转。状态机本身不 mock，全部走真 store 落库再读回。
package reaction

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/store"
)

// clock 是可推进的时钟：测试按真实时长推进，不用 sleep 等运气。
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock {
	return &clock{now: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)}
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// fakeDetector 是一个假探测器：按预设脚本给出命中/未命中，并记下每次被探测的时刻与工单。
// 它只替代「外部事实的读取」这一层，状态机、冷却、退避全部由真运行时与真 store 决定。
type fakeDetector struct {
	kind  Kind
	mu    sync.Mutex
	calls []call
	hit   func(issueID string, nth int) (Observation, error)
	block time.Duration
}

type call struct {
	issueID string
	at      time.Time
}

func (d *fakeDetector) Kind() Kind { return d.kind }

func (d *fakeDetector) Detect(ctx context.Context, t Target) (Observation, error) {
	if d.block > 0 {
		select {
		case <-time.After(d.block):
		case <-ctx.Done():
			return Observation{}, ctx.Err()
		}
	}
	d.mu.Lock()
	nth := 0
	for _, c := range d.calls {
		if c.issueID == t.Issue.ID {
			nth++
		}
	}
	d.calls = append(d.calls, call{issueID: t.Issue.ID, at: t.Now})
	d.mu.Unlock()
	if d.hit == nil {
		return Observation{}, nil
	}
	return d.hit(t.Issue.ID, nth)
}

func (d *fakeDetector) callsFor(issueID string) []call {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := []call{}
	for _, c := range d.calls {
		if c.issueID == issueID {
			out = append(out, c)
		}
	}
	return out
}

func newReactionStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "musey.db"))
	if err != nil {
		t.Fatalf("打开存储失败：%v", err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	return st
}

func seedReactionIssue(t *testing.T, st *store.Store, id, workType string) store.Issue {
	t.Helper()
	issueID, err := st.UpsertIssue(context.Background(), store.IssueInput{
		Ticket:   ticketFor(id),
		Source:   "github",
		Status:   "waiting_human",
		WorkType: workType,
	})
	if err != nil {
		t.Fatalf("落工单失败：%v", err)
	}
	iss, err := st.GetIssue(context.Background(), issueID)
	if err != nil {
		t.Fatalf("读工单失败：%v", err)
	}
	return iss.Issue
}

func ticketFor(id string) model.Ticket {
	return model.Ticket{ID: id, Title: "反应测试票 " + id, State: "todo"}
}

// 验收①：评审类周期调到 1 小时，CI 类仍按自己 1 分钟的节奏被检查，互不拖慢。
func TestTickKeepsPerKindCadence(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	iss := seedReactionIssue(t, st, "o/r#1", "code")

	ci := &fakeDetector{kind: KindCIFailure}
	review := &fakeDetector{kind: KindReviewComments}
	rt, err := New(Config{
		Store: st, Now: clk.Now,
		Policies: map[Kind]Policy{
			KindCIFailure:      {Interval: time.Minute, Cooldown: 0},
			KindReviewComments: {Interval: time.Hour, Cooldown: 0},
		},
	})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	if err := rt.Register(ci); err != nil {
		t.Fatalf("注册 CI 探测器失败：%v", err)
	}
	if err := rt.Register(review); err != nil {
		t.Fatalf("注册评审探测器失败：%v", err)
	}
	if err := rt.Watch(ctx, iss); err != nil {
		t.Fatalf("登记反应失败：%v", err)
	}

	// 推进 10 分钟，每分钟跳一次：CI 类应被查 11 次（含起点），评审类只在起点查 1 次。
	for i := 0; i <= 10; i++ {
		if _, err := rt.Tick(ctx); err != nil {
			t.Fatalf("第 %d 跳失败：%v", i, err)
		}
		if i < 10 {
			clk.Advance(time.Minute)
		}
	}

	if got := len(ci.callsFor(iss.ID)); got != 11 {
		t.Fatalf("CI 类 10 分钟内应被检查 11 次，得到 %d", got)
	}
	if got := len(review.callsFor(iss.ID)); got != 1 {
		t.Fatalf("评审类周期 1 小时，10 分钟内只应被检查 1 次，得到 %d", got)
	}
}

// 验收③：同票同类在冷却期内再次出现，不重复触发续跑；冷却结束后新事实才触发。
func TestCooldownSuppressesRepeatFire(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	iss := seedReactionIssue(t, st, "o/r#2", "code")

	var fired []string
	det := &fakeDetector{
		kind: KindCIFailure,
		hit: func(issueID string, nth int) (Observation, error) {
			// 每次都报同一个 CI 失败事实：冷却与指纹两道闸都不该让它重复续跑。
			return Observation{Hit: true, Fingerprint: "head-a", Payload: `{"logs":"编译失败"}`, Detail: "CI 红"}, nil
		},
	}
	rt, err := New(Config{
		Store: st, Now: clk.Now,
		Policies: map[Kind]Policy{KindCIFailure: {Interval: time.Minute, Cooldown: 10 * time.Minute, MaxAttempts: 5}},
		Fire: func(ctx context.Context, tgt Target, obs Observation) error {
			fired = append(fired, obs.Fingerprint)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	if err := rt.Register(det); err != nil {
		t.Fatalf("注册探测器失败：%v", err)
	}
	if err := rt.Watch(ctx, iss); err != nil {
		t.Fatalf("登记反应失败：%v", err)
	}

	// 起点触发一次，随后 9 分钟每分钟跳一次：冷却期内不得再触发。
	for i := 0; i < 10; i++ {
		if _, err := rt.Tick(ctx); err != nil {
			t.Fatalf("第 %d 跳失败：%v", i, err)
		}
		clk.Advance(time.Minute)
	}
	if len(fired) != 1 {
		t.Fatalf("冷却期内应只触发 1 次，得到 %d 次：%v", len(fired), fired)
	}
	rec, ok, err := st.GetReaction(ctx, iss.ID, string(KindCIFailure))
	if err != nil || !ok {
		t.Fatalf("读反应失败：ok=%v err=%v", ok, err)
	}
	if rec.Attempts != 1 || rec.State != store.ReactionFired {
		t.Fatalf("应为 fired / 1 次，得到 %s / %d", rec.State, rec.Attempts)
	}

	// 冷却结束（第 10 分钟）后同一事实仍不重复触发：指纹闸拦住抖动。
	if _, err := rt.Tick(ctx); err != nil {
		t.Fatalf("冷却结束后一跳失败：%v", err)
	}
	if len(fired) != 1 {
		t.Fatalf("同一事实指纹不该重复触发，得到 %d 次", len(fired))
	}

	// 换了新事实（新 head）才触发第二次。
	det.hit = func(issueID string, nth int) (Observation, error) {
		return Observation{Hit: true, Fingerprint: "head-b", Payload: `{"logs":"测试失败"}`, Detail: "CI 又红"}, nil
	}
	clk.Advance(time.Minute)
	if _, err := rt.Tick(ctx); err != nil {
		t.Fatalf("新事实一跳失败：%v", err)
	}
	if len(fired) != 2 || fired[1] != "head-b" {
		t.Fatalf("新事实应触发第 2 次，得到 %v", fired)
	}
}

// 验收④：对某票关掉 CI 类后，该票不再被 CI 探测，其他票与其他类不受影响。
func TestDisablePerIssueKind(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	quiet := seedReactionIssue(t, st, "o/r#3", "code")
	noisy := seedReactionIssue(t, st, "o/r#4", "code")

	ci := &fakeDetector{kind: KindCIFailure}
	review := &fakeDetector{kind: KindReviewComments}
	rt, err := New(Config{
		Store: st, Now: clk.Now,
		Policies: map[Kind]Policy{
			KindCIFailure:      {Interval: time.Minute, Cooldown: 0},
			KindReviewComments: {Interval: time.Minute, Cooldown: 0},
		},
	})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	for _, d := range []Detector{ci, review} {
		if err := rt.Register(d); err != nil {
			t.Fatalf("注册探测器失败：%v", err)
		}
	}
	for _, iss := range []store.Issue{quiet, noisy} {
		if err := rt.Watch(ctx, iss); err != nil {
			t.Fatalf("登记反应失败：%v", err)
		}
	}

	// 先跳一次确认两张票都在被 CI 探测。
	if _, err := rt.Tick(ctx); err != nil {
		t.Fatalf("首跳失败：%v", err)
	}
	if len(ci.callsFor(quiet.ID)) != 1 || len(ci.callsFor(noisy.ID)) != 1 {
		t.Fatalf("首跳两张票都该被 CI 探测：%d / %d", len(ci.callsFor(quiet.ID)), len(ci.callsFor(noisy.ID)))
	}

	if err := st.SetReactionEnabled(ctx, quiet.ID, string(KindCIFailure), false); err != nil {
		t.Fatalf("关停失败：%v", err)
	}
	for i := 0; i < 5; i++ {
		clk.Advance(time.Minute)
		if _, err := rt.Tick(ctx); err != nil {
			t.Fatalf("第 %d 跳失败：%v", i, err)
		}
	}
	if got := len(ci.callsFor(quiet.ID)); got != 1 {
		t.Fatalf("关停后该票不该再被 CI 探测，仍只有首跳 1 次，得到 %d", got)
	}
	if got := len(ci.callsFor(noisy.ID)); got != 6 {
		t.Fatalf("另一张票 CI 探测不该受影响，应 6 次，得到 %d", got)
	}
	if got := len(review.callsFor(quiet.ID)); got != 6 {
		t.Fatalf("被关停票的其他类不该受影响，评审应 6 次，得到 %d", got)
	}
}

// 验收②：四态在真运行时里能跑出来并各自查得到——待处理、已触发、已用尽、已升级；
// 每类的触发次数独立记账，auto_merge / merge_completion 两类状态也查得到。
func TestStatesAndAttemptsPerKindQueryable(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()

	// 四张票各停在一态：pending 未命中、fired 触发一次、exhausted 用尽不升级、escalated 用尽且升级。
	pendingIss := seedReactionIssue(t, st, "o/r#10", "code")
	firedIss := seedReactionIssue(t, st, "o/r#11", "code")
	spentIss := seedReactionIssue(t, st, "o/r#12", "code")
	escIss := seedReactionIssue(t, st, "o/r#13", "code")

	var escalated []string
	var escalatedAttempts []int
	rt, err := New(Config{
		Store: st, Now: clk.Now,
		Policies: map[Kind]Policy{KindCIFailure: {Interval: time.Minute, Cooldown: 0, MaxAttempts: 2}},
		Fire:     func(ctx context.Context, tgt Target, obs Observation) error { return nil },
		Escalate: func(ctx context.Context, tgt Target) error {
			escalated = append(escalated, tgt.Issue.ID)
			escalatedAttempts = append(escalatedAttempts, tgt.State.Attempts)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	det := &fakeDetector{
		kind: KindCIFailure,
		hit: func(issueID string, nth int) (Observation, error) {
			if issueID == pendingIss.ID {
				return Observation{}, nil
			}
			// 每次一个新事实，好让次数真往上走。
			return Observation{Hit: true, Fingerprint: fmt.Sprintf("%s-head-%d", issueID, nth), Detail: "CI 红"}, nil
		},
	}
	if err := rt.Register(det); err != nil {
		t.Fatalf("注册探测器失败：%v", err)
	}
	for _, iss := range []store.Issue{pendingIss, firedIss, spentIss, escIss} {
		if err := rt.Watch(ctx, iss); err != nil {
			t.Fatalf("登记反应失败：%v", err)
		}
	}
	// 用尽但不升级的那张：单独一个没有升级动作的运行时（模拟未配升级的项目）。
	rtNoEsc, err := New(Config{
		Store: st, Now: clk.Now,
		Policies: map[Kind]Policy{KindCIFailure: {Interval: time.Minute, Cooldown: 0, MaxAttempts: 1}},
		Fire:     func(ctx context.Context, tgt Target, obs Observation) error { return nil },
	})
	if err != nil {
		t.Fatalf("构造无升级运行时失败：%v", err)
	}
	if err := rtNoEsc.Register(&fakeDetector{
		kind: KindCIFailure,
		hit: func(issueID string, nth int) (Observation, error) {
			return Observation{Hit: true, Fingerprint: fmt.Sprintf("spent-%d", nth)}, nil
		},
	}); err != nil {
		t.Fatalf("注册探测器失败：%v", err)
	}

	// 只让 spent 那张走无升级运行时：其余三张临时关停它的 CI 类，跑完再开回来。
	for _, iss := range []store.Issue{pendingIss, firedIss, escIss} {
		if err := st.SetReactionEnabled(ctx, iss.ID, string(KindCIFailure), false); err != nil {
			t.Fatalf("临时关停失败：%v", err)
		}
	}
	if _, err := rtNoEsc.Tick(ctx); err != nil {
		t.Fatalf("无升级运行时一跳失败：%v", err)
	}
	for _, iss := range []store.Issue{pendingIss, firedIss, escIss} {
		if err := st.SetReactionEnabled(ctx, iss.ID, string(KindCIFailure), true); err != nil {
			t.Fatalf("恢复失败：%v", err)
		}
	}

	// fired 那张只跑一跳；随后关停它，让另外两张继续跑到用尽。
	if _, err := rt.Tick(ctx); err != nil {
		t.Fatalf("首跳失败：%v", err)
	}
	if err := st.SetReactionEnabled(ctx, firedIss.ID, string(KindCIFailure), false); err != nil {
		t.Fatalf("关停 fired 票失败：%v", err)
	}
	for i := 0; i < 3; i++ {
		clk.Advance(time.Minute)
		if _, err := rt.Tick(ctx); err != nil {
			t.Fatalf("第 %d 跳失败：%v", i, err)
		}
	}

	want := map[string]struct {
		state    string
		attempts int
	}{
		pendingIss.ID: {store.ReactionPending, 0},
		firedIss.ID:   {store.ReactionFired, 1},
		spentIss.ID:   {store.ReactionExhausted, 1},
		escIss.ID:     {store.ReactionEscalated, 2},
	}
	for issueID, exp := range want {
		rec, ok, err := st.GetReaction(ctx, issueID, string(KindCIFailure))
		if err != nil || !ok {
			t.Fatalf("读 %s 反应失败：ok=%v err=%v", issueID, ok, err)
		}
		if rec.State != exp.state || rec.Attempts != exp.attempts {
			t.Fatalf("%s 应为 %s / %d 次，得到 %s / %d 次", issueID, exp.state, exp.attempts, rec.State, rec.Attempts)
		}
	}
	if len(escalated) != 1 || escalated[0] != escIss.ID {
		t.Fatalf("只该升级用尽那张，得到 %v", escalated)
	}
	if len(escalatedAttempts) != 1 || escalatedAttempts[0] != 2 {
		t.Fatalf("升级动作应看到真实触发次数 2，得到 %v", escalatedAttempts)
	}

	counts, err := st.ReactionStateCounts(ctx, string(KindCIFailure))
	if err != nil {
		t.Fatalf("查状态分布失败：%v", err)
	}
	for _, state := range store.ReactionStates {
		if counts[state] != 1 {
			t.Fatalf("CI 类状态 %s 应 1 条，得到 %d（全量 %v）", state, counts[state], counts)
		}
	}
	// 另外两类没注册探测器，但状态仍要查得到（#121/#122 随后填实现）。
	for _, kind := range []Kind{KindAutoMerge, KindMergeCompletion} {
		got, ok, err := st.GetReaction(ctx, pendingIss.ID, string(kind))
		if err != nil || !ok {
			t.Fatalf("%s 状态应查得到：ok=%v err=%v", kind, ok, err)
		}
		if got.State != store.ReactionPending || got.Attempts != 0 {
			t.Fatalf("%s 应为待处理 / 0 次，得到 %s / %d", kind, got.State, got.Attempts)
		}
	}
}

// 探测失败才退避：连续失败把间隔按 2 倍拉长；恢复后回到常规周期。
func TestDetectErrorBacksOffThenRecovers(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	iss := seedReactionIssue(t, st, "o/r#20", "code")

	failing := true
	det := &fakeDetector{
		kind: KindCIFailure,
		hit: func(issueID string, nth int) (Observation, error) {
			if failing {
				return Observation{}, errors.New("平台 502")
			}
			return Observation{}, nil
		},
	}
	rt, err := New(Config{
		Store: st, Now: clk.Now,
		Policies: map[Kind]Policy{KindCIFailure: {Interval: time.Minute, BackoffMax: 10 * time.Minute}},
	})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	if err := rt.Register(det); err != nil {
		t.Fatalf("注册探测器失败：%v", err)
	}
	if err := rt.Watch(ctx, iss); err != nil {
		t.Fatalf("登记反应失败：%v", err)
	}

	// 起点失败一次 → 下次 2 分钟后；再失败 → 4 分钟后；再失败 → 8 分钟后。
	if _, err := rt.Tick(ctx); err != nil {
		t.Fatalf("首跳失败：%v", err)
	}
	rec, _, _ := st.GetReaction(ctx, iss.ID, string(KindCIFailure))
	if rec.PollFailures != 1 || !rec.NextCheckAt.Equal(clk.Now().Add(2*time.Minute)) {
		t.Fatalf("首次失败应记 1 次、下次 2 分钟后，得到 %d 次 / %s", rec.PollFailures, rec.NextCheckAt)
	}
	clk.Advance(time.Minute)
	if _, err := rt.Tick(ctx); err != nil {
		t.Fatalf("第二跳失败：%v", err)
	}
	if got := len(det.callsFor(iss.ID)); got != 1 {
		t.Fatalf("退避期内不该再探测，应仍 1 次，得到 %d", got)
	}
	clk.Advance(time.Minute) // 到 2 分钟
	if _, err := rt.Tick(ctx); err != nil {
		t.Fatalf("第三跳失败：%v", err)
	}
	rec, _, _ = st.GetReaction(ctx, iss.ID, string(KindCIFailure))
	if rec.PollFailures != 2 || !rec.NextCheckAt.Equal(clk.Now().Add(4*time.Minute)) {
		t.Fatalf("第二次失败应记 2 次、下次 4 分钟后，得到 %d 次 / %s", rec.PollFailures, rec.NextCheckAt)
	}

	// 恢复后按常规周期查，失败计数清零。
	failing = false
	clk.Advance(4 * time.Minute)
	if _, err := rt.Tick(ctx); err != nil {
		t.Fatalf("恢复跳失败：%v", err)
	}
	rec, _, _ = st.GetReaction(ctx, iss.ID, string(KindCIFailure))
	if rec.PollFailures != 0 || !rec.NextCheckAt.Equal(clk.Now().Add(time.Minute)) {
		t.Fatalf("恢复后应清零失败计数、回到 1 分钟周期，得到 %d 次 / %s", rec.PollFailures, rec.NextCheckAt)
	}
}

// 按交付类型的默认开关只在首次登记时生效：人工把调研票的 CI 类开回来后，
// 再登记（派工收尾 / 重启重建）不得把它重新关掉。
func TestWatchKeepsManualToggle(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	iss := seedReactionIssue(t, st, "o/r#30", "research")

	rt, err := New(Config{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	if err := rt.Watch(ctx, iss); err != nil {
		t.Fatalf("登记反应失败：%v", err)
	}
	rec, _, err := st.GetReaction(ctx, iss.ID, string(KindCIFailure))
	if err != nil {
		t.Fatalf("读反应失败：%v", err)
	}
	if rec.Enabled {
		t.Fatal("调研票的 CI 类应默认关闭（ADR 0020）")
	}
	if err := st.SetReactionEnabled(ctx, iss.ID, string(KindCIFailure), true); err != nil {
		t.Fatalf("人工开启失败：%v", err)
	}
	if err := rt.Watch(ctx, iss); err != nil {
		t.Fatalf("再次登记失败：%v", err)
	}
	rec, _, _ = st.GetReaction(ctx, iss.ID, string(KindCIFailure))
	if !rec.Enabled {
		t.Fatal("再次登记不该冲掉人工开启的开关")
	}
}

// 一类探测器卡住不拖慢另一类：CI 探测器阻塞 300ms，评审类仍在本跳内被查完。
func TestSlowDetectorDoesNotBlockOtherKind(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	iss := seedReactionIssue(t, st, "o/r#40", "code")

	slow := &fakeDetector{kind: KindCIFailure, block: 300 * time.Millisecond}
	fast := &fakeDetector{kind: KindReviewComments}
	rt, err := New(Config{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	for _, d := range []Detector{slow, fast} {
		if err := rt.Register(d); err != nil {
			t.Fatalf("注册探测器失败：%v", err)
		}
	}
	if err := rt.Watch(ctx, iss); err != nil {
		t.Fatalf("登记反应失败：%v", err)
	}

	start := time.Now()
	if _, err := rt.Tick(ctx); err != nil {
		t.Fatalf("一跳失败：%v", err)
	}
	elapsed := time.Since(start)
	if len(fast.callsFor(iss.ID)) != 1 {
		t.Fatalf("评审类本跳应被查 1 次，得到 %d", len(fast.callsFor(iss.ID)))
	}
	// 两类并行：本跳总耗时不该是两类串行之和（300ms + 评审耗时），留足调度余量按 600ms 卡。
	if elapsed >= 600*time.Millisecond {
		t.Fatalf("慢探测器拖住了整跳，用时 %s", elapsed)
	}
}

// 重启后接着干：状态与冷却从库里读回，新进程的第一跳不重复触发冷却期内的事实。
func TestRestartResumesFromStoredState(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	iss := seedReactionIssue(t, st, "o/r#50", "code")

	var fired int
	build := func() *Runtime {
		rt, err := New(Config{
			Store: st, Now: clk.Now,
			Policies: map[Kind]Policy{KindCIFailure: {Interval: time.Minute, Cooldown: 30 * time.Minute}},
			Fire:     func(ctx context.Context, tgt Target, obs Observation) error { fired++; return nil },
		})
		if err != nil {
			t.Fatalf("构造运行时失败：%v", err)
		}
		if err := rt.Register(&fakeDetector{
			kind: KindCIFailure,
			hit: func(issueID string, nth int) (Observation, error) {
				return Observation{Hit: true, Fingerprint: "head-x"}, nil
			},
		}); err != nil {
			t.Fatalf("注册探测器失败：%v", err)
		}
		return rt
	}

	first := build()
	if err := first.Watch(ctx, iss); err != nil {
		t.Fatalf("登记反应失败：%v", err)
	}
	if _, err := first.Tick(ctx); err != nil {
		t.Fatalf("首跳失败：%v", err)
	}
	if fired != 1 {
		t.Fatalf("首跳应触发 1 次，得到 %d", fired)
	}

	// 模拟重启：新运行时、同一库；冷却期内不得重复触发。
	clk.Advance(5 * time.Minute)
	second := build()
	if err := second.Watch(ctx, iss); err != nil {
		t.Fatalf("重启后登记失败：%v", err)
	}
	if _, err := second.Tick(ctx); err != nil {
		t.Fatalf("重启首跳失败：%v", err)
	}
	if fired != 1 {
		t.Fatalf("重启后冷却期内不该重复触发，得到 %d 次", fired)
	}
	rec, _, err := st.GetReaction(ctx, iss.ID, string(KindCIFailure))
	if err != nil {
		t.Fatalf("读反应失败：%v", err)
	}
	if rec.Attempts != 1 || rec.State != store.ReactionFired {
		t.Fatalf("重启后应保留 fired / 1 次，得到 %s / %d", rec.State, rec.Attempts)
	}
}

// 非法注册在第一步就暴露：未知类别、重复注册、空探测器都直接报错，不留到轮询才发现。
func TestRegisterRejectsBadDetector(t *testing.T) {
	st := newReactionStore(t)
	rt, err := New(Config{Store: st})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	if err := rt.Register(nil); err == nil {
		t.Fatal("空探测器应报错")
	}
	if err := rt.Register(&fakeDetector{kind: Kind("ci")}); err == nil {
		t.Fatal("未知类别应报错")
	}
	if err := rt.Register(&fakeDetector{kind: KindCIFailure}); err != nil {
		t.Fatalf("首次注册应成功：%v", err)
	}
	if err := rt.Register(&fakeDetector{kind: KindCIFailure}); err == nil {
		t.Fatal("同类重复注册应报错，不静默覆盖")
	}
	if _, err := New(Config{}); err == nil {
		t.Fatal("缺 Store 应报错")
	}
}

// 用尽 / 升级后不再自动探测：否则每跳都会白打平台 API，且升级动作会被反复调用。
func TestExhaustedStopsPolling(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	iss := seedReactionIssue(t, st, "o/r#60", "code")

	var fires, escalations int
	rt, err := New(Config{
		Store: st, Now: clk.Now,
		Policies: map[Kind]Policy{KindCIFailure: {Interval: time.Minute, Cooldown: 0, MaxAttempts: 2}},
		Fire:     func(ctx context.Context, tgt Target, obs Observation) error { fires++; return nil },
		Escalate: func(ctx context.Context, tgt Target) error { escalations++; return nil },
	})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	det := &fakeDetector{
		kind: KindCIFailure,
		hit: func(issueID string, nth int) (Observation, error) {
			return Observation{Hit: true, Fingerprint: fmt.Sprintf("head-%d", nth)}, nil
		},
	}
	if err := rt.Register(det); err != nil {
		t.Fatalf("注册探测器失败：%v", err)
	}
	if err := rt.Watch(ctx, iss); err != nil {
		t.Fatalf("登记反应失败：%v", err)
	}

	for i := 0; i < 10; i++ {
		if _, err := rt.Tick(ctx); err != nil {
			t.Fatalf("第 %d 跳失败：%v", i, err)
		}
		clk.Advance(time.Minute)
	}
	if fires != 2 {
		t.Fatalf("最多触发 2 次，得到 %d", fires)
	}
	if escalations != 1 {
		t.Fatalf("升级动作只该跑一次，得到 %d", escalations)
	}
	if got := len(det.callsFor(iss.ID)); got != 2 {
		t.Fatalf("用尽后不该再探测，应只探测 2 次，得到 %d", got)
	}
	rec, _, _ := st.GetReaction(ctx, iss.ID, string(KindCIFailure))
	if rec.State != store.ReactionEscalated {
		t.Fatalf("终态应为已升级，得到 %s", rec.State)
	}
}

// 票已收尾（done / closed）后不再探测它的反应：否则会对已关票无限刷平台 API。
// 未收尾的票不受影响。
func TestTerminalIssueStopsReactions(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	done := seedReactionIssue(t, st, "o/r#70", "code")
	open := seedReactionIssue(t, st, "o/r#71", "code")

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
	for _, iss := range []store.Issue{done, open} {
		if err := rt.Watch(ctx, iss); err != nil {
			t.Fatalf("登记反应失败：%v", err)
		}
	}
	if _, err := rt.Tick(ctx); err != nil {
		t.Fatalf("首跳失败：%v", err)
	}

	// 把第一张票推到 done（真走 store 的状态推进）。
	if _, err := st.UpsertIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: "o/r#70", Title: "反应测试票 o/r#70", State: "done"},
		Source: "github", Status: "done",
	}); err != nil {
		t.Fatalf("推进工单失败：%v", err)
	}
	for i := 0; i < 5; i++ {
		clk.Advance(time.Minute)
		if _, err := rt.Tick(ctx); err != nil {
			t.Fatalf("第 %d 跳失败：%v", i, err)
		}
	}
	if got := len(det.callsFor(done.ID)); got != 1 {
		t.Fatalf("已收尾票不该再被探测，应只有首跳 1 次，得到 %d", got)
	}
	if got := len(det.callsFor(open.ID)); got != 6 {
		t.Fatalf("未收尾票应照常探测 6 次，得到 %d", got)
	}
}
