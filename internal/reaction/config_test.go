package reaction

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/config"
	"github.com/musey168/museloop/internal/store"
)

// settingsLoader 把一份反应配置包成 Reload 用的加载器（模拟组合根包一层 config.Load）。
func settingsLoader(m map[string]config.ReactionSetting) ConfigLoader {
	return func() (map[string]config.ReactionSetting, error) { return m, nil }
}

// 验收①（检查周期）：改 CI 检查周期后不动引擎，Reload 后的下一跳即按新周期排程。
// 旧周期 1 分钟、新周期 10 秒：reload 后一次到期检查按新周期把下次检查排到 10 秒后，
// 再推进 10 秒就又到期——若仍用旧 1 分钟周期，这 10 秒内不会再到期的。
func TestReloadIntervalTakesEffectNextTick(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	iss := seedReactionIssue(t, st, "o/r#124a", "code")

	det := &fakeDetector{kind: KindCIFailure} // 未命中，只验证排程周期
	rt, err := New(Config{
		Store: st, Now: clk.Now,
		Policies: map[Kind]Policy{KindCIFailure: {Interval: time.Minute, Cooldown: 0}},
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
	if _, err := rt.Tick(ctx); err != nil { // T0：第 1 次，下次排在 T0+60s
		t.Fatalf("首跳失败：%v", err)
	}

	if err := rt.Reload(settingsLoader(map[string]config.ReactionSetting{
		"ci_failure": {IntervalMS: 10000},
	})); err != nil {
		t.Fatalf("热重载失败：%v", err)
	}

	clk.Advance(time.Minute) // T0+60s：到期，第 2 次，按新周期把下次排到 T0+70s
	if _, err := rt.Tick(ctx); err != nil {
		t.Fatalf("reload 后首跳失败：%v", err)
	}
	clk.Advance(10 * time.Second) // T0+70s：新周期 10s 到期，第 3 次
	if _, err := rt.Tick(ctx); err != nil {
		t.Fatalf("新周期一跳失败：%v", err)
	}
	if got := len(det.callsFor(iss.ID)); got != 3 {
		t.Fatalf("新周期 10s 应在 70s 内查 3 次（旧 1 分钟周期只会查 2 次），得到 %d", got)
	}
}

// 验收①（重试次数）：把上限从 3 调到 2 后，已触发 2 次的反应下一跳即判用尽，不再触发第 3 次。
func TestReloadMaxAttemptsTakesEffectNextTick(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	iss := seedReactionIssue(t, st, "o/r#124b", "code")

	var fired []string
	det := &fakeDetector{
		kind: KindCIFailure,
		hit: func(issueID string, nth int) (Observation, error) {
			return Observation{Hit: true, Fingerprint: fmt.Sprintf("fp-%d", nth), Detail: "CI 红"}, nil
		},
	}
	rt, err := New(Config{
		Store: st, Now: clk.Now,
		Policies: map[Kind]Policy{KindCIFailure: {Interval: time.Second, Cooldown: 0, MaxAttempts: 3}},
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
	for i := 0; i < 2; i++ { // 触发 2 次（不同指纹）
		if _, err := rt.Tick(ctx); err != nil {
			t.Fatalf("第 %d 跳失败：%v", i, err)
		}
		clk.Advance(time.Second)
	}
	if len(fired) != 2 {
		t.Fatalf("上限 3 时应已触发 2 次，得到 %d", len(fired))
	}

	if err := rt.Reload(settingsLoader(map[string]config.ReactionSetting{
		"ci_failure": {IntervalMS: 1000, MaxAttempts: 2},
	})); err != nil {
		t.Fatalf("热重载失败：%v", err)
	}
	if _, err := rt.Tick(ctx); err != nil { // 已触发 2 次 >= 新上限 2 → 用尽，不再触发
		t.Fatalf("reload 后一跳失败：%v", err)
	}
	if len(fired) != 2 {
		t.Fatalf("新上限 2 时不该触发第 3 次，得到 %d 次：%v", len(fired), fired)
	}
	rec, ok, err := st.GetReaction(ctx, iss.ID, string(KindCIFailure))
	if err != nil || !ok {
		t.Fatalf("读反应失败：ok=%v err=%v", ok, err)
	}
	if rec.State != store.ReactionExhausted {
		t.Fatalf("达新上限应置 exhausted，得到 %s", rec.State)
	}
}

// 验收②：配置写错时保留上一次可用配置继续跑，并给出点名到键的中文错误，不静默、不崩。
func TestReloadBadConfigKeepsLastGood(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	iss := seedReactionIssue(t, st, "o/r#124c", "code")

	det := &fakeDetector{kind: KindCIFailure}
	rt, err := New(Config{
		Store: st, Now: clk.Now,
		Policies: map[Kind]Policy{KindCIFailure: {Interval: time.Minute, Cooldown: 0}},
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
	if _, err := rt.Tick(ctx); err != nil { // T0：第 1 次，下次 T0+60s
		t.Fatalf("首跳失败：%v", err)
	}

	badLoader := func() (map[string]config.ReactionSetting, error) {
		return nil, &config.ConfigError{Key: "reactions.ci_failure.interval_ms", Expect: "不小于 1 的整数毫秒"}
	}
	err = rt.Reload(badLoader)
	if err == nil {
		t.Fatalf("坏配置应返回错误")
	}
	if !strings.Contains(err.Error(), "reactions.ci_failure.interval_ms") || !strings.Contains(err.Error(), "配置键") {
		t.Fatalf("错误应点名到键并给中文说明，得到：%v", err)
	}
	if rt.LastReloadError() == nil {
		t.Fatalf("应记下最近一次重载错误供观测")
	}

	// 旧配置（1 分钟周期）仍在跑：推进 60s 后照常到期检查。
	clk.Advance(time.Minute)
	if _, err := rt.Tick(ctx); err != nil {
		t.Fatalf("坏配置后引擎应继续跑：%v", err)
	}
	if got := len(det.callsFor(iss.ID)); got != 2 {
		t.Fatalf("保留旧 1 分钟周期，60s 后应再查 1 次共 2 次，得到 %d", got)
	}
}

// 验收①②端到端：真配置文件改写 + config.Load。好配置改周期→下一跳生效；改坏→保留旧配置+中文错误。
func TestReloadRealConfigFileHotSwap(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	iss := seedReactionIssue(t, st, "o/r#124d", "code")

	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	repo := filepath.Join(dir, "repo.yaml")
	writeReactionFile(t, repo, "reactions:\n  ci_failure:\n    interval_ms: 60000\n")
	loader := func() (map[string]config.ReactionSetting, error) {
		c, err := config.Load(user, repo)
		if err != nil {
			return nil, err
		}
		return c.Reactions, nil
	}
	settings, err := loader()
	if err != nil {
		t.Fatalf("初始加载失败：%v", err)
	}
	det := &fakeDetector{kind: KindCIFailure}
	rt, err := New(Config{Store: st, Now: clk.Now, Policies: PoliciesFromConfig(settings)})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	if err := rt.Register(det); err != nil {
		t.Fatalf("注册探测器失败：%v", err)
	}
	if err := rt.Watch(ctx, iss); err != nil {
		t.Fatalf("登记反应失败：%v", err)
	}
	if _, err := rt.Tick(ctx); err != nil { // T0：第 1 次
		t.Fatalf("首跳失败：%v", err)
	}

	// 真改文件：周期 60s → 10s。
	writeReactionFile(t, repo, "reactions:\n  ci_failure:\n    interval_ms: 10000\n")
	if err := rt.Reload(loader); err != nil {
		t.Fatalf("好配置热重载失败：%v", err)
	}
	clk.Advance(time.Minute)
	if _, err := rt.Tick(ctx); err != nil { // 第 2 次，下次排到 +10s
		t.Fatalf("reload 后首跳失败：%v", err)
	}
	clk.Advance(10 * time.Second)
	if _, err := rt.Tick(ctx); err != nil { // 第 3 次（新 10s 周期）
		t.Fatalf("新周期一跳失败：%v", err)
	}
	if got := len(det.callsFor(iss.ID)); got != 3 {
		t.Fatalf("真文件改周期后应查 3 次，得到 %d", got)
	}

	// 真改坏文件：负周期。Reload 报错并保留上一份（10s）配置。
	writeReactionFile(t, repo, "reactions:\n  ci_failure:\n    interval_ms: -5\n")
	err = rt.Reload(loader)
	if err == nil || !strings.Contains(err.Error(), "reactions.ci_failure.interval_ms") {
		t.Fatalf("坏文件应报点名到键的中文错误，得到：%v", err)
	}
	clk.Advance(10 * time.Second)
	if _, err := rt.Tick(ctx); err != nil { // 旧 10s 周期仍在跑：第 4 次
		t.Fatalf("坏配置后应继续用旧配置跑：%v", err)
	}
	if got := len(det.callsFor(iss.ID)); got != 4 {
		t.Fatalf("保留旧 10s 周期，应再查 1 次共 4 次，得到 %d", got)
	}
}

// 验收③：引擎跑到一半关库（模拟被杀），重开库后 Rebuild 把待处理反应重建回来并继续触发，反馈没丢。
func TestRebuildRestoresPendingAfterRestart(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "musey.db")
	clk := newClock()

	st1 := openReactionDB(t, dbPath)
	iss := seedReactionIssue(t, st1, "o/r#124r", "code")
	var fired1 []string
	det1 := &fakeDetector{
		kind: KindCIFailure,
		hit: func(issueID string, nth int) (Observation, error) {
			return Observation{Hit: true, Fingerprint: "head-a", Payload: `{"logs":"编译失败"}`, Detail: "CI 红"}, nil
		},
	}
	rt1, err := New(Config{
		Store: st1, Now: clk.Now,
		Policies: map[Kind]Policy{KindCIFailure: {Interval: time.Minute, Cooldown: 0, MaxAttempts: 5}},
		Fire: func(ctx context.Context, tgt Target, obs Observation) error {
			fired1 = append(fired1, obs.Fingerprint)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	if err := rt1.Register(det1); err != nil {
		t.Fatalf("注册探测器失败：%v", err)
	}
	if err := rt1.Watch(ctx, iss); err != nil {
		t.Fatalf("登记反应失败：%v", err)
	}
	if _, err := rt1.Tick(ctx); err != nil { // 触发第 1 次，状态 fired 落库
		t.Fatalf("首跳失败：%v", err)
	}
	if len(fired1) != 1 {
		t.Fatalf("应先触发 1 次，得到 %d", len(fired1))
	}
	st1.Close() // 模拟 kill -9：不优雅收尾，直接关库

	// 重启：重开同一库，全新运行时与探测器。
	st2 := openReactionDB(t, dbPath)
	var fired2 []string
	det2 := &fakeDetector{
		kind: KindCIFailure,
		hit: func(issueID string, nth int) (Observation, error) {
			return Observation{Hit: true, Fingerprint: "head-b", Payload: `{"logs":"测试失败"}`, Detail: "CI 又红"}, nil
		},
	}
	rt2, err := New(Config{
		Store: st2, Now: clk.Now,
		Policies: map[Kind]Policy{KindCIFailure: {Interval: time.Minute, Cooldown: 0, MaxAttempts: 5}},
		Fire: func(ctx context.Context, tgt Target, obs Observation) error {
			fired2 = append(fired2, obs.Fingerprint)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("重启构造运行时失败：%v", err)
	}
	if err := rt2.Register(det2); err != nil {
		t.Fatalf("重启注册探测器失败：%v", err)
	}
	n, err := rt2.Rebuild(ctx)
	if err != nil {
		t.Fatalf("重启重建失败：%v", err)
	}
	if n < 1 {
		t.Fatalf("应重建至少 1 条待处理反应，得到 %d", n)
	}
	// 重建保留已触发次数：从库里读回应是 fired / 1 次。
	rec, ok, err := st2.GetReaction(ctx, iss.ID, string(KindCIFailure))
	if err != nil || !ok {
		t.Fatalf("重启后读反应失败：ok=%v err=%v", ok, err)
	}
	if rec.State != store.ReactionFired || rec.Attempts != 1 {
		t.Fatalf("重建应保留 fired/1 次，得到 %s/%d", rec.State, rec.Attempts)
	}

	// 继续被处理：推进到下次检查时间，新事实触发第 2 次（次数从持久化的 1 累加到 2）。
	clk.Advance(time.Minute)
	if _, err := rt2.Tick(ctx); err != nil {
		t.Fatalf("重启后继续跑失败：%v", err)
	}
	if len(fired2) != 1 || fired2[0] != "head-b" {
		t.Fatalf("重启后应继续触发新事实，得到 %v", fired2)
	}
	rec, _, err = st2.GetReaction(ctx, iss.ID, string(KindCIFailure))
	if err != nil {
		t.Fatalf("读反应失败：%v", err)
	}
	if rec.Attempts != 2 {
		t.Fatalf("反馈没丢：次数应从 1 累加到 2，得到 %d", rec.Attempts)
	}
}

// 验收④：只重建最近活动窗口（30 天）内的反应，久远历史不被无界重建。
func TestRebuildOnlyRecentWindow(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	now := time.Now().UTC()
	old := now.Add(-40 * 24 * time.Hour)

	recent := seedReactionIssue(t, st, "o/r#124new", "code")
	ancient := seedReactionIssue(t, st, "o/r#124old", "code")
	if _, err := st.EnsureReaction(ctx, recent.ID, string(KindCIFailure), true, now); err != nil {
		t.Fatalf("登记近期反应失败：%v", err)
	}
	if _, err := st.EnsureReaction(ctx, ancient.ID, string(KindCIFailure), true, old); err != nil {
		t.Fatalf("登记久远反应失败：%v", err)
	}

	ci := &fakeDetector{kind: KindCIFailure}
	rt, err := New(Config{Store: st, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	if err := rt.Register(ci); err != nil {
		t.Fatalf("注册探测器失败：%v", err)
	}
	n, err := rt.Rebuild(ctx)
	if err != nil {
		t.Fatalf("重建失败：%v", err)
	}
	if n != 1 {
		t.Fatalf("只应重建窗口内的 1 条，久远的不重建，得到 %d", n)
	}
	// 久远行不被删除（重建不是清理），只是不纳入活动集。
	oldRec, ok, _ := st.GetReaction(ctx, ancient.ID, string(KindCIFailure))
	if !ok {
		t.Fatalf("久远反应行应仍在库里，只是不重建")
	}
	if oldRec.Enabled {
		t.Fatalf("久远反应应被关停，不再无界探测")
	}
	// 重建后跑一跳：只探测窗口内的近期票，久远票不再被探测（探测集有界）。
	if _, err := rt.Tick(ctx); err != nil {
		t.Fatalf("重建后一跳失败：%v", err)
	}
	if got := len(ci.callsFor(recent.ID)); got != 1 {
		t.Fatalf("窗口内近期票应被探测 1 次，得到 %d", got)
	}
	if got := len(ci.callsFor(ancient.ID)); got != 0 {
		t.Fatalf("久远票不该被无界重建后继续探测，得到 %d 次", got)
	}
}

// 重建跳过已收尾工单与已用尽/已升级的反应：只对仍需盯的活票重建。
func TestRebuildSkipsTerminalAndExhausted(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	now := time.Now().UTC()

	live := seedReactionIssue(t, st, "o/r#124live", "code")
	doneID, err := st.UpsertIssue(ctx, store.IssueInput{
		Ticket: ticketFor("o/r#124done"), Source: "github", Status: "done",
	})
	if err != nil {
		t.Fatalf("落收尾票失败：%v", err)
	}
	if _, err := st.EnsureReaction(ctx, live.ID, string(KindCIFailure), true, now); err != nil {
		t.Fatalf("登记活票反应失败：%v", err)
	}
	if _, err := st.EnsureReaction(ctx, live.ID, string(KindReviewComments), true, now); err != nil {
		t.Fatalf("登记活票评审反应失败：%v", err)
	}
	if err := st.SetReactionState(ctx, live.ID, string(KindReviewComments), store.ReactionEscalated, "已交人"); err != nil {
		t.Fatalf("置升级失败：%v", err)
	}
	if _, err := st.EnsureReaction(ctx, doneID, string(KindCIFailure), true, now); err != nil {
		t.Fatalf("登记收尾票反应失败：%v", err)
	}

	rt, err := New(Config{Store: st, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	n, err := rt.Rebuild(ctx)
	if err != nil {
		t.Fatalf("重建失败：%v", err)
	}
	if n != 1 {
		t.Fatalf("只应重建活票仍待处理的 CI 反应 1 条（收尾票与已升级跳过），得到 %d", n)
	}
}

func writeReactionFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("写配置文件失败：%v", err)
	}
}

// 热替换与探测并发：一边不停 Reload 换整份快照，一边不停 Tick 读节奏，
// 读写走同一把锁，-race 下不得有数据竞争，也不出现半更新（读到的永远是完整一份）。
func TestReloadConcurrentWithTick(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	iss := seedReactionIssue(t, st, "o/r#124race", "code")
	det := &fakeDetector{kind: KindCIFailure}
	rt, err := New(Config{Store: st, Now: clk.Now,
		Policies: map[Kind]Policy{KindCIFailure: {Interval: time.Millisecond, Cooldown: 0}}})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	if err := rt.Register(det); err != nil {
		t.Fatalf("注册探测器失败：%v", err)
	}
	if err := rt.Watch(ctx, iss); err != nil {
		t.Fatalf("登记反应失败：%v", err)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			ms := 1 + i%50
			_ = rt.Reload(settingsLoader(map[string]config.ReactionSetting{"ci_failure": {IntervalMS: ms}}))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			clk.Advance(time.Millisecond)
			if _, err := rt.Tick(ctx); err != nil {
				t.Errorf("并发 Tick 失败：%v", err)
				return
			}
		}
	}()
	wg.Wait()
}

// 挂接后的实际行为：Pass 每跳先热重载一次（改完配置下一个 tick 即生效），
// 并在第一跳做一次重启重建。组合根只要给 Runtime 装上 ReloadFrom，其余不用管。
func TestPassAppliesReloadedConfigAndRebuildsOnce(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	clk := newClock()
	iss := seedReactionIssue(t, st, "o/r#124pass", "code")

	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	repo := filepath.Join(dir, "repo.yaml")
	writeReactionFile(t, repo, "reactions:\n  ci_failure:\n    interval_ms: 60000\n")
	loader := func() (map[string]config.ReactionSetting, error) {
		c, err := config.Load(user, repo)
		if err != nil {
			return nil, err
		}
		return c.Reactions, nil
	}
	settings, err := loader()
	if err != nil {
		t.Fatalf("初始加载失败：%v", err)
	}
	det := &fakeDetector{kind: KindCIFailure}
	rt, err := New(Config{Store: st, Now: clk.Now,
		Policies: PoliciesFromConfig(settings), ReloadFrom: loader})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	if err := rt.Register(det); err != nil {
		t.Fatalf("注册探测器失败：%v", err)
	}

	// 第 1 跳：旧配置（60s）下探测 1 次，并把下次排到 +60s。
	if _, err := rt.Pass(ctx); err != nil {
		t.Fatalf("首跳失败：%v", err)
	}
	if got := len(det.callsFor(iss.ID)); got != 1 {
		t.Fatalf("首跳应探测 1 次，得到 %d", got)
	}

	// 真改配置文件：周期 60s → 10s，不动引擎。
	writeReactionFile(t, repo, "reactions:\n  ci_failure:\n    interval_ms: 10000\n")
	clk.Advance(time.Minute)
	if _, err := rt.Pass(ctx); err != nil { // 第 2 跳：热重载后按新 10s 周期排程
		t.Fatalf("第二跳失败：%v", err)
	}
	clk.Advance(10 * time.Second)
	if _, err := rt.Pass(ctx); err != nil { // 第 3 跳：新周期到期
		t.Fatalf("第三跳失败：%v", err)
	}
	if got := len(det.callsFor(iss.ID)); got != 3 {
		t.Fatalf("改配置后不重启，下一个 tick 即按新周期生效，应共探测 3 次，得到 %d", got)
	}

	// 坏配置：报错但引擎继续按上一份好配置跑。
	writeReactionFile(t, repo, "reactions:\n  ci_failure:\n    interval_ms: -1\n")
	clk.Advance(10 * time.Second)
	if _, err := rt.Pass(ctx); err != nil {
		t.Fatalf("坏配置时引擎应继续跑：%v", err)
	}
	if rt.LastReloadError() == nil {
		t.Fatalf("应记下最近一次重载错误")
	}
	if got := len(det.callsFor(iss.ID)); got != 4 {
		t.Fatalf("保留旧 10s 周期，应再探测 1 次共 4 次，得到 %d", got)
	}
}

// 首跳做一次重启重建：窗口外的旧反应被关停，不会每跳重复刷。
func TestPassRebuildsOnlyOnce(t *testing.T) {
	ctx := context.Background()
	st := newReactionStore(t)
	now := time.Now().UTC()
	old := now.Add(-40 * 24 * time.Hour)
	if _, err := st.EnsureReaction(ctx, "github:o/r#124oldpass", string(KindCIFailure), true, old); err != nil {
		t.Fatalf("登记久远反应失败：%v", err)
	}
	rt, err := New(Config{Store: st, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("构造运行时失败：%v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := rt.Pass(ctx); err != nil {
			t.Fatalf("第 %d 跳失败：%v", i+1, err)
		}
	}
	rec, ok, err := st.GetReaction(ctx, "github:o/r#124oldpass", string(KindCIFailure))
	if err != nil || !ok {
		t.Fatalf("读反应失败：ok=%v err=%v", ok, err)
	}
	if rec.Enabled {
		t.Fatalf("窗口外的久远反应应在首跳重建时被关停")
	}
}

func openReactionDB(t *testing.T, path string) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("打开存储失败：%v", err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	return st
}
